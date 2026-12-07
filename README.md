# gdrive-sync

Two-way **Google Drive** (My Drive) sync CLI and `systemd --user` background daemon for Linux, written in pure Go (single static binary, no CGO) and built with **Omarchy** in mind.

> **Status: Public Beta (`v0.1.0`)** — Always preview your first sync with `gdrive-sync sync --dry-run` before running a live sync, and keep a backup of critical files.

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
   - *(Note: Google expires refresh tokens after **7 days** while an External consent screen is in "Testing" status — `gdrive-sync` will alert you via desktop notification when `gdrive-sync reauth` is needed. Workspace Internal apps and Published apps do not have the 7-day expiry.)*
4. Go to **APIs & Services → Credentials → Create Credentials → OAuth client ID**:
   - Application type: **Desktop app**.
   - Download the JSON file (e.g., save it with `chmod 600` at `~/.config/gdrive-sync/credentials.json`) **or** store the Client Secret in 1Password and reference it via `client_secret_ref = "op://..."`.

## Installation

### Build from source (requires Go 1.26+)

```bash
git clone https://github.com/jpo/omarchy-gdrive-sync.git
cd omarchy-gdrive-sync
make install   # builds static binary and installs to ~/.local/bin/gdrive-sync
```

## Quick Start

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
```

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
| `gdrive-sync init` | Create or update `~/.config/gdrive-sync/config.toml` |
| `gdrive-sync login [--refresh] [--no-browser]` | Authenticate with Google Drive via OAuth 2.0 PKCE and cache session |
| `gdrive-sync reauth [--no-browser]` | Refresh Google OAuth session and nudge running daemon |
| `gdrive-sync logout [--local-only]` | Revoke OAuth token with Google and clear cached session |
| `gdrive-sync ls [PATH]` | List files and folders in remote My Drive |
| `gdrive-sync du [PATH]` | Show Drive storage quota and direct item sizes |
| `gdrive-sync sync [--dry-run] [--full] [--rebind-root]` | Run a two-way sync pass (`--full` forces full Drive scan & checksum verification) |
| `gdrive-sync daemon` | Run continuous local watcher + Changes API polling loop |
| `gdrive-sync status` | Show config, OAuth session, tracked items, last sync, and service state |
| `gdrive-sync service install\|uninstall\|start\|stop\|restart\|status\|logs` | Manage the `systemd --user` service |
| `gdrive-sync version` | Print `gdrive-sync` version |

## Security Notes

- **Tokens at rest**: OAuth tokens are persisted atomically to `~/.local/state/gdrive-sync/session/oauth.json` (`0600` file inside a `0700` directory) alongside `state.db` (`0600`) and `config.toml` (`0600` inside `0700`).
- **No plaintext secrets in config**: `config.toml` explicitly rejects `client_secret`, `refresh_token`, `access_token`, and `password` keys.
- **Filesystem & network hardening**: Remote filenames are validated against path traversal (`/` and control characters), local operations enforce symlink/root confinement via `os.OpenRoot` and `O_NOFOLLOW`, `max_file_size_mb` is enforced on download streams via `io.LimitReader`, `.desktop` links restrict URLs to HTTPS Google domains, and all API/OAuth/redirect requests enforce HTTPS to trusted Google domains while stripping `Authorization` headers across hosts.

## Development

```bash
go test -race -count=1 ./...
go vet ./...
CGO_ENABLED=0 make build
```

## License

[MIT](LICENSE)
