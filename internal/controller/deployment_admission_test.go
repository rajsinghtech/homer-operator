package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	homerv1alpha1 "github.com/rajsinghtech/homer-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func startAdmissionTestEnv(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = homerv1alpha1.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// imagePinningClient simulates a mutating admission policy that pins the Homer
// image tag and pull policy on every Deployment write, dry runs included.
type imagePinningClient struct {
	client.Client
	deploymentUpdates int
}

func pinHomerImage(obj client.Object) {
	dep, ok := obj.(*appsv1.Deployment)
	if !ok {
		return
	}
	for i := range dep.Spec.Template.Spec.Containers {
		c := &dep.Spec.Template.Spec.Containers[i]
		if c.Name != "config-sync" && c.Image == "b4bz/homer:latest" {
			c.Image = "b4bz/homer:v26.4.1"
			c.ImagePullPolicy = corev1.PullIfNotPresent
		}
	}
}

func (p *imagePinningClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	pinHomerImage(obj)
	return p.Client.Create(ctx, obj, opts...)
}

func (p *imagePinningClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok {
		p.deploymentUpdates++
	}
	pinHomerImage(obj)
	return p.Client.Update(ctx, obj, opts...)
}

func (p *imagePinningClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	err := p.Client.Patch(ctx, obj, patch, opts...)
	if err == nil {
		pinHomerImage(obj)
	}
	return err
}

func reconcileTimes(t *testing.T, r *DashboardReconciler, req ctrl.Request, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
}

func TestAdmissionMutatedDeploymentIsNotRewrittenEveryReconcile(t *testing.T) {
	base := startAdmissionTestEnv(t)
	ctx := context.Background()
	if err := base.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy"}}); err != nil {
		t.Fatal(err)
	}
	d := &homerv1alpha1.Dashboard{ObjectMeta: metav1.ObjectMeta{Name: "ops-portal", Namespace: "policy"}}
	if err := base.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	pc := &imagePinningClient{Client: base}
	r := &DashboardReconciler{Client: pc, Scheme: base.Scheme()}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(d)}

	reconcileTimes(t, r, req, 3)
	pc.deploymentUpdates = 0
	reconcileTimes(t, r, req, 5)
	if pc.deploymentUpdates != 0 {
		t.Fatalf("Deployment rewritten %d times across 5 reconciles although admission left it current", pc.deploymentUpdates)
	}

	// A real spec change must still be applied.
	dep := &appsv1.Deployment{}
	if err := base.Get(ctx, client.ObjectKey{Namespace: "policy", Name: "ops-portal-homer"}, dep); err != nil {
		t.Fatal(err)
	}
	before := dep.Generation
	if err := base.Get(ctx, req.NamespacedName, d); err != nil {
		t.Fatal(err)
	}
	replicas := int32(3)
	d.Spec.Replicas = &replicas
	if err := base.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, r, req, 1)
	if err := base.Get(ctx, client.ObjectKey{Namespace: "policy", Name: "ops-portal-homer"}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 3 {
		t.Fatalf("replica change was not applied: %v", dep.Spec.Replicas)
	}
	if dep.Generation == before {
		t.Fatal("expected Deployment generation to change after replica update")
	}
	if got := dep.Spec.Template.Spec.Containers[1].Image; got != "b4bz/homer:v26.4.1" {
		t.Fatalf("pinned image = %q", got)
	}
	pc.deploymentUpdates = 0
	reconcileTimes(t, r, req, 3)
	if pc.deploymentUpdates != 0 {
		t.Fatalf("Deployment rewritten %d times after the spec change settled", pc.deploymentUpdates)
	}
}

func TestDeploymentDriftWithoutAdmissionIsStillCorrected(t *testing.T) {
	base := startAdmissionTestEnv(t)
	ctx := context.Background()
	if err := base.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "drift"}}); err != nil {
		t.Fatal(err)
	}
	d := &homerv1alpha1.Dashboard{ObjectMeta: metav1.ObjectMeta{Name: "dash", Namespace: "drift"}}
	if err := base.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	r := &DashboardReconciler{Client: base, Scheme: base.Scheme()}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(d)}
	reconcileTimes(t, r, req, 2)

	dep := &appsv1.Deployment{}
	if err := base.Get(ctx, client.ObjectKey{Namespace: "drift", Name: "dash-homer"}, dep); err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[1].Image = "example.com/other:1"
	if err := base.Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, r, req, 1)
	if err := base.Get(ctx, client.ObjectKey{Namespace: "drift", Name: "dash-homer"}, dep); err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[1].Image; got != "b4bz/homer:latest" {
		t.Fatalf("manual drift was not corrected, image = %q", got)
	}
}
