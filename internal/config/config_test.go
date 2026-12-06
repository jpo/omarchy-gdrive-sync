package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigValid(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig should be valid, got %v", err)
	}
	if cfg.WorkspaceFiles != WorkspaceSkip {
		t.Fatalf("expected workspace_files=skip, got %q", cfg.WorkspaceFiles)
	}
	if cfg.ConflictPolicy != ConflictKeepBoth {
		t.Fatalf("expected conflict_policy=keep-both, got %q", cfg.ConflictPolicy)
	}
	if cfg.DeletePolicy != DeleteTrash {
		t.Fatalf("expected delete_policy=trash, got %q", cfg.DeletePolicy)
	}
	if cfg.PollIntervalSeconds != 120 {
		t.Fatalf("expected poll_interval_seconds=120, got %d", cfg.PollIntervalSeconds)
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "sub", "config.toml")

	cfg := DefaultConfig()
	cfg.AccountEmail = "user@example.com"
	cfg.ClientID = "12345.apps.googleusercontent.com"
	cfg.ClientSecretRef = "op://Personal/Google Drive/client_secret"
	cfg.LocalDir = filepath.Join(tmp, "drive")
	cfg.WorkspaceFiles = WorkspaceLink
	cfg.IncludeFolders = []string{"/Docs/", "Work/Reports/"}

	saved, err := Save(cfg, cfgPath)
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if saved != cfgPath {
		t.Fatalf("unexpected saved path: %s", saved)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.AccountEmail != "user@example.com" {
		t.Fatalf("unexpected email: %q", loaded.AccountEmail)
	}
	if loaded.WorkspaceFiles != WorkspaceLink {
		t.Fatalf("unexpected workspace_files: %q", loaded.WorkspaceFiles)
	}
	if len(loaded.IncludeFolders) != 2 || loaded.IncludeFolders[0] != "Docs" || loaded.IncludeFolders[1] != "Work/Reports" {
		t.Fatalf("unexpected include_folders: %v", loaded.IncludeFolders)
	}
}

func TestRejectPlaintextSecretsInConfigTOML(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name string
		body string
	}{
		{"client_secret", `client_secret = "GOCSPX-plaintext"`},
		{"refresh_token", `refresh_token = "1//0abc"`},
		{"access_token", `access_token = "ya29.abc"`},
		{"password", `password = "hunter2"`},
		{"non_op_ref", `client_secret_ref = "GOCSPX-plaintext"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, tc.name+".toml")
			if err := os.WriteFile(p, []byte(tc.body+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(p)
			if err == nil {
				t.Fatalf("expected Load to reject %s", tc.name)
			}
		})
	}
}

func TestValidationErrors(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*SyncConfig)
		substr string
	}{
		{"bad_poll", func(c *SyncConfig) { c.PollIntervalSeconds = 10 }, "poll_interval_seconds"},
		{"bad_debounce", func(c *SyncConfig) { c.DebounceSeconds = 0 }, "debounce_seconds"},
		{"bad_conflict", func(c *SyncConfig) { c.ConflictPolicy = "nuke" }, "conflict_policy"},
		{"bad_delete", func(c *SyncConfig) { c.DeletePolicy = "shred" }, "delete_policy"},
		{"bad_workspace", func(c *SyncConfig) { c.WorkspaceFiles = "sync" }, "workspace_files"},
		{"bad_max_size", func(c *SyncConfig) { c.MaxFileSizeMB = -1 }, "max_file_size_mb"},
		{"bad_scan_workers", func(c *SyncConfig) { c.ScanWorkers = 0 }, "scan_workers"},
		{"bad_transfer_workers", func(c *SyncConfig) { c.TransferWorkers = 99 }, "transfer_workers"},
		{"ctrl_char_ref", func(c *SyncConfig) { c.ClientSecretRef = "op://vault/item/field\n" }, "control characters"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("expected error containing %q, got %v", tc.substr, err)
			}
		})
	}
}
