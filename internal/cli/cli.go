package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/daemon"
	"github.com/jpo/omarchy-gdrive-sync/internal/engine"
	"github.com/jpo/omarchy-gdrive-sync/internal/gdrive"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/omarchyplugin"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
	"github.com/jpo/omarchy-gdrive-sync/internal/statusfile"
	"github.com/jpo/omarchy-gdrive-sync/internal/systemd"
)

// Version is set at build time via -ldflags "-X github.com/jpo/omarchy-gdrive-sync/internal/cli.Version=...".
var Version = "0.2.0"

// ExitError carries a specific process exit code.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func configureLogging(verbose bool) {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
}

func formatSize(numBytes int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	val := float64(numBytes)
	for _, u := range units {
		if val < 1024.0 || u == "TiB" {
			if u == "B" {
				return fmt.Sprintf("%d %s", int64(val), u)
			}
			return fmt.Sprintf("%.1f %s", val, u)
		}
		val /= 1024.0
	}
	return fmt.Sprintf("%d B", numBytes)
}

func formatTS(ts float64) string {
	if ts <= 0 {
		return "-"
	}
	sec := int64(ts)
	return time.Unix(sec, 0).Local().Format("2006-01-02 15:04:05")
}

func truncatePath(p string, maxLen int) string {
	p = sanitizeTerminal(p)
	if len(p) <= maxLen {
		return p
	}
	if maxLen <= 3 {
		return p[:maxLen]
	}
	return "..." + p[len(p)-(maxLen-3):]
}

// sanitizeTerminal neutralizes ANSI/control characters in untrusted strings (e.g. remote filenames or API errors).
func sanitizeTerminal(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte('?')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func promptLine(in *bufio.Reader, out io.Writer, label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	line, err := in.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			if line == "" {
				return "", io.EOF
			}
		} else {
			return "", err
		}
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return def, nil
	}
	return val, nil
}

func readSecretPrompt(in *bufio.Reader, rawIn io.Reader, out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	if f, ok := rawIn.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		pw, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		return string(pw), nil
	}
	if in == nil {
		in = bufio.NewReader(rawIn)
	}
	line, err := in.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			if line == "" {
				return "", io.EOF
			}
		} else {
			return "", err
		}
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// ensureLocalDirSafe creates localDir unless state.db already tracks synced items
// (or exists and cannot be read/verified); fails closed to protect the missing-root guard.
func ensureLocalDirSafe(out io.Writer, localDir string) {
	shouldCreateDir := true
	if _, statErr := os.Stat(localDir); errors.Is(statErr, os.ErrNotExist) {
		dbPath := config.GetStateDBPath()
		if _, dbErr := os.Stat(dbPath); dbErr == nil {
			st, openErr := state.Open(dbPath)
			if openErr != nil {
				shouldCreateDir = false
				fmt.Fprintf(out, "Warning: local_dir %s does not exist and existing state.db could not be opened (%v); refusing to recreate an empty directory.\n", localDir, openErr)
			} else {
				files, folders, countErr := st.CountItems()
				_ = st.Close()
				if countErr != nil {
					shouldCreateDir = false
					fmt.Fprintf(out, "Warning: local_dir %s does not exist and existing state.db could not be read (%v); refusing to recreate an empty directory.\n", localDir, countErr)
				} else if (files + folders) > 0 {
					shouldCreateDir = false
					fmt.Fprintf(out, "Warning: local_dir %s does not exist while state.db tracks %d item(s); refusing to recreate an empty directory.\n", localDir, files+folders)
				}
			}
		} else if !errors.Is(dbErr, os.ErrNotExist) {
			shouldCreateDir = false
			fmt.Fprintf(out, "Warning: local_dir %s does not exist and state.db could not be checked (%v); refusing to recreate an empty directory.\n", localDir, dbErr)
		}
	}
	if shouldCreateDir {
		_ = os.MkdirAll(localDir, 0o755)
	}
}

// NewRootCmd builds the gdrive-sync Cobra command tree.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "gdrive-sync",
		Short:         "Two-way Google Drive sync CLI and systemd daemon for Linux.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddCommand(
		newVersionCmd(),
		newSetupCmd(),
		newInitCmd(),
		newLoginCmd(),
		newReauthCmd(),
		newLogoutCmd(),
		newLsCmd(),
		newDuCmd(),
		newSyncCmd(),
		newDaemonCmd(),
		newStatusCmd(),
		newActivityCmd(),
		newServiceCmd(),
		newPluginCmd(),
	)

	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print gdrive-sync version.",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "gdrive-sync %s\n", Version)
		},
	}
}

func newInitCmd() *cobra.Command {
	var (
		accountEmail    string
		credentialsFile string
		clientID        string
		clientSecretRef string
		localDir        string
		conflictPolicy  string
		deletePolicy    string
		workspaceFiles  string
		pollInterval    int
		includeFolders  []string
		configPath      string
	)
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create or update the gdrive-sync configuration file.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath := configPath
			if cfgPath == "" {
				cfgPath = config.GetConfigPath()
			}
			existing := config.DefaultConfig()
			if loaded, err := config.Load(cfgPath); err == nil {
				existing = loaded
			}

			reader := bufio.NewReader(cmd.InOrStdin())
			out := cmd.OutOrStdout()

			finalEmail := accountEmail
			if !cmd.Flags().Changed("account-email") {
				v, err := promptLine(reader, out, "Google account email (optional, verified on login)", existing.AccountEmail)
				if err != nil {
					return err
				}
				finalEmail = v
			}

			finalCredsFile := credentialsFile
			if !cmd.Flags().Changed("credentials-file") && !cmd.Flags().Changed("client-id") {
				v, err := promptLine(reader, out, "Google Cloud Desktop OAuth credentials.json path (blank to use client_id + 1Password/prompt)", existing.CredentialsFile)
				if err != nil {
					return err
				}
				finalCredsFile = v
			}

			finalClientID := clientID
			finalSecretRef := clientSecretRef
			if strings.TrimSpace(finalCredsFile) == "" {
				if !cmd.Flags().Changed("client-id") {
					v, err := promptLine(reader, out, "Google OAuth Client ID", existing.ClientID)
					if err != nil {
						return err
					}
					finalClientID = v
				}
				if !cmd.Flags().Changed("client-secret-ref") {
					v, err := promptLine(reader, out, "1Password client_secret reference (e.g. op://Personal/Google Drive/client_secret, blank to prompt)", existing.ClientSecretRef)
					if err != nil {
						return err
					}
					finalSecretRef = v
				}
			}

			finalLocalDir := localDir
			if !cmd.Flags().Changed("local-dir") {
				v, err := promptLine(reader, out, "Local sync directory", existing.LocalDir)
				if err != nil {
					return err
				}
				finalLocalDir = v
			}

			finalConflict := config.ConflictPolicy(conflictPolicy)
			if !cmd.Flags().Changed("conflict-policy") {
				v, err := promptLine(reader, out, "Conflict policy (keep-both/prefer-local/prefer-remote)", string(existing.ConflictPolicy))
				if err != nil {
					return err
				}
				finalConflict = config.ConflictPolicy(v)
			}

			finalDelete := config.DeletePolicy(deletePolicy)
			if !cmd.Flags().Changed("delete-policy") {
				v, err := promptLine(reader, out, "Delete policy (trash/delete/ignore)", string(existing.DeletePolicy))
				if err != nil {
					return err
				}
				finalDelete = config.DeletePolicy(v)
			}

			finalWorkspace := config.WorkspacePolicy(workspaceFiles)
			if !cmd.Flags().Changed("workspace-files") {
				v, err := promptLine(reader, out, "Google Workspace files policy (skip/link/export)", string(existing.WorkspaceFiles))
				if err != nil {
					return err
				}
				finalWorkspace = config.WorkspacePolicy(v)
			}

			finalPoll := pollInterval
			if !cmd.Flags().Changed("poll-interval") {
				v, err := promptLine(reader, out, "Remote poll interval (seconds)", strconv.Itoa(existing.PollIntervalSeconds))
				if err != nil {
					return err
				}
				n, err := strconv.Atoi(v)
				if err != nil {
					return fmt.Errorf("invalid poll interval %q: %w", v, err)
				}
				finalPoll = n
			}

			var finalInclude []string
			if cmd.Flags().Changed("include-folder") {
				for _, f := range includeFolders {
					f = strings.Trim(strings.TrimSpace(f), "/")
					if f != "" {
						finalInclude = append(finalInclude, f)
					}
				}
			} else {
				v, err := promptLine(reader, out, "Include only specific folders (comma-separated, blank for all)", strings.Join(existing.IncludeFolders, ","))
				if err != nil {
					return err
				}
				for _, part := range strings.Split(v, ",") {
					part = strings.Trim(strings.TrimSpace(part), "/")
					if part != "" {
						finalInclude = append(finalInclude, part)
					}
				}
			}

			cfg := existing
			cfg.AccountEmail = strings.TrimSpace(finalEmail)
			cfg.CredentialsFile = config.ExpandPath(strings.TrimSpace(finalCredsFile))
			cfg.ClientID = strings.TrimSpace(finalClientID)
			cfg.ClientSecretRef = strings.TrimSpace(finalSecretRef)
			cfg.LocalDir = config.ExpandPath(finalLocalDir)
			cfg.ConflictPolicy = finalConflict
			cfg.DeletePolicy = finalDelete
			cfg.WorkspaceFiles = finalWorkspace
			cfg.PollIntervalSeconds = finalPoll
			cfg.IncludeFolders = finalInclude

			saved, err := config.Save(cfg, cfgPath)
			if err != nil {
				return fmt.Errorf("invalid configuration: %w", err)
			}

			ensureLocalDirSafe(out, cfg.LocalDir)

			fmt.Fprintf(out, "Saved configuration to %s\n", saved)
			fmt.Fprintln(out, "Next step: run 'gdrive-sync login' to authenticate with Google Drive via OAuth 2.0 (or run 'gdrive-sync setup' for the full guided wizard).")
			return nil
		},
	}

	cmd.Flags().StringVar(&accountEmail, "account-email", "", "Google account email address (optional)")
	cmd.Flags().StringVar(&credentialsFile, "credentials-file", "", "Path to Google Cloud Desktop OAuth credentials.json")
	cmd.Flags().StringVar(&clientID, "client-id", "", "Google Cloud Desktop OAuth Client ID")
	cmd.Flags().StringVar(&clientSecretRef, "client-secret-ref", "", "1Password secret reference for client_secret (op://...)")
	cmd.Flags().StringVar(&localDir, "local-dir", "", "Local sync folder")
	cmd.Flags().StringVar(&conflictPolicy, "conflict-policy", "", "Conflict policy (keep-both, prefer-local, prefer-remote)")
	cmd.Flags().StringVar(&deletePolicy, "delete-policy", "", "Delete policy (trash, delete, ignore)")
	cmd.Flags().StringVar(&workspaceFiles, "workspace-files", "", "Google Workspace files policy (skip, link, export)")
	cmd.Flags().IntVar(&pollInterval, "poll-interval", 120, "Remote poll interval in seconds")
	cmd.Flags().StringArrayVar(&includeFolders, "include-folder", nil, "Restrict sync to specific top-level folder(s); repeatable")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func resolveOAuthCredentials(cmd *cobra.Command, cfg config.SyncConfig, reader *bufio.Reader, promptSecret bool) (gdrive.OAuthCredentials, error) {
	out := cmd.OutOrStdout()
	if cfg.CredentialsFile != "" {
		return gdrive.LoadOAuthCredentialsFromFile(cfg.CredentialsFile)
	}
	if cfg.ClientID == "" {
		return gdrive.OAuthCredentials{}, errors.New("neither credentials_file nor client_id is configured; run 'gdrive-sync setup' first")
	}
	if reader == nil {
		reader = bufio.NewReader(cmd.InOrStdin())
	}
	var secret string
	needManual := true
	if !promptSecret && cfg.ClientSecretRef != "" {
		fmt.Fprintf(out, "Fetching OAuth client secret from 1Password (%s)...\n", sanitizeTerminal(cfg.ClientSecretRef))
		s, err := opReadSecretFn(cmd.Context(), cfg.ClientSecretRef)
		if err != nil {
			fmt.Fprintf(out, "\n1Password lookup failed:\n  %s\n\n", sanitizeTerminal(gdrive.Diagnose1PasswordError(err)))
			fallback, pErr := promptYesNo(reader, out, "Enter your Google OAuth client secret manually instead?", true)
			if pErr != nil || !fallback {
				return gdrive.OAuthCredentials{}, err
			}
			fmt.Fprintln(out, "Tip: Run 'gdrive-sync setup' anytime to update or clear your 1Password reference.")
		} else {
			secret = s
			needManual = false
		}
	}
	if needManual {
		s, err := readSecretPrompt(reader, cmd.InOrStdin(), out, "Google OAuth client secret (leave blank if public client): ")
		if err != nil {
			return gdrive.OAuthCredentials{}, err
		}
		secret = strings.TrimSpace(s)
	}
	return gdrive.OAuthCredentials{
		ClientID:     cfg.ClientID,
		ClientSecret: secret,
	}, nil
}

func performLogin(cmd *cobra.Command, cfg config.SyncConfig, noBrowser, promptSecret bool) error {
	reader := bufio.NewReader(cmd.InOrStdin())
	return performLoginWithReader(cmd, cfg, reader, noBrowser, promptSecret)
}

func performLoginWithReader(cmd *cobra.Command, cfg config.SyncConfig, reader *bufio.Reader, noBrowser, promptSecret bool) error {
	out := cmd.OutOrStdout()
	creds, err := resolveOAuthCredentials(cmd, cfg, reader, promptSecret)
	if err != nil {
		return err
	}

	sess, err := gdrive.PerformInteractiveLogin(cmd.Context(), gdrive.LoginOptions{
		Credentials: creds,
		LoginHint:   cfg.AccountEmail,
		NoBrowser:   noBrowser,
		Out:         out,
	})
	if err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}

	if cfg.AccountEmail != "" && sess.AccountEmail != "" && !strings.EqualFold(cfg.AccountEmail, sess.AccountEmail) {
		fmt.Fprintf(out, "Warning: authenticated as %s, which differs from configured account_email %s.\n",
			sanitizeTerminal(sess.AccountEmail), sanitizeTerminal(cfg.AccountEmail))
	}

	if store, err := state.Open(config.GetStateDBPath()); err == nil {
		_, _ = store.RecordAuthTime()
		_ = store.Close()
	}
	fmt.Fprintf(out, "Login successful! Connected to Google Drive as %s.\n", sanitizeTerminal(sess.AccountEmail))

	if serviceSignalFn() {
		fmt.Fprintln(out, "Signaled running gdrive-sync daemon to resume syncing.")
	}
	return nil
}

func newLoginCmd() *cobra.Command {
	var (
		refresh      bool
		noBrowser    bool
		promptSecret bool
		configPath   string
	)
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Authenticate with Google Drive via OAuth 2.0 PKCE and cache the session.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			_ = refresh // PerformInteractiveLogin always requests prompt=consent for a fresh session.
			return performLogin(cmd, cfg, noBrowser, promptSecret)
		},
	}
	cmd.Flags().BoolVarP(&refresh, "refresh", "r", false, "Force a fresh OAuth consent and replace the cached session")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not attempt to open the browser automatically; print the OAuth URL only")
	cmd.Flags().BoolVar(&promptSecret, "prompt-secret", false, "Prompt for client_secret instead of using 1Password")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newReauthCmd() *cobra.Command {
	var (
		noBrowser    bool
		promptSecret bool
		configPath   string
	)
	cmd := &cobra.Command{
		Use:   "reauth",
		Short: "Refresh Google Drive OAuth authentication and nudge the background daemon.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			return performLogin(cmd, cfg, noBrowser, promptSecret)
		},
	}
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Do not attempt to open the browser automatically")
	cmd.Flags().BoolVar(&promptSecret, "prompt-secret", false, "Prompt for client_secret instead of using 1Password")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newLogoutCmd() *cobra.Command {
	var localOnly bool
	cmd := &cobra.Command{
		Use:   "logout",
		Short: "Revoke Google OAuth token (unless --local-only) and clear the cached session.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			if !localOnly {
				if sess, err := gdrive.LoadSession(""); err == nil {
					tok := sess.RefreshToken
					if tok == "" {
						tok = sess.AccessToken
					}
					if revErr := gdrive.RevokeToken(cmd.Context(), nil, sess.RevokeURI, tok, false); revErr != nil {
						fmt.Fprintf(out, "Warning: remote token revocation failed (%v); clearing local session cache anyway.\n", revErr)
					} else {
						fmt.Fprintln(out, "Revoked OAuth token with Google.")
					}
				}
			}
			if err := gdrive.ClearSessionCache(""); err != nil {
				return err
			}
			dbPath := config.GetStateDBPath()
			if _, err := os.Stat(dbPath); err == nil {
				if store, err := state.Open(dbPath); err == nil {
					_ = store.DeleteMeta("last_auth_at")
					_ = store.Close()
				}
			}
			fmt.Fprintf(out, "Cleared session cache at %s\n", config.GetSessionDir())
			return nil
		},
	}
	cmd.Flags().BoolVar(&localOnly, "local-only", false, "Clear local session cache without calling Google's revocation endpoint")
	return cmd
}

func newLsCmd() *cobra.Command {
	var (
		configPath string
		verbose    bool
	)
	cmd := &cobra.Command{
		Use:   "ls [PATH]",
		Short: "List files and folders in remote Google Drive (My Drive).",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			configureLogging(verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			adapter, err := gdrive.Connect(cmd.Context(), cfg, "")
			if err != nil {
				return err
			}
			items, err := adapter.ListDir(cmd.Context(), target)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Google Drive: /%s\n", strings.Trim(target, "/"))
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TYPE\tSIZE\tMODIFIED\tNAME")
			for _, item := range items {
				kind := gdrive.ShortTypeLabel(item.MimeType)
				sizeStr := "-"
				if item.ItemType != models.ItemTypeFolder && !gdrive.IsWorkspaceMime(item.MimeType) && !gdrive.IsShortcutMime(item.MimeType) {
					sizeStr = formatSize(item.Size)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", kind, sizeStr, formatTS(item.Mtime), sanitizeTerminal(path.Base(item.RelPath)))
			}
			_ = tw.Flush()
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	return cmd
}

func newDuCmd() *cobra.Command {
	var (
		sortBy     string
		limit      int
		configPath string
		verbose    bool
	)
	cmd := &cobra.Command{
		Use:   "du [PATH]",
		Short: "Show Google Drive storage quota and direct item sizes for a folder.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			configureLogging(verbose)
			if sortBy != "size" && sortBy != "name" {
				return errors.New("--sort must be 'size' or 'name'")
			}
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			adapter, err := gdrive.Connect(cmd.Context(), cfg, "")
			if err != nil {
				return err
			}
			acct, err := adapter.About(cmd.Context())
			if err != nil {
				return err
			}
			items, err := adapter.ListDir(cmd.Context(), target)
			if err != nil {
				return err
			}

			sort.Slice(items, func(i, j int) bool {
				if sortBy == "size" && items[i].Size != items[j].Size {
					return items[i].Size > items[j].Size
				}
				return strings.ToLower(items[i].RelPath) < strings.ToLower(items[j].RelPath)
			})

			var listedBytes int64
			for _, it := range items {
				listedBytes += it.Size
			}
			shown := items
			if limit > 0 && len(shown) > limit {
				shown = items[:limit]
			}

			out := cmd.OutOrStdout()
			limitStr := "Unlimited"
			if acct.Quota.Limit > 0 {
				limitStr = formatSize(acct.Quota.Limit)
			}
			fmt.Fprintf(out, "Google Drive Account: %s\n", sanitizeTerminal(acct.Email))
			fmt.Fprintf(out, "Storage Quota: %s / %s (Drive: %s, Trash: %s)\n\n",
				formatSize(acct.Quota.Usage), limitStr,
				formatSize(acct.Quota.UsageInDrive), formatSize(acct.Quota.UsageInDriveTrash))

			fmt.Fprintf(out, "Directory: /%s\n", strings.Trim(target, "/"))
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TYPE\tSIZE\tNAME")
			for _, it := range shown {
				kind := gdrive.ShortTypeLabel(it.MimeType)
				sizeStr := "-"
				if it.ItemType != models.ItemTypeFolder && !gdrive.IsWorkspaceMime(it.MimeType) {
					sizeStr = formatSize(it.Size)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", kind, sizeStr, sanitizeTerminal(path.Base(it.RelPath)))
			}
			_ = tw.Flush()
			fmt.Fprintf(out, "Listed direct files total: %s across %d entries\n", formatSize(listedBytes), len(items))
			return nil
		},
	}
	cmd.Flags().StringVarP(&sortBy, "sort", "s", "size", "Sort by 'size' or 'name'")
	cmd.Flags().IntVarP(&limit, "limit", "n", 30, "Maximum rows to display (0 = all)")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	return cmd
}

func newSyncCmd() *cobra.Command {
	var (
		dryRun     bool
		fullScan   bool
		rebindRoot bool
		quiet      bool
		verbose    bool
		configPath string
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Run a single two-way sync pass between local_dir and Google Drive.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			configureLogging(verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			isTTY := term.IsTerminal(int(os.Stdout.Fd()))
			showProgress := !quiet && !verbose

			lock, err := engine.AcquireSyncLock("", false)
			if err != nil {
				if errors.Is(err, models.ErrSyncLocked) {
					return &ExitError{Code: 2, Err: err}
				}
				return err
			}
			defer lock.Release()

			store, err := state.Open(config.GetStateDBPath())
			if err != nil {
				return err
			}
			defer store.Close()

			clearLine := func() {
				if isTTY && showProgress {
					fmt.Fprint(out, "\r\033[K")
				}
			}
			statusLine := func(msg string) {
				if !showProgress {
					return
				}
				if isTTY {
					fmt.Fprintf(out, "\r\033[K%s", msg)
				}
			}

			statusLine("Connecting to Google Drive...")
			adapter, err := gdrive.Connect(cmd.Context(), cfg, "")
			if err != nil {
				clearLine()
				return err
			}

			var prog *engine.SyncProgress
			if showProgress {
				prog = &engine.SyncProgress{
					OnPhase: func(phase string) {
						switch phase {
						case "scan_local":
							statusLine("Scanning local directory...")
						case "scan_remote":
							if fullScan {
								statusLine("Scanning Google Drive (full)...")
							} else {
								statusLine("Checking Google Drive changes...")
							}
						case "plan":
							statusLine("Computing 3-way sync plan...")
						}
					},
					OnStatus: func(msg string) {
						clearLine()
						fmt.Fprintln(out, msg)
					},
					OnScanRemote: func(folders, items int, currentPath string) {
						statusLine(fmt.Sprintf("Scanning Drive: %d items (%s)", items, truncatePath(currentPath, 42)))
					},
					OnActionStart: func(idx, total int, act models.SyncAction) {
						sizeHint := ""
						if act.RemoteItem != nil && act.RemoteItem.Size > 0 {
							sizeHint = fmt.Sprintf(" (%s)", formatSize(act.RemoteItem.Size))
						} else if act.LocalItem != nil && act.LocalItem.Size > 0 {
							sizeHint = fmt.Sprintf(" (%s)", formatSize(act.LocalItem.Size))
						}
						statusLine(fmt.Sprintf("[%d/%d] %s: %s%s", idx, total, act.Kind, truncatePath(act.RelPath, 46), sizeHint))
					},
					OnActionDone: func(_, _ int, act models.SyncAction, err error) {
						if err != nil {
							clearLine()
							fmt.Fprintf(out, "Error (%s %s): %s\n", act.Kind, sanitizeTerminal(act.RelPath), sanitizeTerminal(err.Error()))
						}
					},
				}
			}

			eng := engine.New(cfg, store, adapter)
			statusPath := config.GetStatusPath()
			writeManualStatus := func(st, phase, progressText, lastErr string) {
				if dryRun {
					return
				}
				files, folders, _ := store.CountItems()
				lastRun, _ := store.GetLastRun()
				acctEmail := cfg.AccountEmail
				if acctEmail == "" {
					if email, ok, err := store.GetMeta("sync_account_email"); err == nil && ok {
						acctEmail = email
					}
				}
				_ = statusfile.Write(statusPath, statusfile.LiveStatus{
					State:          st,
					Phase:          phase,
					Progress:       progressText,
					AccountEmail:   acctEmail,
					LocalDir:       cfg.LocalDir,
					TrackedFiles:   files,
					TrackedFolders: folders,
					LastError:      lastErr,
					LastRun:        lastRun,
				})
			}
			writeManualStatus("syncing", "scan_local", "Manual sync running…", "")
			result, err := eng.RunSync(cmd.Context(), engine.SyncOptions{
				DryRun:     dryRun,
				FullScan:   fullScan,
				RebindRoot: rebindRoot,
				Progress:   prog,
			})
			clearLine()
			if err != nil {
				if errors.Is(err, models.ErrAuthRequired) {
					writeManualStatus("auth_required", "", "", err.Error())
				} else {
					writeManualStatus("error", "", "", err.Error())
				}
				return err
			}
			if !dryRun {
				if len(result.Errors) > 0 {
					writeManualStatus("error", "", "", fmt.Sprintf("%d item(s) failed to sync", len(result.Errors)))
				} else {
					writeManualStatus("idle", "", "", "")
				}
			}

			if dryRun {
				if len(result.ActionsPlanned) == 0 {
					fmt.Fprintln(out, "Already in sync (no actions needed).")
					return nil
				}
				fmt.Fprintln(out, "Planned Sync Actions (dry-run)")
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "ACTION\tTYPE\tPATH\tREASON")
				for _, a := range result.ActionsPlanned {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.Kind, a.ItemType, sanitizeTerminal(a.RelPath), sanitizeTerminal(a.Reason))
				}
				_ = tw.Flush()
				return nil
			}

			fmt.Fprintf(out,
				"Sync complete: uploaded=%d, downloaded=%d, mkdir_local=%d, mkdir_remote=%d, deleted_local=%d, deleted_remote=%d, conflicts=%d, skipped=%d, errors=%d\n",
				len(result.Uploaded), len(result.Downloaded),
				len(result.MkdirLocal), len(result.MkdirRemote),
				len(result.DeletedLocal), len(result.DeletedRemote),
				len(result.Conflicts), len(result.Skipped), len(result.Errors),
			)
			if len(result.Conflicts) > 0 {
				fmt.Fprintln(out, "Conflicts preserved (keep-both):")
				for _, c := range result.Conflicts {
					fmt.Fprintf(out, "  %s  ->  local copy kept at %s\n", sanitizeTerminal(c.OriginalPath), sanitizeTerminal(c.ConflictCopy))
				}
			}
			if len(result.Skipped) > 0 {
				fmt.Fprintln(out, "Skipped items:")
				for _, s := range result.Skipped {
					fmt.Fprintf(out, "  %s: %s\n", sanitizeTerminal(s.RelPath), sanitizeTerminal(s.Message))
				}
			}
			if len(result.Errors) > 0 {
				fmt.Fprintln(out, "Errors:")
				for _, e := range result.Errors {
					fmt.Fprintf(out, "  %s: %s\n", sanitizeTerminal(e.RelPath), sanitizeTerminal(e.Message))
				}
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "Preview changes without applying")
	cmd.Flags().BoolVar(&fullScan, "full", false, "Perform a full Google Drive scan and verify tracked local file checksums")
	cmd.Flags().BoolVar(&rebindRoot, "rebind-root", false, "Explicitly bind the existing local_dir identity to state.db while preserving baseline")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Suppress live progress display")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newDaemonCmd() *cobra.Command {
	var (
		verbose    bool
		configPath string
	)
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the continuous local watcher + periodic Google Drive Changes API poller daemon.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			configureLogging(verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			d := daemon.New(cfg, daemon.Options{})
			return d.RunForever(cmd.Context(), true)
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

// SyncedFileSummary describes a recently synced tracked file for CLI/UI consumers.
type SyncedFileSummary struct {
	RelPath      string  `json:"rel_path"`
	Name         string  `json:"name"`
	Folder       string  `json:"folder,omitempty"`
	LocalPath    string  `json:"local_path,omitempty"`
	Size         int64   `json:"size"`
	ModifiedAt   float64 `json:"modified_at"`
	LastSyncedAt float64 `json:"last_synced_at"`
}

// StatusReport is the structured payload emitted by `gdrive-sync status --json`.
type StatusReport struct {
	Version             string                 `json:"version,omitempty"`
	Configured          bool                   `json:"configured"`
	ConfigPath          string                 `json:"config_path"`
	ConfigError         string                 `json:"config_error,omitempty"`
	AccountEmail        string                 `json:"account_email,omitempty"`
	LocalDir            string                 `json:"local_dir,omitempty"`
	IncludeFolders      []string               `json:"include_folders,omitempty"`
	ConflictPolicy      string                 `json:"conflict_policy,omitempty"`
	DeletePolicy        string                 `json:"delete_policy,omitempty"`
	WorkspaceFiles      string                 `json:"workspace_files,omitempty"`
	PollIntervalSec     int                    `json:"poll_interval_seconds,omitempty"`
	DebounceSec         int                    `json:"debounce_seconds,omitempty"`
	CredentialsFile     string                 `json:"credentials_file,omitempty"`
	ClientID            string                 `json:"client_id,omitempty"`
	ClientSecretRef     string                 `json:"client_secret_ref,omitempty"`
	OnePasswordReady    bool                   `json:"onepassword_ready"`
	SessionPresent      bool                   `json:"session_present"`
	SessionEmail        string                 `json:"session_email,omitempty"`
	ServiceState        string                 `json:"service_state"`
	ChangesCursorActive bool                   `json:"changes_cursor_active"`
	AuthLastLoginAt     *float64               `json:"auth_last_login_at,omitempty"`
	AuthAgeDays         *int                   `json:"auth_age_days,omitempty"`
	TrackedFiles        int                    `json:"tracked_files"`
	TrackedFolders      int                    `json:"tracked_folders"`
	StatusFilePath      string                 `json:"status_file_path"`
	Live                *statusfile.LiveStatus `json:"live,omitempty"`
	LastRun             *state.SyncRunInfo     `json:"last_run,omitempty"`
	RecentRuns          []state.SyncRunInfo    `json:"recent_runs"`
	RecentEvents        []state.SyncEvent      `json:"recent_events"`
	RecentFiles         []SyncedFileSummary    `json:"recent_files"`
}

// ActivityReport is the structured payload emitted by `gdrive-sync activity --json`.
type ActivityReport struct {
	LocalDir     string              `json:"local_dir,omitempty"`
	RecentEvents []state.SyncEvent   `json:"recent_events"`
	RecentFiles  []SyncedFileSummary `json:"recent_files"`
	RecentRuns   []state.SyncRunInfo `json:"recent_runs"`
}

func summarizeSyncedFiles(records []state.SyncRecord, localDir string) []SyncedFileSummary {
	out := make([]SyncedFileSummary, 0, len(records))
	for _, rec := range records {
		rel := strings.TrimPrefix(rec.RelPath, "/")
		dir := path.Dir(rel)
		if dir == "." {
			dir = ""
		}
		var size int64
		if rec.LocalSize != nil {
			size = *rec.LocalSize
		} else if rec.RemoteSize != nil {
			size = *rec.RemoteSize
		}
		modified := rec.LastSyncedAt
		if rec.LocalMtime != nil && *rec.LocalMtime > 0 {
			modified = *rec.LocalMtime
		} else if rec.RemoteMtime != nil && *rec.RemoteMtime > 0 {
			modified = *rec.RemoteMtime
		}
		localPath := ""
		if localDir != "" && rel != "" {
			localPath = filepath.Join(localDir, filepath.FromSlash(rel))
		}
		out = append(out, SyncedFileSummary{
			RelPath:      rel,
			Name:         path.Base(rel),
			Folder:       dir,
			LocalPath:    localPath,
			Size:         size,
			ModifiedAt:   modified,
			LastSyncedAt: rec.LastSyncedAt,
		})
	}
	return out
}

func buildStatusReport(configPath string, limit int) StatusReport {
	cfgPath := configPath
	if cfgPath == "" {
		cfgPath = config.GetConfigPath()
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	report := StatusReport{
		Version:        Version,
		ConfigPath:     cfgPath,
		ServiceState:   serviceStateFn(),
		StatusFilePath: config.GetStatusPath(),
		RecentRuns:     []state.SyncRunInfo{},
		RecentEvents:   []state.SyncEvent{},
		RecentFiles:    []SyncedFileSummary{},
	}

	if _, err := os.Stat(cfgPath); err == nil {
		if cfg, err := config.Load(cfgPath); err == nil {
			report.Configured = true
			report.AccountEmail = cfg.AccountEmail
			report.LocalDir = cfg.LocalDir
			report.IncludeFolders = cfg.IncludeFolders
			report.ConflictPolicy = string(cfg.ConflictPolicy)
			report.DeletePolicy = string(cfg.DeletePolicy)
			report.WorkspaceFiles = string(cfg.WorkspaceFiles)
			report.PollIntervalSec = cfg.PollIntervalSeconds
			report.DebounceSec = cfg.DebounceSeconds
			report.CredentialsFile = cfg.CredentialsFile
			report.ClientID = cfg.ClientID
			report.ClientSecretRef = cfg.ClientSecretRef
			if cfg.ClientSecretRef != "" {
				report.OnePasswordReady = gdrive.Is1PasswordAvailable()
			}
		} else {
			report.ConfigError = err.Error()
		}
	}

	if sess, err := gdrive.LoadSession(""); err == nil {
		report.SessionPresent = true
		report.SessionEmail = sess.AccountEmail
		if report.AccountEmail == "" && sess.AccountEmail != "" {
			report.AccountEmail = sess.AccountEmail
		}
	}

	if live, err := statusfile.Read(report.StatusFilePath); err == nil && live != nil {
		report.Live = statusfile.Normalize(live)
	}

	dbPath := config.GetStateDBPath()
	if _, err := os.Stat(dbPath); err == nil {
		if store, err := state.Open(dbPath); err == nil {
			files, folders, _ := store.CountItems()
			lastRun, _ := store.GetLastRun()
			lastAuth, _ := store.GetLastAuthTime()
			changeTok, hasTok, _ := store.GetMeta("change_page_token")
			if report.AccountEmail == "" {
				if email, ok, _ := store.GetMeta("sync_account_email"); ok && email != "" {
					report.AccountEmail = email
				}
			}
			runs, _ := store.ListRecentRuns(10)
			events, _ := store.ListRecentEvents(limit)
			recentFiles, _ := store.ListRecentFiles(limit)
			_ = store.Close()

			report.ChangesCursorActive = hasTok && changeTok != ""
			report.TrackedFiles = files
			report.TrackedFolders = folders
			report.LastRun = lastRun
			if runs != nil {
				report.RecentRuns = runs
			}
			if events != nil {
				report.RecentEvents = events
			}
			report.RecentFiles = summarizeSyncedFiles(recentFiles, report.LocalDir)

			if lastAuth != nil {
				report.AuthLastLoginAt = lastAuth
				ageDays := int((float64(time.Now().Unix()) - *lastAuth) / 86400)
				if ageDays < 0 {
					ageDays = 0
				}
				report.AuthAgeDays = &ageDays
			}
		}
	}

	return report
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newStatusCmd() *cobra.Command {
	var (
		configPath string
		asJSON     bool
		limit      int
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show configuration, OAuth session state, baseline stats, last sync, and service state.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			report := buildStatusReport(configPath, limit)
			if asJSON {
				return writeJSON(out, report)
			}

			fmt.Fprintln(out, "gdrive-sync Status")
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintf(tw, "Config path\t%s\n", report.ConfigPath)

			if report.Configured {
				acct := report.AccountEmail
				if acct == "" {
					acct = "(auto from OAuth)"
				}
				fmt.Fprintf(tw, "Account email\t%s\n", sanitizeTerminal(acct))
				fmt.Fprintf(tw, "Local directory\t%s\n", report.LocalDir)
				inc := "(all My Drive)"
				if len(report.IncludeFolders) > 0 {
					inc = strings.Join(report.IncludeFolders, ", ")
				}
				fmt.Fprintf(tw, "Include folders\t%s\n", inc)
				fmt.Fprintf(tw, "Policies\tconflict=%s, delete=%s, workspace=%s\n", report.ConflictPolicy, report.DeletePolicy, report.WorkspaceFiles)
				fmt.Fprintf(tw, "Intervals\tpoll=%ds, debounce=%ds\n", report.PollIntervalSec, report.DebounceSec)
				if report.CredentialsFile != "" {
					fmt.Fprintf(tw, "OAuth credentials\t%s\n", report.CredentialsFile)
				} else if report.ClientSecretRef != "" {
					opState := "op CLI not found"
					if report.OnePasswordReady {
						opState = "op CLI installed"
					}
					fmt.Fprintf(tw, "1Password secret\t%s (%s)\n", report.ClientSecretRef, opState)
				} else if report.ClientID != "" {
					fmt.Fprintf(tw, "OAuth credentials\tclient_id set (prompt secret on login)\n")
				} else {
					fmt.Fprintf(tw, "OAuth credentials\tnot configured\n")
				}
			} else if report.ConfigError != "" {
				fmt.Fprintf(tw, "Config status\tinvalid (%s)\n", sanitizeTerminal(report.ConfigError))
			} else {
				fmt.Fprintf(tw, "Config status\tnot initialized (run 'gdrive-sync setup')\n")
			}

			sessState := "none"
			if report.SessionPresent {
				if report.SessionEmail != "" {
					sessState = fmt.Sprintf("present (%s)", sanitizeTerminal(report.SessionEmail))
				} else {
					sessState = "present"
				}
			}
			fmt.Fprintf(tw, "Cached OAuth session\t%s\n", sessState)
			fmt.Fprintf(tw, "systemd user service\t%s\n", report.ServiceState)
			if report.Live != nil && report.Live.State == "syncing" {
				liveText := "syncing"
				if report.Live.Progress != "" {
					liveText += " — " + sanitizeTerminal(report.Live.Progress)
				}
				fmt.Fprintf(tw, "Live state\t%s\n", liveText)
			}

			if report.AuthLastLoginAt != nil {
				fmt.Fprintf(tw, "Last auth login\t%s\n", formatTS(*report.AuthLastLoginAt))
			}
			if report.ChangesCursorActive {
				fmt.Fprintf(tw, "Changes API cursor\tactive\n")
			}
			if report.TrackedFiles > 0 || report.TrackedFolders > 0 || report.LastRun != nil {
				fmt.Fprintf(tw, "Tracked items\t%d files, %d folders\n", report.TrackedFiles, report.TrackedFolders)
			} else {
				fmt.Fprintf(tw, "Tracked items\t0 (never synced)\n")
			}
			if report.LastRun != nil {
				fmt.Fprintf(tw, "Last sync\t%s at %s (up=%d, down=%d, conflicts=%d, errors=%d)\n",
					report.LastRun.Status, formatTS(report.LastRun.FinishedAt),
					report.LastRun.Uploaded, report.LastRun.Downloaded, report.LastRun.Conflicts, report.LastRun.Errors)
				if report.LastRun.Message != "" {
					fmt.Fprintf(tw, "Last message\t%s\n", sanitizeTerminal(report.LastRun.Message))
				}
			}
			_ = tw.Flush()
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum recent files/events included in JSON output")
	return cmd
}

func newActivityCmd() *cobra.Command {
	var (
		configPath string
		asJSON     bool
		limit      int
	)
	cmd := &cobra.Command{
		Use:   "activity",
		Short: "Show recent sync activity events and recently synced files.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			report := buildStatusReport(configPath, limit)
			act := ActivityReport{
				LocalDir:     report.LocalDir,
				RecentEvents: report.RecentEvents,
				RecentFiles:  report.RecentFiles,
				RecentRuns:   report.RecentRuns,
			}
			if asJSON {
				return writeJSON(out, act)
			}

			if len(act.RecentEvents) > 0 {
				fmt.Fprintln(out, "Recent Sync Activity")
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "TIME\tACTION\tPATH\tDETAIL")
				for _, ev := range act.RecentEvents {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
						formatTS(ev.OccurredAt), ev.Action, sanitizeTerminal(ev.RelPath), sanitizeTerminal(ev.Detail))
				}
				_ = tw.Flush()
				return nil
			}

			if len(act.RecentFiles) > 0 {
				fmt.Fprintln(out, "Recently Synced Files")
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "SYNCED\tSIZE\tPATH")
				for _, f := range act.RecentFiles {
					fmt.Fprintf(tw, "%s\t%s\t%s\n",
						formatTS(f.LastSyncedAt), formatSize(f.Size), sanitizeTerminal(f.RelPath))
				}
				_ = tw.Flush()
				return nil
			}

			fmt.Fprintln(out, "No sync activity recorded yet.")
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit machine-readable JSON output")
	cmd.Flags().IntVarP(&limit, "limit", "n", 25, "Maximum items to return")
	return cmd
}

func newServiceCmd() *cobra.Command {
	svc := &cobra.Command{
		Use:   "service",
		Short: "Manage the systemd --user background sync daemon.",
	}

	var (
		enable     bool
		configPath string
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install the systemd --user service unit for gdrive-sync.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var execStart string
			if cmd.Flags().Changed("config") {
				if strings.TrimSpace(configPath) != "" {
					execStart = systemd.ResolveExecStartWithConfig(configPath)
				} else {
					execStart = systemd.ResolveExecStart()
				}
			} else {
				execStart = systemd.ResolveExecStartPreservingExisting()
			}
			unitPath, err := serviceInstallFn(enable, execStart)
			if err != nil {
				return fmt.Errorf("failed to install service: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Installed systemd user unit: %s\n", unitPath)
			if enable {
				fmt.Fprintln(cmd.OutOrStdout(), "Service enabled and started.")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Run 'gdrive-sync service start' when ready.")
			}
			return nil
		},
	}
	installCmd.Flags().BoolVar(&enable, "enable", true, "Enable and start immediately")
	installCmd.Flags().StringVar(&configPath, "config", "", "Custom config path (preserves existing unit arguments when omitted)")

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop, disable, and remove the systemd --user service unit.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			existed, err := systemd.UninstallService()
			if err != nil {
				return err
			}
			if existed {
				fmt.Fprintf(cmd.OutOrStdout(), "Removed %s\n", systemd.GetUnitPath())
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Service unit was not installed.")
			}
			return nil
		},
	}

	makeActionCmd := func(name, short, successMsg string) *cobra.Command {
		return &cobra.Command{
			Use:   name,
			Short: short,
			RunE: func(cmd *cobra.Command, _ []string) error {
				res := serviceActionFn(name)
				if res.ExitCode != 0 {
					msg := strings.TrimSpace(res.Stderr)
					if msg == "" {
						msg = fmt.Sprintf("failed to %s service", name)
					}
					return &ExitError{Code: res.ExitCode, Err: errors.New(msg)}
				}
				fmt.Fprintln(cmd.OutOrStdout(), successMsg)
				return nil
			},
		}
	}

	syncNowCmd := &cobra.Command{
		Use:   "sync-now",
		Short: "Trigger an immediate sync cycle on the running daemon (SIGUSR1).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !serviceSignalFn() {
				return &ExitError{Code: 1, Err: errors.New("gdrive-sync service is not active")}
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Triggered immediate sync.")
			return nil
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show systemd --user status for gdrive-sync.",
		Run: func(cmd *cobra.Command, _ []string) {
			res := systemd.ServiceAction("status")
			out := res.Stdout
			if out == "" {
				out = res.Stderr
			}
			fmt.Fprintln(cmd.OutOrStdout(), strings.TrimRight(out, "\n"))
		},
	}

	var (
		lines  int
		follow bool
		asJSON bool
	)
	logsCmd := &cobra.Command{
		Use:   "logs",
		Short: "View journalctl logs for the gdrive-sync user service.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if asJSON {
				entries, err := systemd.ReadServiceLogs(lines)
				if err != nil {
					return err
				}
				return writeJSON(cmd.OutOrStdout(), entries)
			}
			rc := systemd.TailServiceLogs(lines, follow)
			if rc != 0 {
				return &ExitError{Code: rc}
			}
			return nil
		},
	}
	logsCmd.Flags().IntVarP(&lines, "lines", "n", 50, "Number of log lines")
	logsCmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow log output")
	logsCmd.Flags().BoolVar(&asJSON, "json", false, "Emit structured JSON log entries")

	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start the systemd --user service (installs it automatically if not yet installed).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if serviceStateFn() == "not-installed" {
				unitPath, err := serviceInstallFn(true, "")
				if err != nil {
					return fmt.Errorf("failed to install and start service: %w", err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Installed and started systemd user service: %s\n", unitPath)
				return nil
			}
			res := serviceActionFn("start")
			if res.ExitCode != 0 {
				msg := strings.TrimSpace(res.Stderr)
				if msg == "" {
					msg = "failed to start service"
				}
				return &ExitError{Code: res.ExitCode, Err: errors.New(msg)}
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Service started.")
			return nil
		},
	}

	svc.AddCommand(
		installCmd,
		uninstallCmd,
		startCmd,
		makeActionCmd("stop", "Stop the systemd --user service.", "Service stopped."),
		makeActionCmd("restart", "Restart the systemd --user service.", "Service restarted."),
		syncNowCmd,
		statusCmd,
		logsCmd,
	)
	return svc
}

func newPluginCmd() *cobra.Command {
	pluginCmd := &cobra.Command{
		Use:   "plugin",
		Short: "Install or remove the bundled Omarchy shell bar plugin.",
	}

	var (
		force   bool
		enable  bool
		section string
		dir     string
	)
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install the bundled Omarchy bar plugin (io.github.jpo.gdrive-sync).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			installedDir, err := omarchyplugin.Install(dir, force)
			if err != nil {
				return err
			}
			omarchyplugin.RescanShellPlugins()
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Installed Omarchy plugin %s to %s\n", omarchyplugin.PluginID, installedDir)
			if enable {
				if err := omarchyplugin.PutOnBar(section); err != nil {
					return err
				}
				fmt.Fprintf(out, "Added %s to the Omarchy bar (%s section).\n", omarchyplugin.PluginID, section)
			} else {
				fmt.Fprintf(out, "Next step: run 'omarchy bar put %s --section right' to add it to your bar.\n", omarchyplugin.PluginID)
			}
			return nil
		},
	}
	installCmd.Flags().BoolVar(&force, "force", false, "Overwrite even if the plugin directory is git-managed")
	installCmd.Flags().BoolVar(&enable, "enable", false, "Also add the widget to the Omarchy bar")
	installCmd.Flags().StringVar(&section, "section", "right", "Bar section to place the widget in when --enable is used")
	installCmd.Flags().StringVar(&dir, "dir", "", "Custom plugin target directory")

	var uninstallDir string
	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the installed Omarchy bar plugin (io.github.jpo.gdrive-sync).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			existed, err := omarchyplugin.Uninstall(uninstallDir)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if existed {
				omarchyplugin.RescanShellPlugins()
				fmt.Fprintf(out, "Removed Omarchy plugin %s.\n", omarchyplugin.PluginID)
			} else {
				fmt.Fprintf(out, "Omarchy plugin %s was not installed.\n", omarchyplugin.PluginID)
			}
			return nil
		},
	}
	uninstallCmd.Flags().StringVar(&uninstallDir, "dir", "", "Custom plugin target directory")

	pluginCmd.AddCommand(installCmd, uninstallCmd)
	return pluginCmd
}

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	root := NewRootCmd()
	if err := root.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			if exitErr.Err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", exitErr.Err)
			}
			return exitErr.Code
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}
