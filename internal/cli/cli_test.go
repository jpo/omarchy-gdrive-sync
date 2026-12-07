package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

func TestVersionAndStatusCommands(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	if !strings.Contains(buf.String(), "gdrive-sync "+Version) {
		t.Fatalf("unexpected version output: %q", buf.String())
	}

	buf.Reset()
	root.SetArgs([]string{"status"})
	if err := root.Execute(); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(buf.String(), "gdrive-sync Status") || !strings.Contains(buf.String(), "not initialized") {
		t.Fatalf("unexpected status output:\n%s", buf.String())
	}
}

func TestInitCommandFlagsAndMissingRootGuard(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	cfgPath := filepath.Join(tmp, "cfg", "gdrive-sync", "config.toml")
	localDir := filepath.Join(tmp, "GoogleDrive")

	// Seed a populated state.db while localDir does NOT exist; init must refuse to recreate localDir.
	st, err := state.Open(config.GetStateDBPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{RelPath: "doc.txt", ItemType: models.ItemTypeFile}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{
		"init",
		"--config", cfgPath,
		"--account-email", "user@example.com",
		"--client-id", "123.apps.googleusercontent.com",
		"--client-secret-ref", "op://Personal/GDrive/secret",
		"--local-dir", localDir,
		"--conflict-policy", "keep-both",
		"--delete-policy", "trash",
		"--workspace-files", "link",
		"--poll-interval", "120",
		"--include-folder", "Work",
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, err := os.Stat(localDir); !os.IsNotExist(err) {
		t.Fatal("init must not recreate missing local_dir when state.db tracks items")
	}

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if loaded.WorkspaceFiles != config.WorkspaceLink || loaded.ClientID != "123.apps.googleusercontent.com" {
		t.Fatalf("unexpected saved config: %+v", loaded)
	}
}

func TestSanitizeTerminal(t *testing.T) {
	got := sanitizeTerminal("evil\x1b[31m\nfile.txt")
	if strings.ContainsRune(got, '\x1b') || strings.ContainsRune(got, '\n') {
		t.Fatalf("control chars not neutralized: %q", got)
	}
}
