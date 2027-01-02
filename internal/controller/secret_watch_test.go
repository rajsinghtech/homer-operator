package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	homerv1alpha1 "github.com/rajsinghtech/homer-operator/api/v1alpha1"
	homer "github.com/rajsinghtech/homer-operator/pkg/homer"
)

var _ = Describe("Secret watch disabled", func() {
	const (
		user      = "no-secret-watch"
		namespace = "secret-watch-disabled"
	)

	It("runs without cluster-wide Secret access and reads only referenced Secrets", func() {
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})

		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}
		clusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: user},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{"configmaps", "services", "namespaces"}, Verbs: []string{"*"}},
				{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"*"}},
				{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"get", "list", "watch"}},
				{APIGroups: []string{"homer.rajsingh.info"}, Resources: []string{"*"}, Verbs: []string{"*"}},
			},
		}
		clusterRoleBinding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: user},
			Subjects:   subjects,
		}
		for _, obj := range []client.Object{
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
			clusterRole,
			clusterRoleBinding,
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: namespace},
				StringData: map[string]string{"header": "from-secret"},
			},
		} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}

		restricted, err := testEnv.AddUser(envtest.User{Name: user}, nil)
		Expect(err).NotTo(HaveOccurred())
		mgr, err := ctrl.NewManager(restricted.Config(), ctrl.Options{
			Scheme:  scheme.Scheme,
			Metrics: metricsserver.Options{BindAddress: "0"},
			Client:  ClientOptions(false),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&DashboardReconciler{
			Client:             mgr.GetClient(),
			Scheme:             mgr.GetScheme(),
			DisableSecretWatch: true,
		}).SetupWithManager(mgr)).To(Succeed())

		go func() {
			defer GinkgoRecover()
			defer close(stopped)
			Expect(mgr.Start(ctx)).To(Succeed())
		}()

		newDashboard := func(name string) *homerv1alpha1.Dashboard {
			return &homerv1alpha1.Dashboard{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: homerv1alpha1.DashboardSpec{HomerConfig: homer.HomerConfig{
					Title: name,
					Services: []homer.Service{{
						Parameters: map[string]string{"name": "Group"},
						Items:      []homer.Item{{Parameters: map[string]string{"name": "Item", "url": "https://example.com"}}},
					}},
				}},
			}
		}
		plain := newDashboard("plain")
		withSecret := newDashboard("with-secret")
		withSecret.Spec.Secrets = &homerv1alpha1.SmartCardSecrets{
			Headers: map[string]*homerv1alpha1.SecretKeyRef{"X-Test": {Name: "credentials", Key: "header"}},
		}
		DeferCleanup(func() {
			for _, obj := range []client.Object{plain, withSecret} {
				Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), obj))).To(Succeed())
				Eventually(func() bool {
					err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
					return err != nil && client.IgnoreNotFound(err) == nil
				}, 15*time.Second, 200*time.Millisecond).Should(BeTrue())
			}
			cancel()
			Eventually(stopped, 15*time.Second).Should(BeClosed())
			Expect(k8sClient.Delete(context.Background(), clusterRoleBinding)).To(Succeed())
			Expect(k8sClient.Delete(context.Background(), clusterRole)).To(Succeed())
		})
		Expect(k8sClient.Create(ctx, plain)).To(Succeed())
		Expect(k8sClient.Create(ctx, withSecret)).To(Succeed())

		By("reconciling a Dashboard that references no Secret")
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Name: "plain-homer", Namespace: namespace}, &appsv1.Deployment{})
		}, 15*time.Second, 200*time.Millisecond).Should(Succeed())

		By("reporting the missing permission on a Dashboard that does")
		Eventually(func() string {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(withSecret), withSecret); err != nil {
				return err.Error()
			}
			for _, condition := range withSecret.Status.Conditions {
				if condition.Type == "Ready" {
					return condition.Message
				}
			}
			return ""
		}, 15*time.Second, 200*time.Millisecond).Should(ContainSubstring("forbidden"))

		By("resolving the Secret once get is granted in its namespace alone")
		Expect(k8sClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: namespace},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: user, Namespace: namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: user},
			Subjects:   subjects,
		})).To(Succeed())
		Eventually(func() string {
			configMap := &corev1.ConfigMap{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: "with-secret-homer", Namespace: namespace}, configMap); err != nil {
				return err.Error()
			}
			return configMap.Data["config.yml"]
		}, 30*time.Second, 200*time.Millisecond).Should(ContainSubstring("from-secret"))
	})
})
