package omarchyplugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallAndUninstall(t *testing.T) {
	dest := filepath.Join(t.TempDir(), PluginID)

	installed, err := Install(dest, false)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if installed != dest {
		t.Fatalf("unexpected installed dir: %q", installed)
	}

	for _, rel := range []string{
		"manifest.json",
		"plugin/Panel.qml",
		"plugin/Service.qml",
		"plugin/Model.js",
		"plugin/bootstrap.sh",
		"plugin/i18n/en.json",
	} {
		full := filepath.Join(dest, rel)
		data, err := os.ReadFile(full)
		if err != nil || len(data) == 0 {
			t.Fatalf("expected non-empty %s, err=%v", rel, err)
		}
		if strings.HasSuffix(rel, ".sh") {
			fi, err := os.Stat(full)
			if err != nil || fi.Mode().Perm()&0o111 == 0 {
				t.Fatalf("expected %s to be executable, got mode %v err=%v", rel, fi.Mode().Perm(), err)
			}
		}
	}

	// Simulate git-managed plugin dir; Install must refuse without force.
	if err := os.MkdirAll(filepath.Join(dest, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dest, false); err == nil || !strings.Contains(err.Error(), "git-managed") {
		t.Fatalf("expected git-managed refusal without --force, got %v", err)
	}
	if _, err := Install(dest, true); err != nil {
		t.Fatalf("expected Install with force=true to succeed, got %v", err)
	}

	existed, err := Uninstall(dest)
	if err != nil || !existed {
		t.Fatalf("Uninstall failed: existed=%v err=%v", existed, err)
	}
	existed, err = Uninstall(dest)
	if err != nil || existed {
		t.Fatalf("second Uninstall should report existed=false: existed=%v err=%v", existed, err)
	}
}
