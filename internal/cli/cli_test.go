package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
	"github.com/jpo/omarchy-gdrive-sync/internal/statusfile"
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

func TestStatusJSONActivityAndPluginCommands(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	cfg := config.DefaultConfig()
	cfg.AccountEmail = "alice@gmail.com"
	cfg.LocalDir = filepath.Join(tmp, "GoogleDrive")
	if _, err := config.Save(cfg, ""); err != nil {
		t.Fatal(err)
	}

	st, err := state.Open(config.GetStateDBPath())
	if err != nil {
		t.Fatal(err)
	}
	sz := int64(2048)
	_ = st.Upsert(state.SyncRecord{RelPath: "Docs/plan.md", ItemType: models.ItemTypeFile, LocalSize: &sz, LastSyncedAt: 1700000200})
	_ = st.RecordEvents([]state.SyncEvent{{OccurredAt: 1700000200, Action: "uploaded", RelPath: "Docs/plan.md"}})
	_ = st.Close()

	if err := statusfile.Write(config.GetStatusPath(), statusfile.LiveStatus{
		State:        "idle",
		AccountEmail: "alice@gmail.com",
		LocalDir:     cfg.LocalDir,
		TrackedFiles: 1,
	}); err != nil {
		t.Fatal(err)
	}

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{"status", "--json", "--limit", "10"})
	if err := root.Execute(); err != nil {
		t.Fatalf("status --json failed: %v", err)
	}
	var report StatusReport
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		t.Fatalf("failed to parse status JSON: %v\n%s", err, buf.String())
	}
	if !report.Configured || report.AccountEmail != "alice@gmail.com" || report.TrackedFiles != 1 {
		t.Fatalf("unexpected status report: %+v", report)
	}
	if report.Version != Version {
		t.Fatalf("expected status version %q, got %q", Version, report.Version)
	}
	if len(report.RecentEvents) != 1 || len(report.RecentFiles) != 1 {
		t.Fatalf("expected 1 recent event and 1 recent file, got %d/%d", len(report.RecentEvents), len(report.RecentFiles))
	}

	buf.Reset()
	root.SetArgs([]string{"activity", "--json", "-n", "10"})
	if err := root.Execute(); err != nil {
		t.Fatalf("activity --json failed: %v", err)
	}
	var act ActivityReport
	if err := json.Unmarshal(buf.Bytes(), &act); err != nil {
		t.Fatalf("failed to parse activity JSON: %v", err)
	}
	if len(act.RecentEvents) != 1 || act.RecentEvents[0].RelPath != "Docs/plan.md" {
		t.Fatalf("unexpected activity report: %+v", act)
	}

	pluginDir := filepath.Join(tmp, "plugins", "io.github.jpo.gdrive-sync")
	buf.Reset()
	root.SetArgs([]string{"plugin", "install", "--dir", pluginDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("plugin install failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pluginDir, "manifest.json")); err != nil {
		t.Fatalf("expected installed manifest.json: %v", err)
	}

	buf.Reset()
	root.SetArgs([]string{"plugin", "uninstall", "--dir", pluginDir})
	if err := root.Execute(); err != nil {
		t.Fatalf("plugin uninstall failed: %v", err)
	}
	if _, err := os.Stat(pluginDir); !os.IsNotExist(err) {
		t.Fatalf("expected plugin dir removed after uninstall")
	}
}
