package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/gdrive"
	"github.com/jpo/omarchy-gdrive-sync/internal/systemd"
)

func resetSetupHooks(t *testing.T) {
	t.Helper()
	origAvail := opAvailableFn
	origRead := opReadSecretFn
	origTest := opTestSecretRefFn
	origSearch := opSearchGoogleFn
	origResolve := opResolveRefFn
	origSession := loadSessionFn
	origState := serviceStateFn
	origInstall := serviceInstallFn
	origSignal := serviceSignalFn
	origAction := serviceActionFn
	origLogin := setupLoginFn
	t.Cleanup(func() {
		opAvailableFn = origAvail
		opReadSecretFn = origRead
		opTestSecretRefFn = origTest
		opSearchGoogleFn = origSearch
		opResolveRefFn = origResolve
		loadSessionFn = origSession
		serviceStateFn = origState
		serviceInstallFn = origInstall
		serviceSignalFn = origSignal
		serviceActionFn = origAction
		setupLoginFn = origLogin
	})
}

func TestSetupWizardAutoImportsDownloadedCredentials(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	downloads := filepath.Join(tmp, "Downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatal(err)
	}
	credJSON := `{"installed":{"client_id":"123.apps.googleusercontent.com","client_secret":"sec-xyz","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token"}}`
	srcCred := filepath.Join(downloads, "client_secret_123.apps.googleusercontent.com.json")
	if err := os.WriteFile(srcCred, []byte(credJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	localDir := filepath.Join(tmp, "MyGDrive")
	cfgPath := filepath.Join(tmp, "cfg", "gdrive-sync", "config.toml")

	// Answers: import? Y, remove source? Y, localDir, workspace_files=link, customize? N
	input := strings.Join([]string{
		"y",
		"y",
		localDir,
		"link",
		"n",
	}, "\n") + "\n"

	root := NewRootCmd()
	var buf bytes.Buffer
	root.SetIn(strings.NewReader(input))
	root.SetOut(&buf)
	root.SetArgs([]string{
		"setup",
		"--config", cfgPath,
		"--downloads-dir", downloads,
		"--skip-login",
		"--skip-sync",
		"--skip-service",
		"--skip-plugin",
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("setup failed: %v\nOutput:\n%s", err, buf.String())
	}

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	wantCred := filepath.Join(tmp, "cfg", "gdrive-sync", "credentials.json")
	if loaded.CredentialsFile != wantCred || loaded.LocalDir != localDir || loaded.WorkspaceFiles != config.WorkspaceLink {
		t.Fatalf("unexpected setup config: %+v", loaded)
	}
	fi, err := os.Stat(wantCred)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected imported credentials 0600, got %v err=%v", fi.Mode().Perm(), err)
	}
	if _, err := os.Stat(srcCred); !os.IsNotExist(err) {
		t.Fatal("expected Downloads credentials copy to be removed")
	}
}

func TestSetupWizardWith1PasswordPickerAndDaemonInstall(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	downloads := filepath.Join(tmp, "Downloads")
	_ = os.MkdirAll(downloads, 0o755)

	opAvailableFn = func() bool { return true }
	opSearchGoogleFn = func(_ context.Context, clientID string) ([]gdrive.OnePasswordItem, error) {
		if clientID != "123.apps.googleusercontent.com" {
			t.Fatalf("unexpected clientID passed to search: %q", clientID)
		}
		return []gdrive.OnePasswordItem{
			{ID: "item-gdrive", Title: "Google Drive OAuth", VaultID: "v1", VaultName: "Personal", Username: "123.apps.googleusercontent.com"},
		}, nil
	}
	opResolveRefFn = func(_ context.Context, item gdrive.OnePasswordItem) (string, error) {
		return "op://Personal/" + item.ID + "/client_secret", nil
	}
	opTestSecretRefFn = func(_ context.Context, ref string) error {
		if ref != "op://Personal/item-gdrive/client_secret" {
			return errors.New("unexpected ref")
		}
		return nil
	}
	loadSessionFn = func() (*gdrive.PersistedSession, error) { return nil, os.ErrNotExist }

	loginCalled := false
	setupLoginFn = func(_ *cobra.Command, cfg config.SyncConfig, _ *bufio.Reader, _, _ bool) error {
		loginCalled = true
		if cfg.ClientID != "123.apps.googleusercontent.com" || cfg.ClientSecretRef != "op://Personal/item-gdrive/client_secret" {
			t.Fatalf("unexpected cfg passed to login: %+v", cfg)
		}
		return nil
	}

	serviceStateFn = func() string { return "not-installed" }
	installCalled := false
	serviceInstallFn = func(enable bool, _ string) (string, error) {
		installCalled = true
		if !enable {
			t.Fatal("expected enable=true on service install")
		}
		return filepath.Join(tmp, "gdrive-sync.service"), nil
	}

	localDir := filepath.Join(tmp, "GoogleDrive")
	// Input sequence:
	// 1. Selection: m (manual client_id + 1Password)
	// 2. Client ID: 123.apps.googleusercontent.com
	// 3. Secret source: 1 (auto-find in 1Password)
	// 4. Select item: 1
	// 5. Local folder: localDir
	// 6. Workspace policy: default (skip)
	// 7. Customize advanced?: n
	// 8. Enable background sync?: Y
	input := strings.Join([]string{
		"m",
		"123.apps.googleusercontent.com",
		"1",
		"1",
		localDir,
		"",
		"n",
		"y",
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--downloads-dir", downloads, "--skip-sync", "--skip-plugin"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed: %v\noutput:\n%s", err, out.String())
	}
	if !loginCalled {
		t.Fatal("expected setup to run login step")
	}
	if !installCalled {
		t.Fatal("expected setup to install and start systemd service")
	}

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("failed to load saved config: %v", err)
	}
	if cfg.ClientID != "123.apps.googleusercontent.com" || cfg.ClientSecretRef != "op://Personal/item-gdrive/client_secret" {
		t.Fatalf("unexpected saved config: %+v", cfg)
	}
	if !strings.Contains(out.String(), "All set!") {
		t.Fatalf("expected completion summary, got:\n%s", out.String())
	}
}

func TestSetupWizardFallsBackWhen1PasswordNotLinked(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	downloads := filepath.Join(tmp, "Downloads")
	_ = os.MkdirAll(downloads, 0o755)

	opAvailableFn = func() bool { return true }
	opSearchGoogleFn = func(_ context.Context, _ string) ([]gdrive.OnePasswordItem, error) {
		return nil, errors.New("[ERROR] no account found for filter")
	}
	loadSessionFn = func() (*gdrive.PersistedSession, error) { return nil, os.ErrNotExist }
	setupLoginFn = func(_ *cobra.Command, cfg config.SyncConfig, _ *bufio.Reader, _, _ bool) error {
		if cfg.ClientSecretRef != "" {
			t.Fatalf("expected blank client_secret_ref after manual fallback, got %q", cfg.ClientSecretRef)
		}
		return nil
	}
	serviceStateFn = func() string { return "active" }
	serviceSignalFn = func() bool { return true }
	restarted := false
	serviceActionFn = func(action string) systemd.CmdResult {
		if action == "restart" {
			restarted = true
		}
		return systemd.CmdResult{ExitCode: 0}
	}

	input := strings.Join([]string{
		"m",
		"123.apps.googleusercontent.com",
		"1", // 1Password -> fails
		"m", // back to source menu
		"2", // type manually on login
		"",  // default local dir
		"",  // default workspace policy
		"n", // no advanced
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--downloads-dir", downloads, "--skip-sync", "--skip-plugin"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed: %v\noutput:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Integrate with 1Password CLI") {
		t.Fatalf("expected 1Password CLI integration guidance in output:\n%s", out.String())
	}
	if !restarted {
		t.Fatal("expected active daemon to be restarted after creating new config")
	}
}

func TestResolveOAuthCredentialsOffersManualFallbackWhen1PasswordFails(t *testing.T) {
	resetSetupHooks(t)
	opReadSecretFn = func(_ context.Context, _ string) (string, error) {
		return "", errors.New("[ERROR] no account found for filter")
	}

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("n\n"))

	cfg := config.DefaultConfig()
	cfg.ClientID = "123.apps.googleusercontent.com"
	cfg.ClientSecretRef = "op://Personal/Google Drive/client_secret"

	_, err := resolveOAuthCredentials(cmd, cfg, nil, false)
	if err == nil {
		t.Fatal("expected error when user declines manual fallback")
	}
	if !strings.Contains(out.String(), "Integrate with 1Password CLI") {
		t.Fatalf("expected helpful 1Password diagnosis, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Enter your Google OAuth client secret manually instead?") {
		t.Fatalf("expected manual fallback prompt, got:\n%s", out.String())
	}
}

func TestSetupWizardUnchangedVsChangedConfigDaemonBehavior(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	existing := config.DefaultConfig()
	existing.ClientID = "123.apps.googleusercontent.com"
	existing.LocalDir = filepath.Join(tmp, "GoogleDrive")
	if _, err := config.Save(existing, ""); err != nil {
		t.Fatal(err)
	}

	loadSessionFn = func() (*gdrive.PersistedSession, error) {
		return &gdrive.PersistedSession{AccountEmail: "alice@gmail.com"}, nil
	}
	serviceStateFn = func() string { return "active" }
	signaled := false
	serviceSignalFn = func() bool { signaled = true; return true }
	restarted := false
	serviceActionFn = func(action string) systemd.CmdResult {
		if action == "restart" {
			restarted = true
		}
		return systemd.CmdResult{ExitCode: 0}
	}
	loginCalls := 0
	setupLoginFn = func(_ *cobra.Command, _ config.SyncConfig, _ *bufio.Reader, _, _ bool) error {
		loginCalls++
		return nil
	}

	// Case 1: Unchanged config -> signal only, no restart, keep existing session.
	input := strings.Join([]string{
		"y", // keep existing client_id
		"",  // keep local dir
		"",  // keep workspace policy
		"n", // no advanced
		"n", // don't sign in again
	}, "\n") + "\n"
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--skip-sync", "--skip-plugin"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed: %v\n%s", err, out.String())
	}
	if loginCalls != 0 {
		t.Fatalf("expected 0 login calls when keeping session, got %d", loginCalls)
	}
	if !signaled || restarted {
		t.Fatalf("expected unchanged config to signal active daemon without restarting; signaled=%v restarted=%v", signaled, restarted)
	}

	// Case 2: Changed workspace_files -> restart active daemon.
	signaled = false
	restarted = false
	input2 := strings.Join([]string{
		"y",    // keep client_id
		"",     // keep local dir
		"link", // change workspace policy
		"n",    // no advanced
		"y",    // re-sign in
	}, "\n") + "\n"
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetIn(strings.NewReader(input2))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--skip-sync", "--skip-plugin"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed on config change: %v\n%s", err, out.String())
	}
	if loginCalls != 1 {
		t.Fatalf("expected 1 login call, got %d", loginCalls)
	}
	if !restarted {
		t.Fatal("expected active daemon to restart when config changed")
	}
}

func TestSetupWizardPassesCustomConfigPathToInstalledDaemon(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	downloads := filepath.Join(tmp, "Downloads")
	_ = os.MkdirAll(downloads, 0o755)

	customCfg := filepath.Join(tmp, "custom dir", "my-config.toml")
	opAvailableFn = func() bool { return false }
	loadSessionFn = func() (*gdrive.PersistedSession, error) { return nil, os.ErrNotExist }
	setupLoginFn = func(_ *cobra.Command, _ config.SyncConfig, _ *bufio.Reader, _, _ bool) error { return nil }
	serviceStateFn = func() string { return "not-installed" }

	var gotExecStart string
	serviceInstallFn = func(enable bool, execStart string) (string, error) {
		if !enable {
			t.Fatal("expected enable=true")
		}
		gotExecStart = execStart
		return filepath.Join(tmp, "gdrive-sync.service"), nil
	}

	input := strings.Join([]string{
		"m",
		"123.apps.googleusercontent.com",
		filepath.Join(tmp, "GoogleDrive"),
		"",
		"n",
		"y",
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--config", customCfg, "--downloads-dir", downloads, "--skip-sync", "--skip-plugin"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --config failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(gotExecStart, "--config ") || !strings.Contains(gotExecStart, customCfg) {
		t.Fatalf("expected ExecStart to include custom --config path %q, got %q", customCfg, gotExecStart)
	}
}

func TestSetupWizardExitsOnEOF(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	downloads := filepath.Join(tmp, "Downloads")
	_ = os.MkdirAll(downloads, 0o755)

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--downloads-dir", downloads})

	err := cmd.Execute()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on closed stdin, got %v", err)
	}
}

func TestServiceStartAutoInstallsWhenMissing(t *testing.T) {
	resetSetupHooks(t)
	serviceStateFn = func() string { return "not-installed" }
	installed := false
	serviceInstallFn = func(enable bool, _ string) (string, error) {
		installed = true
		if !enable {
			t.Fatal("expected enable=true")
		}
		return "/tmp/gdrive-sync.service", nil
	}
	serviceActionFn = func(action string) systemd.CmdResult {
		t.Fatalf("did not expect ServiceAction(%q) when unit is not installed", action)
		return systemd.CmdResult{}
	}

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "start"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service start failed: %v", err)
	}
	if !installed {
		t.Fatal("expected service start to auto-install missing unit")
	}
	if !strings.Contains(out.String(), "Installed and started") {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func TestServiceInstallPreservesAndOverridesCustomConfig(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	unitPath := systemd.GetUnitPath()
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existingUnit := systemd.RenderUnitFile(`/old/bin/gdrive-sync daemon --config "/custom/my config.toml"`)
	if err := os.WriteFile(unitPath, []byte(existingUnit), 0o644); err != nil {
		t.Fatal(err)
	}

	var gotEnable bool
	var gotExecStart string
	serviceInstallFn = func(enable bool, execStart string) (string, error) {
		gotEnable = enable
		gotExecStart = execStart
		return unitPath, nil
	}

	// 1. Default `service install --enable` preserves existing --config while replacing old binary.
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--enable"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --enable failed: %v", err)
	}
	if !gotEnable {
		t.Fatal("expected enable=true")
	}
	if !strings.HasSuffix(gotExecStart, ` daemon --config "/custom/my config.toml"`) {
		t.Fatalf("expected preserved custom config in ExecStart, got %q", gotExecStart)
	}
	if strings.HasPrefix(gotExecStart, "/old/bin/gdrive-sync") {
		t.Fatalf("expected old binary to be replaced, got %q", gotExecStart)
	}

	// 2. Inactive branch `service install --enable=false` also preserves existing --config.
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--enable=false"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --enable=false failed: %v", err)
	}
	if gotEnable {
		t.Fatal("expected enable=false")
	}
	if !strings.HasSuffix(gotExecStart, ` daemon --config "/custom/my config.toml"`) {
		t.Fatalf("expected preserved custom config with --enable=false, got %q", gotExecStart)
	}

	// 3. Explicit --config overrides the existing unit's config path.
	overrideCfg := filepath.Join(tmp, "other.toml")
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--config", overrideCfg})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --config failed: %v", err)
	}
	if !strings.HasSuffix(gotExecStart, " daemon --config "+overrideCfg) {
		t.Fatalf("expected overridden config %q in ExecStart, got %q", overrideCfg, gotExecStart)
	}

	// 4. Explicit --config="" clears the custom config back to default.
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--config", ""})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --config '' failed: %v", err)
	}
	if strings.Contains(gotExecStart, "--config") {
		t.Fatalf("expected --config to be cleared when explicitly empty, got %q", gotExecStart)
	}
}
