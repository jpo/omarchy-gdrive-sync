package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/engine"
	"github.com/jpo/omarchy-gdrive-sync/internal/gdrive"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/omarchyplugin"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
	"github.com/jpo/omarchy-gdrive-sync/internal/statusfile"
	"github.com/jpo/omarchy-gdrive-sync/internal/systemd"
)

const (
	googleConsoleProjectURL  = "https://console.cloud.google.com/projectcreate"
	googleConsoleDriveAPIURL = "https://console.cloud.google.com/apis/library/drive.googleapis.com"
	googleConsoleAudienceURL = "https://console.cloud.google.com/auth/audience"
	googleConsoleClientsURL  = "https://console.cloud.google.com/auth/clients/create"
)

// Injectable hooks for deterministic unit testing of interactive setup, login, and service flows.
var (
	opAvailableFn     = gdrive.Is1PasswordAvailable
	opReadSecretFn    = gdrive.ReadSecretFrom1Password
	opTestSecretRefFn = gdrive.Test1PasswordSecretRef
	opSearchGoogleFn  = gdrive.Search1PasswordGoogleItems
	opResolveRefFn    = gdrive.Resolve1PasswordSecretRef
	loadSessionFn     = func() (*gdrive.PersistedSession, error) { return gdrive.LoadSession("") }
	serviceStateFn    = systemd.GetServiceState
	serviceInstallFn  = systemd.InstallService
	serviceSignalFn   = systemd.SignalServiceSync
	serviceActionFn   = systemd.ServiceAction
	setupLoginFn      = func(cmd *cobra.Command, cfg config.SyncConfig, reader *bufio.Reader, noBrowser, promptSecret bool) error {
		return performLoginWithReader(cmd, cfg, reader, noBrowser, promptSecret)
	}
)

func promptYesNo(in *bufio.Reader, out io.Writer, label string, defaultYes bool) (bool, error) {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	for {
		fmt.Fprintf(out, "%s %s: ", label, hint)
		line, err := in.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				if line == "" {
					return false, io.EOF
				}
			} else {
				return false, err
			}
		}
		val := strings.ToLower(strings.TrimSpace(line))
		if val == "" {
			return defaultYes, nil
		}
		if val == "y" || val == "yes" {
			return true, nil
		}
		if val == "n" || val == "no" {
			return false, nil
		}
		if errors.Is(err, io.EOF) {
			return false, io.EOF
		}
		fmt.Fprintln(out, "Please answer 'y' or 'n'.")
	}
}

// cleanUserPath normalizes paths pasted or dragged into a terminal (trimming quotes and unescaping spaces).
func cleanUserPath(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			s = s[1 : len(s)-1]
		}
	}
	s = strings.ReplaceAll(s, `\ `, " ")
	return strings.TrimSpace(s)
}

func printGoogleCloudWalkthrough(out io.Writer) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Google Drive requires a personal Desktop OAuth 2.0 client (one-time ~2 min setup):")
	fmt.Fprintf(out, "  1. Create or select a project:    %s\n", googleConsoleProjectURL)
	fmt.Fprintf(out, "  2. Enable Google Drive API:       %s\n", googleConsoleDriveAPIURL)
	fmt.Fprintf(out, "  3. Configure OAuth Audience:      %s\n", googleConsoleAudienceURL)
	fmt.Fprintln(out, "     - Choose External -> add your email under Test users (or click Publish App to avoid 7-day token expiry)")
	fmt.Fprintf(out, "  4. Create Desktop app client:     %s\n", googleConsoleClientsURL)
	fmt.Fprintln(out, "     - Application type: Desktop app -> click Download JSON (saves to ~/Downloads)")
	fmt.Fprintln(out)
}

func configureClientSecretSource(ctx context.Context, in *bufio.Reader, out io.Writer, clientID, existingRef string) (string, error) {
	fmt.Fprintln(out, "Your OAuth client secret is only used during login/reauth and is never saved in plain text in config.toml.")
	if !opAvailableFn() {
		fmt.Fprintln(out, "You'll be prompted for your client secret when signing in (or leave blank for a public client).")
		return "", nil
	}

	for {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "How would you like to provide your Google OAuth client secret?")
		fmt.Fprintln(out, "  [1] Find it automatically in 1Password (recommended)")
		fmt.Fprintln(out, "  [2] Type it manually when signing in")
		nextIdx := 3
		keepIdx := -1
		if existingRef != "" {
			keepIdx = nextIdx
			fmt.Fprintf(out, "  [%d] Keep current 1Password reference (%s)\n", keepIdx, sanitizeTerminal(existingRef))
			nextIdx++
		}
		manualRefIdx := nextIdx
		fmt.Fprintf(out, "  [%d] Enter a 1Password op:// reference manually\n", manualRefIdx)

		defaultChoice := "1"
		if existingRef != "" {
			defaultChoice = strconv.Itoa(keepIdx)
		}
		choice, err := promptLine(in, out, "Choose an option", defaultChoice)
		if err != nil {
			return "", err
		}
		switch strings.TrimSpace(choice) {
		case "1":
			ref, ok, err := pickGoogleSecretFrom1Password(ctx, in, out, clientID)
			if err != nil {
				return "", err
			}
			if ok {
				return ref, nil
			}
		case "2":
			fmt.Fprintln(out, "OK — gdrive-sync will prompt for your client secret whenever signing in (no secret is saved to disk).")
			return "", nil
		default:
			if keepIdx > 0 && strings.TrimSpace(choice) == strconv.Itoa(keepIdx) {
				fmt.Fprintf(out, "Verifying 1Password reference (%s)...\n", sanitizeTerminal(existingRef))
				if err := opTestSecretRefFn(ctx, existingRef); err != nil {
					fmt.Fprintf(out, "Could not read %s:\n  %s\n", sanitizeTerminal(existingRef), sanitizeTerminal(gdrive.Diagnose1PasswordError(err)))
					continue
				}
				fmt.Fprintln(out, "Verified 1Password reference.")
				return existingRef, nil
			}
			if strings.TrimSpace(choice) == strconv.Itoa(manualRefIdx) {
				ref, ok, err := promptManual1PasswordRef(ctx, in, out, existingRef)
				if err != nil {
					return "", err
				}
				if ok {
					return ref, nil
				}
				continue
			}
			fmt.Fprintln(out, "Please choose one of the numbered options above.")
		}
	}
}

func promptManual1PasswordRef(ctx context.Context, in *bufio.Reader, out io.Writer, existingRef string) (string, bool, error) {
	for {
		ref, err := promptLine(in, out, "1Password secret reference (op://Vault/Item/client_secret, or blank to go back)", existingRef)
		if err != nil {
			return "", false, err
		}
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return "", false, nil
		}
		if !strings.HasPrefix(ref, "op://") {
			fmt.Fprintln(out, "A 1Password secret reference must start with 'op://'.")
			continue
		}
		fmt.Fprintf(out, "Verifying %s...\n", sanitizeTerminal(ref))
		if err := opTestSecretRefFn(ctx, ref); err != nil {
			fmt.Fprintf(out, "Could not read that reference:\n  %s\n", sanitizeTerminal(gdrive.Diagnose1PasswordError(err)))
			retry, rErr := promptYesNo(in, out, "Try another op:// reference?", true)
			if rErr != nil {
				return "", false, rErr
			}
			if !retry {
				return "", false, nil
			}
			continue
		}
		fmt.Fprintln(out, "Verified 1Password reference.")
		return ref, true, nil
	}
}

func pickGoogleSecretFrom1Password(ctx context.Context, in *bufio.Reader, out io.Writer, clientID string) (string, bool, error) {
	for {
		fmt.Fprintln(out, "Searching 1Password for Google Drive / Google Cloud OAuth items (approve in 1Password if prompted)...")
		items, err := opSearchGoogleFn(ctx, clientID)
		if err != nil {
			fmt.Fprintf(out, "\n1Password lookup failed:\n  %s\n\n", sanitizeTerminal(gdrive.Diagnose1PasswordError(err)))
			action, pErr := promptLine(in, out, "Press [r] to retry after enabling CLI integration, or [m] to choose another option", "r")
			if pErr != nil {
				return "", false, pErr
			}
			if strings.EqualFold(strings.TrimSpace(action), "r") {
				continue
			}
			return "", false, nil
		}

		if len(items) == 0 {
			fmt.Fprintln(out, "No Google Drive / Google Cloud OAuth items were found in 1Password.")
			useManual, pErr := promptYesNo(in, out, "Type your client secret manually on login instead?", true)
			if pErr != nil {
				return "", false, pErr
			}
			if useManual {
				return "", true, nil
			}
			return "", false, nil
		}

		fmt.Fprintln(out)
		fmt.Fprintln(out, "Matching 1Password items:")
		for i, it := range items {
			desc := sanitizeTerminal(it.Title)
			if it.Username != "" {
				desc += fmt.Sprintf(" (%s)", sanitizeTerminal(it.Username))
			}
			if it.VaultName != "" {
				desc += fmt.Sprintf(" — %s", sanitizeTerminal(it.VaultName))
			}
			fmt.Fprintf(out, "  [%d] %s\n", i+1, desc)
		}
		fmt.Fprintln(out, "  [0] Back / choose another option")

		sel, err := promptLine(in, out, "Select your Google OAuth item", "1")
		if err != nil {
			return "", false, err
		}
		idx, convErr := strconv.Atoi(strings.TrimSpace(sel))
		if convErr != nil || idx < 0 || idx > len(items) {
			fmt.Fprintln(out, "Invalid selection. Please enter a number from the list.")
			continue
		}
		if idx == 0 {
			return "", false, nil
		}

		chosen := items[idx-1]
		ref, err := opResolveRefFn(ctx, chosen)
		if err != nil {
			fmt.Fprintf(out, "Could not inspect selected item:\n  %s\n", sanitizeTerminal(gdrive.Diagnose1PasswordError(err)))
			continue
		}
		fmt.Fprintf(out, "Verifying 1Password reference (%s)...\n", sanitizeTerminal(ref))
		if err := opTestSecretRefFn(ctx, ref); err != nil {
			fmt.Fprintf(out, "Could not read secret from that item:\n  %s\n", sanitizeTerminal(gdrive.Diagnose1PasswordError(err)))
			continue
		}
		fmt.Fprintln(out, "Verified 1Password reference.")
		return ref, true, nil
	}
}

func printDryRunSummary(out io.Writer, res *models.SyncResult) {
	if res == nil || len(res.ActionsPlanned) == 0 {
		fmt.Fprintln(out, "Already in sync (no actions needed).")
		return
	}
	var mkdirLocal, mkdirRemote, downloads, uploads, delLocal, delRemote, conflicts int
	for _, a := range res.ActionsPlanned {
		switch a.Kind {
		case models.ActionMkdirLocal:
			mkdirLocal++
		case models.ActionMkdirRemote:
			mkdirRemote++
		case models.ActionDownload:
			downloads++
		case models.ActionUpload:
			uploads++
		case models.ActionDeleteLocal:
			delLocal++
		case models.ActionDeleteRemote:
			delRemote++
		case models.ActionConflictKeepBoth:
			conflicts++
		}
	}
	fmt.Fprintf(out,
		"Dry-run summary: %d folder(s) to create locally, %d file(s) to download, %d upload(s), %d remote folder(s), %d local delete(s), %d remote delete(s), %d conflict(s)\n",
		mkdirLocal, downloads, uploads, mkdirRemote, delLocal, delRemote, conflicts,
	)
	if len(res.Skipped) > 0 {
		fmt.Fprintf(out, "Skipped items: %d\n", len(res.Skipped))
		limit := len(res.Skipped)
		if limit > 5 {
			limit = 5
		}
		for _, s := range res.Skipped[:limit] {
			fmt.Fprintf(out, "  - %s: %s\n", sanitizeTerminal(s.RelPath), sanitizeTerminal(s.Message))
		}
		if len(res.Skipped) > limit {
			fmt.Fprintf(out, "  ... and %d more\n", len(res.Skipped)-limit)
		}
	}
}

func refreshBarWidgetQuiet() {
	if _, err := exec.LookPath("omarchy-shell"); err != nil {
		return
	}
	_ = exec.Command("omarchy-shell", "-q", omarchyplugin.PluginID, "refresh").Run()
}

func newSetupCmd() *cobra.Command {
	var (
		configPath   string
		downloadsDir string
		noBrowser    bool
		skipLogin    bool
		skipSync     bool
		skipService  bool
		skipPlugin   bool
	)

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Guided step-by-step setup wizard for Google Drive OAuth, sync, daemon, and Omarchy bar widget.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			reader := bufio.NewReader(cmd.InOrStdin())
			out := cmd.OutOrStdout()
			ctx := cmd.Context()

			cfgPath := configPath
			if cfgPath == "" {
				cfgPath = config.GetConfigPath()
			}
			existing := config.DefaultConfig()
			existingLoaded := false
			if loaded, err := config.Load(cfgPath); err == nil {
				existing = loaded
				existingLoaded = true
			}
			cfg := existing

			fmt.Fprintln(out, "Google Drive Setup")
			fmt.Fprintln(out, "------------------")
			fmt.Fprintln(out, "This wizard configures Google Drive OAuth credentials, signs in, and enables automatic background sync.")
			fmt.Fprintln(out)

			// Step 1: OAuth credentials discovery / walkthrough / import.
			fmt.Fprintln(out, "Step 1 of 5: Google Cloud Desktop OAuth Credentials")
			credsConfigured := false

			// Check already-configured credentials file or default ~/.config/gdrive-sync/credentials.json.
			existingCredPath := cfg.CredentialsFile
			if existingCredPath == "" && cfg.ClientID == "" {
				defCred := gdrive.DefaultCredentialsPath()
				if _, err := os.Stat(defCred); err == nil {
					existingCredPath = defCred
				}
			}
			if existingCredPath != "" {
				if _, err := gdrive.LoadOAuthCredentialsFromFile(existingCredPath); err == nil {
					useExisting, err := promptYesNo(reader, out, fmt.Sprintf("Use existing OAuth credentials at %s?", existingCredPath), true)
					if err != nil {
						return err
					}
					if useExisting {
						cfg.CredentialsFile = existingCredPath
						cfg.ClientID = ""
						cfg.ClientSecretRef = ""
						credsConfigured = true
					}
				}
			} else if cfg.ClientID != "" {
				useExisting, err := promptYesNo(reader, out, fmt.Sprintf("Keep existing OAuth client_id (%s)?", sanitizeTerminal(cfg.ClientID)), true)
				if err != nil {
					return err
				}
				if useExisting {
					credsConfigured = true
				}
			}

			// Helper to offer importing the newest valid JSON found in downloadsDir.
			tryImportFromDownloads := func() (bool, error) {
				candidates := gdrive.FindDownloadedOAuthCredentials(downloadsDir)
				if len(candidates) == 0 {
					return false, nil
				}
				chosen := candidates[0]
				fmt.Fprintf(out, "Found Google OAuth credentials JSON: %s\n", sanitizeTerminal(chosen))
				ok, err := promptYesNo(reader, out, fmt.Sprintf("Import securely to %s (chmod 0600)?", gdrive.DefaultCredentialsPath()), true)
				if err != nil {
					return false, err
				}
				if !ok {
					return false, nil
				}
				removeSrc, err := promptYesNo(reader, out, "Remove the original copy from Downloads after importing?", true)
				if err != nil {
					return false, err
				}
				savedPath, _, err := gdrive.ImportOAuthCredentials(chosen, gdrive.DefaultCredentialsPath(), removeSrc)
				if err != nil {
					fmt.Fprintf(out, "Could not import %s: %v\n", sanitizeTerminal(chosen), err)
					return false, nil
				}
				cfg.CredentialsFile = savedPath
				cfg.ClientID = ""
				cfg.ClientSecretRef = ""
				fmt.Fprintf(out, "Imported credentials securely to %s (0600).\n", savedPath)
				return true, nil
			}

			if !credsConfigured {
				imported, err := tryImportFromDownloads()
				if err != nil {
					return err
				}
				credsConfigured = imported
			}

			if !credsConfigured {
				printGoogleCloudWalkthrough(out)
				for !credsConfigured {
					fmt.Fprintln(out, "Choose an option:")
					fmt.Fprintln(out, "  [Enter] Re-scan ~/Downloads after downloading the JSON")
					fmt.Fprintln(out, "  [o]     Open Google Cloud Console in your browser")
					fmt.Fprintln(out, "  [p]     Enter (or drag-and-drop) path to a credentials JSON file")
					fmt.Fprintln(out, "  [m]     Enter client_id + 1Password / manual client secret")
					choice, err := promptLine(reader, out, "Selection", "")
					if err != nil {
						return err
					}
					switch strings.ToLower(strings.TrimSpace(choice)) {
					case "":
						imported, err := tryImportFromDownloads()
						if err != nil {
							return err
						}
						if imported {
							credsConfigured = true
						} else {
							fmt.Fprintln(out, "No Google OAuth credentials JSON found in ~/Downloads yet.")
						}
					case "o":
						if noBrowser {
							fmt.Fprintf(out, "Open in browser: %s\n", googleConsoleDriveAPIURL)
						} else if err := gdrive.OpenGoogleConsoleURL(googleConsoleDriveAPIURL); err != nil {
							fmt.Fprintf(out, "Could not launch browser (%v). Open: %s\n", err, googleConsoleDriveAPIURL)
						} else {
							fmt.Fprintln(out, "Opened Google Cloud Console. Download the Desktop OAuth JSON, then press Enter.")
						}
					case "p":
						rawPath, err := promptLine(reader, out, "Path to downloaded Google OAuth JSON", "")
						if err != nil {
							return err
						}
						cleaned := cleanUserPath(rawPath)
						if cleaned == "" {
							continue
						}
						removeSrc, err := promptYesNo(reader, out, "Remove original file after importing securely?", false)
						if err != nil {
							return err
						}
						savedPath, _, err := gdrive.ImportOAuthCredentials(cleaned, gdrive.DefaultCredentialsPath(), removeSrc)
						if err != nil {
							fmt.Fprintf(out, "Invalid credentials file: %v\n", err)
							continue
						}
						cfg.CredentialsFile = savedPath
						cfg.ClientID = ""
						cfg.ClientSecretRef = ""
						fmt.Fprintf(out, "Imported credentials securely to %s (0600).\n", savedPath)
						credsConfigured = true
					case "m":
						cid, err := promptLine(reader, out, "Google OAuth Client ID", cfg.ClientID)
						if err != nil {
							return err
						}
						cid = strings.TrimSpace(cid)
						if cid == "" {
							fmt.Fprintln(out, "Client ID cannot be empty.")
							continue
						}
						secRef, err := configureClientSecretSource(ctx, reader, out, cid, cfg.ClientSecretRef)
						if err != nil {
							return err
						}
						cfg.CredentialsFile = ""
						cfg.ClientID = cid
						cfg.ClientSecretRef = secRef
						credsConfigured = true
					default:
						// If the user pasted a file path directly at the selection prompt, try importing it!
						cleaned := cleanUserPath(choice)
						if _, statErr := os.Stat(config.ExpandPath(cleaned)); statErr == nil {
							savedPath, _, impErr := gdrive.ImportOAuthCredentials(cleaned, gdrive.DefaultCredentialsPath(), false)
							if impErr == nil {
								cfg.CredentialsFile = savedPath
								cfg.ClientID = ""
								cfg.ClientSecretRef = ""
								fmt.Fprintf(out, "Imported credentials securely to %s (0600).\n", savedPath)
								credsConfigured = true
								continue
							}
						}
						fmt.Fprintln(out, "Unrecognized option; press Enter to re-scan, or choose o, p, or m.")
					}
				}
			}

			// Step 2: Folder & sync preferences.
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Step 2 of 5: Local Folder & Sync Preferences")
			localDir, err := promptLine(reader, out, "Local sync folder", cfg.LocalDir)
			if err != nil {
				return err
			}
			cfg.LocalDir = config.ExpandPath(cleanUserPath(localDir))

			fmt.Fprintln(out, "  Workspace docs: skip (binary files only) | link (clickable .desktop shortcuts) | export (read-only .docx/.xlsx/.pptx)")
			ws, err := promptLine(reader, out, "Google Workspace files policy", string(cfg.WorkspaceFiles))
			if err != nil {
				return err
			}
			cfg.WorkspaceFiles = config.WorkspacePolicy(strings.TrimSpace(ws))

			customize, err := promptYesNo(reader, out, "Customize advanced settings (conflict/delete policies, poll interval, include folders)?", false)
			if err != nil {
				return err
			}
			if customize {
				cp, err := promptLine(reader, out, "Conflict policy (keep-both/prefer-local/prefer-remote)", string(cfg.ConflictPolicy))
				if err != nil {
					return err
				}
				cfg.ConflictPolicy = config.ConflictPolicy(cp)

				dp, err := promptLine(reader, out, "Delete policy (trash/delete/ignore)", string(cfg.DeletePolicy))
				if err != nil {
					return err
				}
				cfg.DeletePolicy = config.DeletePolicy(dp)

				pi, err := promptLine(reader, out, "Remote poll interval (seconds)", strconv.Itoa(cfg.PollIntervalSeconds))
				if err != nil {
					return err
				}
				n, err := strconv.Atoi(pi)
				if err != nil {
					return fmt.Errorf("invalid poll interval %q: %w", pi, err)
				}
				cfg.PollIntervalSeconds = n

				inc, err := promptLine(reader, out, "Include only specific top-level folders (comma-separated, blank for all)", strings.Join(cfg.IncludeFolders, ","))
				if err != nil {
					return err
				}
				var folders []string
				for _, part := range strings.Split(inc, ",") {
					part = strings.Trim(strings.TrimSpace(part), "/")
					if part != "" {
						folders = append(folders, part)
					}
				}
				cfg.IncludeFolders = folders
			}

			cfg.Normalize()
			configChanged := !existingLoaded || !reflect.DeepEqual(existing, cfg)
			credsChanged := existingLoaded && (existing.CredentialsFile != cfg.CredentialsFile || existing.ClientID != cfg.ClientID)

			savedCfg, err := config.Save(cfg, cfgPath)
			if err != nil {
				return fmt.Errorf("invalid configuration: %w", err)
			}
			ensureLocalDirSafe(out, cfg.LocalDir)
			fmt.Fprintf(out, "Saved configuration to %s\n", savedCfg)

			customExecStart := ""
			if configPath != "" {
				defaultPath := config.GetConfigPath()
				absSaved, err1 := filepath.Abs(savedCfg)
				absDefault, err2 := filepath.Abs(defaultPath)
				if err1 != nil || err2 != nil || filepath.Clean(absSaved) != filepath.Clean(absDefault) {
					customExecStart = systemd.ResolveExecStartWithConfig(savedCfg)
				}
			}

			// Step 3: OAuth login.
			if !skipLogin {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Step 3 of 5: Sign in with Google Drive")
				needLogin := true
				if !credsChanged {
					if sess, err := loadSessionFn(); err == nil && sess != nil {
						label := "existing cached session"
						if sess.AccountEmail != "" {
							label = sanitizeTerminal(sess.AccountEmail)
						}
						reauth, err := promptYesNo(reader, out, fmt.Sprintf("Already signed in (%s). Sign in again?", label), false)
						if err != nil {
							return err
						}
						needLogin = reauth
						if !needLogin {
							fmt.Fprintln(out, "Keeping existing Google Drive session.")
						}
					}
				}
				for needLogin {
					err := setupLoginFn(cmd, cfg, reader, noBrowser, false)
					if err == nil {
						break
					}
					fmt.Fprintf(out, "\nSign-in failed: %s\n", sanitizeTerminal(err.Error()))
					retry, rErr := promptYesNo(reader, out, "Would you like to try signing in again?", true)
					if rErr != nil {
						return rErr
					}
					if !retry {
						return err
					}
				}
				if sess, err := loadSessionFn(); err == nil && sess != nil && sess.AccountEmail != "" && cfg.AccountEmail == "" {
					cfg.AccountEmail = sess.AccountEmail
					_, _ = config.Save(cfg, cfgPath)
				}
			}

			// Step 4: Preview & initial sync.
			if !skipSync {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Step 4 of 5: Preview & Initial Sync")
				if err := runSetupSyncPhase(ctx, reader, out, cfg); err != nil {
					return err
				}
			}

			// Step 5: Background systemd daemon & Omarchy bar widget.
			svcState := serviceStateFn()
			if !skipService || !skipPlugin {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Step 5 of 5: Automatic Background Sync & Omarchy Bar Widget")
			}
			if !skipService {
				if svcState == "active" {
					if customExecStart != "" {
						unitPath, err := serviceInstallFn(true, customExecStart)
						if err != nil {
							return fmt.Errorf("failed to update background sync service: %w", err)
						}
						fmt.Fprintf(out, "Updated and restarted background sync service (%s) with custom config.\n", unitPath)
					} else if configChanged {
						res := serviceActionFn("restart")
						if res.ExitCode != 0 {
							msg := strings.TrimSpace(res.Stderr)
							if msg == "" {
								msg = "failed to restart background sync service"
							}
							return errors.New(msg)
						}
						fmt.Fprintln(out, "Restarted background sync service to apply updated configuration.")
					} else {
						fmt.Fprintln(out, "Background sync service is already running.")
						if serviceSignalFn() {
							fmt.Fprintln(out, "Triggered an immediate sync.")
						}
					}
				} else {
					enableSvc, err := promptYesNo(reader, out, "Enable and start automatic background syncing now?", true)
					if err != nil {
						return err
					}
					if enableSvc {
						unitPath, err := serviceInstallFn(true, customExecStart)
						if err != nil {
							return fmt.Errorf("failed to enable background sync service: %w", err)
						}
						fmt.Fprintf(out, "Enabled and started background sync service (%s).\n", unitPath)
						svcState = "active"
					} else {
						fmt.Fprintln(out, "You can enable background syncing anytime from the Google Drive icon in your Omarchy bar or by running 'gdrive-sync service install --enable'.")
					}
				}
			}

			if !skipPlugin {
				if _, err := exec.LookPath("omarchy"); err == nil {
					if _, statErr := os.Stat(omarchyplugin.DefaultPluginDir()); errors.Is(statErr, os.ErrNotExist) {
						installWidget, err := promptYesNo(reader, out, "Install and add Google Drive widget to your Omarchy bar?", true)
						if err != nil {
							return err
						}
						if installWidget {
							if dir, err := omarchyplugin.Install("", false); err != nil {
								fmt.Fprintf(out, "Warning: could not install Omarchy plugin: %v\n", err)
							} else {
								omarchyplugin.RescanShellPlugins()
								if err := omarchyplugin.PutOnBar("right"); err != nil {
									fmt.Fprintf(out, "Installed plugin to %s (run 'omarchy bar put %s --section right' to add it to your bar).\n", dir, omarchyplugin.PluginID)
								} else {
									fmt.Fprintf(out, "Installed and added %s to your Omarchy bar.\n", omarchyplugin.PluginID)
								}
							}
						}
					} else {
						fmt.Fprintf(out, "Omarchy bar plugin %s is already installed.\n", omarchyplugin.PluginID)
					}
				}
			}

			refreshBarWidgetQuiet()
			fmt.Fprintln(out)
			fmt.Fprintln(out, "All set!")
			fmt.Fprintf(out, "  Sync folder: %s\n", cfg.LocalDir)
			if svcState == "active" {
				fmt.Fprintln(out, "  Sync daemon: active (starts automatically on login)")
			} else {
				fmt.Fprintf(out, "  Sync daemon: %s\n", svcState)
			}
			fmt.Fprintln(out, "Monitor sync progress and recent files anytime from the Google Drive icon in your Omarchy bar.")
			return nil
		},
	}

	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().StringVar(&downloadsDir, "downloads-dir", "", "Directory to scan for downloaded Google OAuth JSON (default ~/Downloads)")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not open browser automatically; print URLs instead")
	cmd.Flags().BoolVar(&skipLogin, "skip-login", false, "Skip interactive Google OAuth sign-in step")
	cmd.Flags().BoolVar(&skipSync, "skip-sync", false, "Skip preview and initial sync step")
	cmd.Flags().BoolVar(&skipService, "skip-service", false, "Skip systemd user service installation step")
	cmd.Flags().BoolVar(&skipPlugin, "skip-plugin", false, "Skip Omarchy bar plugin installation step")
	return cmd
}

func runSetupSyncPhase(ctx context.Context, reader *bufio.Reader, out io.Writer, cfg config.SyncConfig) error {
	adapter, err := gdrive.Connect(ctx, cfg, "")
	if err != nil {
		return err
	}
	if acct, err := adapter.About(ctx); err == nil {
		limitStr := "Unlimited"
		if acct.Quota.Limit > 0 {
			limitStr = formatSize(acct.Quota.Limit)
		}
		fmt.Fprintf(out, "Connected to Google Drive as %s (%s / %s used).\n",
			sanitizeTerminal(acct.Email), formatSize(acct.Quota.Usage), limitStr)
	}

	wantPreview, err := promptYesNo(reader, out, "Preview what will sync first (dry-run)?", true)
	if err != nil {
		return err
	}

	lock, err := engine.AcquireSyncLock("", false)
	if err != nil {
		return err
	}
	defer lock.Release()

	store, err := state.Open(config.GetStateDBPath())
	if err != nil {
		return err
	}
	defer store.Close()

	eng := engine.New(cfg, store, adapter)
	if wantPreview {
		fmt.Fprintln(out, "Scanning Google Drive...")
		dryRes, err := eng.RunSync(ctx, engine.SyncOptions{DryRun: true})
		if err != nil {
			return err
		}
		printDryRunSummary(out, dryRes)
	}

	wantSync, err := promptYesNo(reader, out, "Run initial sync now?", true)
	if err != nil {
		return err
	}
	if !wantSync {
		fmt.Fprintln(out, "Skipped initial sync (you can run 'gdrive-sync sync' anytime).")
		return nil
	}

	isTTY := term.IsTerminal(int(os.Stdout.Fd()))
	clearLine := func() {
		if isTTY {
			fmt.Fprint(out, "\r\033[K")
		}
	}
	statusLine := func(msg string) {
		if isTTY {
			fmt.Fprintf(out, "\r\033[K%s", msg)
		}
	}

	statusPath := config.GetStatusPath()
	writeLive := func(st, phase, progressText, lastErr string) {
		files, folders, _ := store.CountItems()
		lastRun, _ := store.GetLastRun()
		_ = statusfile.Write(statusPath, statusfile.LiveStatus{
			State:          st,
			Phase:          phase,
			Progress:       progressText,
			AccountEmail:   cfg.AccountEmail,
			LocalDir:       cfg.LocalDir,
			TrackedFiles:   files,
			TrackedFolders: folders,
			LastError:      lastErr,
			LastRun:        lastRun,
		})
	}
	writeLive("syncing", "scan_remote", "Initial sync running…", "")

	prog := &engine.SyncProgress{
		OnActionStart: func(idx, total int, act models.SyncAction) {
			statusLine(fmt.Sprintf("[%d/%d] %s: %s", idx, total, act.Kind, truncatePath(act.RelPath, 46)))
		},
		OnActionDone: func(_, _ int, act models.SyncAction, err error) {
			if err != nil {
				clearLine()
				fmt.Fprintf(out, "Error (%s %s): %s\n", act.Kind, sanitizeTerminal(act.RelPath), sanitizeTerminal(err.Error()))
			}
		},
	}

	res, err := eng.RunSync(ctx, engine.SyncOptions{DryRun: false, Progress: prog})
	clearLine()
	if err != nil {
		writeLive("error", "", "", err.Error())
		return err
	}
	if len(res.Errors) > 0 {
		writeLive("error", "", "", fmt.Sprintf("%d item(s) failed to sync", len(res.Errors)))
	} else {
		writeLive("idle", "", "", "")
	}
	fmt.Fprintf(out,
		"Initial sync complete: uploaded=%d, downloaded=%d, mkdir_local=%d, conflicts=%d, skipped=%d, errors=%d\n",
		len(res.Uploaded), len(res.Downloaded), len(res.MkdirLocal),
		len(res.Conflicts), len(res.Skipped), len(res.Errors),
	)
	return nil
}
