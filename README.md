# omarchy-gdrive-sync

Two-way **Google Drive** (My Drive) sync CLI (`gdrive-sync`), `systemd --user` background daemon, and native **Omarchy** shell bar plugin (`io.github.jpo.gdrive-sync`), written in pure Go (single static binary, no CGO).

![Omarchy Google Drive bar panel](preview.png)

> **Status: Public Beta (`v0.3.0`)** — Always preview your first sync with `gdrive-sync sync --dry-run` before running a live sync, and keep a backup of critical files.

## Features

- **Single static Go binary**: Pure Go (`CGO_ENABLED=0`) with SQLite (`modernc.org/sqlite`), lightweight native Google Drive API v3 + OAuth 2.0 PKCE HTTP client (no heavy SDK/gRPC dependencies), and `fsnotify` inotify watching.
- **Two-way 3-way-merge sync** backed by a local SQLite baseline (`~/.local/state/gdrive-sync/state.db`) so edits, additions, deletions, and conflicts are tracked accurately.
- **Fast incremental sync via Google Drive Changes API**:
  - Full scans capture a `startPageToken` before listing My Drive and store the remote tree in SQLite `remote_cache`.
  - Subsequent polls use a single lightweight `changes.list` request to pull only remote deltas, with automatic fallback to a full scan every 24 hours, on filter changes, or if a change token expires.
  - Uses Google Drive's server-side `sha256Checksum` (and `md5Checksum` fallback) to deduplicate identical files without transferring bytes.
- **Resumable chunked uploads**: Small files (`<= 5 MiB`) use single-request multipart upload; larger files stream via Drive v3 `uploadType=resumable` chunks with optimistic `version` concurrency checks.
- **Configurable Google Workspace file handling** (`workspace_files`):
  - `"skip"` *(default)*: Sync binary files only and safely skip native Google Docs/Sheets/Slides/Forms.
  - `"link"`: Materialize clickable FreeDesktop `.desktop` web shortcuts (`<name>.gdoc.desktop`) that open directly in your browser.
  - `"export"`: Export read-only local copies (`.docx`, `.xlsx`, `.pptx`, `.svg`, `.json`) tracked by Drive version; local edits are preserved as conflict copies rather than overwriting the native cloud doc.
- **Zero-data-loss defaults**:
  - Conflicts default to `keep-both` (`<name>.conflict-<host>-<timestamp><ext>`).
  - Deletions default to `trash`: remote deletions move local files to FreeDesktop Trash (with fallback to `.gdrive-sync-trash/`), and local deletions move remote files to Google Drive Trash (recoverable for 30 days).
  - Files modified on one side and deleted on the other are preserved rather than destroyed.
  - Duplicate sibling filenames in Google Drive are handled safely without clobbering data.
  - The SQLite baseline is bound to your canonical `local_dir`, persistent filesystem identity (`statfs f_fsid + st_ino`, Btrfs reboot-safe), and Google account `permissionId`.
- **Linux / Omarchy desktop integration**:
  - Supports Google Cloud `credentials.json` OR `client_id` + **1Password CLI (`op read`)** on-demand during `login`/`reauth` (plaintext secrets in `config.toml` are rejected).
  - Background `sync` and `daemon` run unattended using the cached OAuth session in `~/.local/state/gdrive-sync/session/oauth.json` (`0600` in a `0700` dir).
  - Sends desktop notifications via `notify-send` on auth expiration, storage quota errors, conflicts, or repeated errors.
  - Ships with `gdrive-sync service install` to set up a hardened `systemd --user` daemon.

## Setting Up Google Cloud Desktop OAuth Credentials

`gdrive-sync` uses your own personal Google Cloud Desktop OAuth 2.0 client ID so your files stay strictly between your Linux machine and your Google account:

1. Open [Google Cloud Console](https://console.cloud.google.com/) and create (or select) a project.
2. Go to **APIs & Services → Library**, search for **Google Drive API**, and click **Enable**.
3. Go to **APIs & Services → OAuth consent screen**:
   - Choose **External** (or **Internal** if you use Google Workspace).
   - Fill in an app name (e.g. `gdrive-sync`) and your email.
   - Under **Test users**, add your own Google account email.
   - *(Note: Google expires refresh tokens after **7 days** while an External consent screen is in "Testing" status — `gdrive-sync` will alert you via desktop notification when `gdrive-sync reauth` is needed. Workspace Internal apps and Published apps do not have the 7-day expiry; for personal use, publishing the app and clicking through Google's unverified-app warning once during `gdrive-sync login` avoids the 7-day expiry.)*
4. Go to **APIs & Services → Credentials → Create Credentials → OAuth client ID**:
   - Application type: **Desktop app**.
   - Download the JSON file (e.g., save it with `chmod 600` at `~/.config/gdrive-sync/credentials.json`) **or** store the Client Secret in 1Password and reference it via `client_secret_ref = "op://..."`.

## Installation

### Option 1: Omarchy Bar Plugin (Recommended — no Go required)

Add the plugin in Omarchy:

```bash
omarchy plugin add https://github.com/jpo/omarchy-gdrive-sync.git --enable
```

Then click the **Google Drive** icon in your top bar and choose **Install Google Drive CLI**. The plugin downloads the SHA-256-verified prebuilt binary for your architecture (`amd64`/`arm64`) to `~/.local/bin/gdrive-sync` and immediately launches the guided `gdrive-sync setup` wizard.

### Option 2: Prebuilt binary (GitHub Releases)

Download the latest `linux_amd64` or `linux_arm64` archive from [GitHub Releases](https://github.com/jpo/omarchy-gdrive-sync/releases) and install `gdrive-sync` to `~/.local/bin/gdrive-sync`.

### Option 3: `go install` (requires Go 1.26+)

```bash
go install github.com/jpo/omarchy-gdrive-sync/cmd/gdrive-sync@latest
```

### Option 4: Build from source

```bash
git clone https://github.com/jpo/omarchy-gdrive-sync.git
cd omarchy-gdrive-sync
make install   # builds static binary and installs to ~/.local/bin/gdrive-sync
```

## Quick Start

Run the guided setup wizard — it walks you through creating or importing your Google Cloud Desktop OAuth JSON (auto-detecting downloads in `~/Downloads`), signs in via OAuth 2.0, previews and runs your first sync, enables the background daemon, and optionally installs the Omarchy bar widget:

```bash
gdrive-sync setup
```

<details>
<summary>Or run each step manually</summary>

```bash
# 1. Interactive configuration (~/.config/gdrive-sync/config.toml)
gdrive-sync init

# 2. Authenticate with Google Drive via browser loopback OAuth 2.0 PKCE
gdrive-sync login

# 3. Inspect remote Google Drive folders and quota
gdrive-sync ls
gdrive-sync du

# 4. Preview your first sync safely
gdrive-sync sync --dry-run

# 5. Run your first two-way sync
gdrive-sync sync

# 6. Install and start the systemd user daemon
gdrive-sync service install --enable

# 7. Install and enable the Omarchy shell bar widget
gdrive-sync plugin install --enable
```

</details>

## Configuration

Config lives at `~/.config/gdrive-sync/config.toml` (respects `XDG_CONFIG_HOME`):

```toml
account_email = "you@gmail.com"
credentials_file = "~/.config/gdrive-sync/credentials.json"  # or leave blank and use client_id + client_secret_ref
client_id = ""
client_secret_ref = ""             # optional "op://..." 1Password reference; plaintext secrets are rejected
local_dir = "~/GoogleDrive"
poll_interval_seconds = 120
debounce_seconds = 5
conflict_policy = "keep-both"      # "keep-both" | "prefer-local" | "prefer-remote"
delete_policy = "trash"            # "trash" | "delete" | "ignore"
workspace_files = "skip"           # "skip" | "link" | "export"
include_folders = []               # empty = sync entire My Drive; e.g. ["Documents", "Notes"]
max_file_size_mb = 1024            # 0 = unlimited
scan_workers = 4
transfer_workers = 4
notify_on_auth_required = true
notify_on_conflict = true
notify_on_error = true
ignore_patterns = [
    ".DS_Store",
    "Thumbs.db",
    "desktop.ini",
    "*.swp",
    "*.swo",
    "*~",
    ".git/**",
    "node_modules/**",
    ".venv/**",
    "venv/**",
    "__pycache__/**",
    "*.pyc",
    ".gdrive-sync-*",
    ".gdriveignore",
]
```

You can also place a `.gdriveignore` file in your `local_dir` (one glob pattern per line, `#` comments supported).

## CLI Commands

| Command | Description |
| --- | --- |
| `gdrive-sync setup` | Guided first-run wizard (OAuth credentials import, config, login, dry-run/sync, daemon, Omarchy bar widget) |
| `gdrive-sync init` | Create or update `~/.config/gdrive-sync/config.toml` |
| `gdrive-sync login [--refresh] [--no-browser]` | Authenticate with Google Drive via OAuth 2.0 PKCE and cache session |
| `gdrive-sync reauth [--no-browser]` | Refresh Google OAuth session and nudge running daemon |
| `gdrive-sync logout [--local-only]` | Revoke OAuth token with Google and clear cached session |
| `gdrive-sync ls [PATH]` | List files and folders in remote My Drive |
| `gdrive-sync du [PATH]` | Show Drive storage quota and direct item sizes |
| `gdrive-sync sync [--dry-run] [--full] [--rebind-root]` | Run a two-way sync pass (`--full` forces full Drive scan & checksum verification) |
| `gdrive-sync daemon` | Run continuous local watcher + Changes API polling loop |
| `gdrive-sync status [--json]` | Show config, OAuth session, tracked items, last sync, live daemon state, and service state |
| `gdrive-sync activity [--json] [-n N]` | Show recent file sync events and recently synced files |
| `gdrive-sync service install\|uninstall\|start\|stop\|restart\|sync-now\|status\|logs [--json]` | Manage the `systemd --user` service, trigger an immediate sync, or view logs |
| `gdrive-sync plugin install [--enable] [--force] \| uninstall` | Install or remove the bundled Omarchy bar plugin (`io.github.jpo.gdrive-sync`) |
| `gdrive-sync version` | Print `gdrive-sync` version |

## Omarchy Bar Plugin

This repository is also a directly installable Omarchy shell plugin ([`manifest.json`](manifest.json) + [`plugin/`](plugin/)) with plugin ID **`io.github.jpo.gdrive-sync`**. It provides:

- **Live bar indicator**: Up to date, actively syncing, paused, or urgent alert on OAuth expiration / sync error.
- **Reactive updates**: Watches `~/.local/state/gdrive-sync/status.json` via `FileView` so status updates immediately when the daemon or CLI syncs without polling.
- **Keyboard-driven panel**: Pause/resume (or one-click enable) daemon toggle (`p`), *Sync now* (`s`), *Open folder* (`o`), *Configure / Setup* (`c`), *Tail logs* (`l`), *Refresh* (`r`), summary stats, a **Files** tab (`1`) with recently synced files (Enter/click opens in Folio), and a **Logs** tab (`2`) with recent service logs.

### Dependencies

- **Required**: Omarchy 4.5 / 4.6+ shell (`omarchy-shell`) and the `gdrive-sync` CLI binary in your `PATH` (or `~/.local/bin/gdrive-sync`). If you add the plugin via `omarchy plugin add` without the CLI installed (and without Go), clicking the bar icon offers a one-click verified binary installer and launches `gdrive-sync setup`. When the plugin is later updated via `omarchy plugin update`, the panel also detects an older CLI binary and offers a one-click update.
- **Optional**: [`1password-cli`](https://developer.1password.com/docs/cli/) (`op`) for automatic Google OAuth secret lookup and retrieval during `setup`/`login`/`reauth`, and `libnotify` (`notify-send`) for desktop notifications.

### Installing the Plugin

Install directly via Omarchy's native git plugin manager (no Go required — click the bar icon afterward to install the prebuilt CLI and run guided setup):

```bash
omarchy plugin add https://github.com/jpo/omarchy-gdrive-sync.git --enable
```

Or install the bundled plugin from an existing CLI binary (recommended for AUR / GitHub Release CLI installs):

```bash
gdrive-sync plugin install --enable
```

## Uninstall

To remove the Omarchy bar plugin, background service, and CLI binary:

```bash
# 1. Remove the Omarchy bar plugin (use whichever matches how you installed it)
omarchy plugin remove io.github.jpo.gdrive-sync
# or:
gdrive-sync plugin uninstall

# 2. Stop and uninstall the systemd --user daemon
gdrive-sync service uninstall

# 3. Remove the binary (if installed to ~/.local/bin)
rm -f ~/.local/bin/gdrive-sync
```

To also remove your configuration, cached OAuth session, and SQLite sync state (your synced files in `~/GoogleDrive` are untouched):

```bash
rm -rf ~/.config/gdrive-sync ~/.local/state/gdrive-sync
```

## Security Notes

- **Tokens at rest**: OAuth tokens are persisted atomically to `~/.local/state/gdrive-sync/session/oauth.json` (`0600` file inside a `0700` directory) alongside `state.db` (`0600`), `status.json` (`0600`), and `config.toml` (`0600` inside `0700`). While protected from other OS users, any process running under your own Linux user account can read cached tokens until you run `gdrive-sync logout`.
- **No plaintext secrets in config**: `config.toml` explicitly rejects `client_secret`, `refresh_token`, `access_token`, and `password` keys.
- **Filesystem & network hardening**: Remote filenames are validated against path traversal (`/` and control characters); download staging, conflict moves, publication, and upload snapshots stay rooted at verified directory file descriptors (`openat`/`O_NOFOLLOW`/`renameat2(RENAME_NOREPLACE)` and `os.OpenRoot`); `max_file_size_mb` is enforced on download streams via `io.LimitReader`; `.desktop` links restrict URLs to HTTPS Google domains; and all API/OAuth/redirect requests enforce HTTPS to trusted Google domains while stripping `Authorization` headers across hosts.
- **Omarchy shell plugin hardening**: All dynamic text renders via `Text.PlainText` (or sanitized before shared tooltip sinks), recent file paths are derived strictly from `local_dir` + validated `rel_path` (rejecting path traversal and ignoring raw `local_path`), and terminal launcher commands quote binary paths safely.

## Development

```bash
go test -race -count=1 ./...
node --test plugin/Model.test.mjs
go vet ./...
omarchy plugin validate .
make build
```

## License

[MIT](LICENSE)
