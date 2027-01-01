package homer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func assetSidecarConfig() *DeploymentConfig {
	return &DeploymentConfig{
		AssetsConfigMapName: "custom-assets",
		IconAliases:         map[string][]string{"favicon.ico": {"icons/favicon.ico"}},
	}
}

func TestSidecarCommandSkipsProjectionEntries(t *testing.T) {
	command := buildSidecarCommand(assetSidecarConfig())
	if strings.Contains(command, `/..?*`) {
		t.Fatalf("sidecar command still globs Kubernetes projection entries (..data and timestamp directories): %s", command)
	}
	if !strings.Contains(command, `"$1"/.[!.]*`) {
		t.Fatalf("sidecar command no longer stages user dotfiles: %s", command)
	}
	if err := exec.Command("sh", "-n", "-c", command).Run(); err != nil {
		t.Fatalf("sidecar command is not valid POSIX shell: %v", err)
	}
}

func TestSidecarCommandWithoutAssetsKeepsRefresh(t *testing.T) {
	command := buildSidecarCommand(&DeploymentConfig{})
	if strings.Contains(command, "homer_assets_sig") {
		t.Fatalf("guard added without a custom assets ConfigMap: %s", command)
	}
}

// projectAssets writes a ConfigMap-style projected volume: a timestamped
// directory, a ..data symlink to it, and a symlink per key.
func projectAssets(t *testing.T, root, generation string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(root, generation)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, name)
		_ = os.Remove(link)
		if err := os.Symlink(filepath.Join("..data", name), link); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "..") || entry.IsDir() {
			continue
		}
		if _, ok := files[entry.Name()]; !ok {
			_ = os.Remove(filepath.Join(root, entry.Name()))
		}
	}
	tmp := filepath.Join(root, "..data_tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(generation, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(root, "..data")); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarRefreshesAssetsOnlyWhenProjectionChanges(t *testing.T) {
	custom := t.TempDir()
	www := t.TempDir()
	state := t.TempDir()
	projectAssets(t, custom, "..2026_01_01_00_00_00.1", map[string]string{"favicon.ico": "v1", ".userdot": "dot"})

	command := buildSidecarCommand(assetSidecarConfig())
	loop := command[strings.Index(command, "while true; do ")+len("while true; do "):]
	loop = strings.TrimSuffix(loop, "sleep 5; done")
	loop = strings.NewReplacer("/custom-assets", custom, "/www/assets", www, "/operator-state", state).Replace(loop)
	run := func() {
		t.Helper()
		if out, err := exec.Command("sh", "-c", loop+" true").CombinedOutput(); err != nil {
			t.Fatalf("loop iteration failed: %v\n%s", err, out)
		}
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(www, name))
		return string(b)
	}

	run()
	if read("favicon.ico") != "v1" || read(filepath.Join("icons", "favicon.ico")) != "v1" || read(".userdot") != "dot" {
		t.Fatalf("initial staging failed: favicon=%q alias=%q dot=%q", read("favicon.ico"), read(filepath.Join("icons", "favicon.ico")), read(".userdot"))
	}
	for _, hidden := range []string{"..data", "..2026_01_01_00_00_00.1"} {
		if _, err := os.Lstat(filepath.Join(www, hidden)); err == nil {
			t.Fatalf("projection entry %s was staged into the assets directory", hidden)
		}
	}

	// Unchanged projection: the next poll must not restage anything.
	staged := filepath.Join(state, ".homer-operator-state", "staged")
	before, err := os.Stat(staged)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	run()
	after, err := os.Stat(staged)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("unchanged assets were restaged on the next poll")
	}

	// Changed projection: the next poll must pick up the new content.
	time.Sleep(1100 * time.Millisecond)
	projectAssets(t, custom, "..2026_01_01_00_05_00.2", map[string]string{"favicon.ico": "v2", ".userdot": "dot"})
	run()
	if read("favicon.ico") != "v2" || read(filepath.Join("icons", "favicon.ico")) != "v2" {
		t.Fatalf("updated assets were not staged: favicon=%q alias=%q", read("favicon.ico"), read(filepath.Join("icons", "favicon.ico")))
	}
}
