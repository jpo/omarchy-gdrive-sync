package models

import (
	"errors"
	"fmt"
	"time"
)

// ItemType distinguishes files, folders, and Google Workspace materializations
// across local, remote, and baseline snapshots.
type ItemType string

const (
	ItemTypeFile            ItemType = "file"
	ItemTypeFolder          ItemType = "folder"
	ItemTypeWorkspaceLink   ItemType = "workspace_link"
	ItemTypeWorkspaceExport ItemType = "workspace_export"
)

// IsWorkspace reports whether t represents a read-only Google Workspace materialization.
func (t ItemType) IsWorkspace() bool {
	return t == ItemTypeWorkspaceLink || t == ItemTypeWorkspaceExport
}

// IsFileLike reports whether t is stored on disk as a regular file (binary file, link, or export).
func (t ItemType) IsFileLike() bool {
	return t == ItemTypeFile || t == ItemTypeWorkspaceLink || t == ItemTypeWorkspaceExport
}

// Sentinel errors for error classification across engine, remote, daemon, and CLI.
var (
	ErrGDriveSync           = errors.New("gdrive-sync error")
	ErrAuthRequired         = fmt.Errorf("%w: authentication required", ErrGDriveSync)
	ErrSyncLocked           = fmt.Errorf("%w: another gdrive-sync operation is already running", ErrGDriveSync)
	ErrRateLimited          = fmt.Errorf("%w: rate limited by Google Drive", ErrGDriveSync)
	ErrQuotaExceeded        = fmt.Errorf("%w: Google Drive storage quota exceeded", ErrGDriveSync)
	ErrRemoteFolderNotEmpty = fmt.Errorf("%w: remote folder not empty", ErrGDriveSync)
	ErrRemoteChanged        = fmt.Errorf("%w: remote item changed since scan", ErrGDriveSync)
	ErrChangeTokenExpired   = fmt.Errorf("%w: Google Drive change page token expired", ErrGDriveSync)
)

// AuthRequiredError wraps an error indicating interactive OAuth re-authentication is required.
type AuthRequiredError struct {
	Msg string
	Err error
}

func (e *AuthRequiredError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Msg, e.Err)
	}
	return e.Msg
}

func (e *AuthRequiredError) Unwrap() error { return ErrAuthRequired }

// RateLimitError wraps an HTTP 429 or 403 rateLimitExceeded response.
type RateLimitError struct {
	Msg        string
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Msg, e.Err)
	}
	return e.Msg
}

func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

// QuotaExceededError wraps a Google Drive storageQuotaExceeded error.
type QuotaExceededError struct {
	Msg string
	Err error
}

func (e *QuotaExceededError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Msg, e.Err)
	}
	return e.Msg
}

func (e *QuotaExceededError) Unwrap() error { return ErrQuotaExceeded }

// StorageQuota summarizes Google Drive account storage usage.
type StorageQuota struct {
	Limit             int64 // 0 means unlimited
	Usage             int64
	UsageInDrive      int64
	UsageInDriveTrash int64
}

// AccountInfo describes the authenticated Google Drive user and quota.
type AccountInfo struct {
	Email        string
	PermissionID string
	DisplayName  string
	Quota        StorageQuota
}

// LocalItem is a snapshot of a file or directory on the local filesystem.
type LocalItem struct {
	RelPath  string
	ItemType ItemType
	AbsPath  string
	Size     int64
	Mtime    float64
}

// RemoteItem is a snapshot of a file, folder, or materialized Google Workspace doc in My Drive.
type RemoteItem struct {
	RelPath        string
	ItemType       ItemType
	RemoteID       string
	ParentID       string
	MimeType       string
	ExportMimeType string
	Version        int64
	Size           int64
	Mtime          float64
	SHA256         string
	MD5            string
	WebViewLink    string
	CanEdit        bool
	CanTrash       bool
	CanDelete      bool
}

// ActionKind represents ordered operations emitted by the 3-way sync planner.
type ActionKind string

const (
	ActionMkdirLocal       ActionKind = "mkdir_local"
	ActionMkdirRemote      ActionKind = "mkdir_remote"
	ActionDownload         ActionKind = "download"
	ActionUpload           ActionKind = "upload"
	ActionConflictKeepBoth ActionKind = "conflict_keep_both"
	ActionDeleteLocal      ActionKind = "delete_local"
	ActionDeleteRemote     ActionKind = "delete_remote"
	ActionRecordOnly       ActionKind = "record_only"
	ActionForgetBaseline   ActionKind = "forget_baseline"
)

// SyncAction is a single planned synchronization operation.
type SyncAction struct {
	Kind                ActionKind
	RelPath             string
	ItemType            ItemType
	Reason              string
	LocalItem           *LocalItem
	RemoteItem          *RemoteItem
	ExpectedLocalSHA256 string
}

// ConflictRecord records a keep-both conflict pair.
type ConflictRecord struct {
	OriginalPath string
	ConflictCopy string
}

// ItemNote records a skipped item or error for a path.
type ItemNote struct {
	RelPath string
	Message string
}

// SyncResult summarizes the outcome of a sync cycle.
type SyncResult struct {
	DryRun         bool
	ActionsPlanned []SyncAction
	Uploaded       []string
	Downloaded     []string
	MkdirLocal     []string
	MkdirRemote    []string
	DeletedLocal   []string
	DeletedRemote  []string
	Conflicts      []ConflictRecord
	Skipped        []ItemNote
	Errors         []ItemNote
}

// HasChanges returns true if any mutation or conflict occurred.
func (r *SyncResult) HasChanges() bool {
	return len(r.Uploaded) > 0 ||
		len(r.Downloaded) > 0 ||
		len(r.MkdirLocal) > 0 ||
		len(r.MkdirRemote) > 0 ||
		len(r.DeletedLocal) > 0 ||
		len(r.DeletedRemote) > 0 ||
		len(r.Conflicts) > 0
}

// Merge appends outcomes from a sub-result into this total result.
func (r *SyncResult) Merge(sub *SyncResult) {
	if sub == nil {
		return
	}
	r.Uploaded = append(r.Uploaded, sub.Uploaded...)
	r.Downloaded = append(r.Downloaded, sub.Downloaded...)
	r.MkdirLocal = append(r.MkdirLocal, sub.MkdirLocal...)
	r.MkdirRemote = append(r.MkdirRemote, sub.MkdirRemote...)
	r.DeletedLocal = append(r.DeletedLocal, sub.DeletedLocal...)
	r.DeletedRemote = append(r.DeletedRemote, sub.DeletedRemote...)
	r.Conflicts = append(r.Conflicts, sub.Conflicts...)
	r.Skipped = append(r.Skipped, sub.Skipped...)
	r.Errors = append(r.Errors, sub.Errors...)
}
