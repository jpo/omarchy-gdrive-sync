package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/gdrive"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/planner"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

type ScanProgressCallback func(foldersScanned, itemsFound int, currentPath string)
type StatusCallback func(msg string)

// SyncProgress provides optional callbacks invoked during a sync run.
type SyncProgress struct {
	OnPhase       func(phase string)
	OnScanRemote  ScanProgressCallback
	OnStatus      StatusCallback
	OnPlanReady   func(localCount, remoteCount int, actions []models.SyncAction)
	OnActionStart func(idx, total int, action models.SyncAction)
	OnActionDone  func(idx, total int, action models.SyncAction, err error)
}

// RemoteDriveBackend is the core interface implemented by gdrive.Adapter and test fakes.
type RemoteDriveBackend interface {
	About(ctx context.Context) (models.AccountInfo, error)
	GetRootID(ctx context.Context) (string, error)
	FetchFullTreeNodes(ctx context.Context, includeFolders []string, onProgress func(foldersScanned, itemsFound int, currentPath string)) (rootID string, nodes []state.CachedRemoteNode, startToken string, err error)
	FetchChanges(ctx context.Context, pageToken string) (upserts []state.CachedRemoteNode, deleteIDs []string, newStartPageToken string, err error)
	DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string, maxBytes *int64) error
	UploadFile(ctx context.Context, relPath, localPath, parentID string, existing *models.RemoteItem) (models.RemoteItem, error)
	Mkdir(ctx context.Context, relPath, parentID string) (models.RemoteItem, error)
	Delete(ctx context.Context, remote models.RemoteItem, useTrash bool) error
}

// SyncOptions configures an Engine.RunSync pass.
type SyncOptions struct {
	DryRun     bool
	FullScan   bool
	RebindRoot bool
	Progress   *SyncProgress
}

// Engine executes two-way sync cycles between a local directory and a RemoteDriveBackend.
type Engine struct {
	Config config.SyncConfig
	State  *state.Store
	Remote RemoteDriveBackend
}

// New creates a new sync Engine.
func New(cfg config.SyncConfig, store *state.Store, remote RemoteDriveBackend) *Engine {
	return &Engine{
		Config: cfg,
		State:  store,
		Remote: remote,
	}
}

func nowUnixFloat() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func (e *Engine) verifyBaselineBinding(
	localDir string,
	baseline map[string]state.SyncRecord,
	acct models.AccountInfo,
	opts SyncOptions,
) (expectedDirID string, err error) {
	hasBaseline := len(baseline) > 0
	canonDir := canonicalDirPath(localDir)

	recordedDir, hasDir, err := e.State.GetMeta("sync_local_dir")
	if err != nil {
		return "", err
	}
	if hasDir && recordedDir != "" && recordedDir != canonDir && !opts.RebindRoot {
		return "", fmt.Errorf(
			"%w: state database %s is bound to local_dir %q, refusing to sync with %q to prevent accidental deletions (run 'gdrive-sync sync --rebind-root' to bind this directory while preserving your baseline, or remove state.db to start fresh)",
			models.ErrGDriveSync, e.State.DBPath, recordedDir, canonDir,
		)
	}

	recordedDirID, hasDirID, err := e.State.GetMeta("sync_local_dir_id")
	if err != nil {
		return "", err
	}

	// Verify Google account binding by immutable PermissionID (primary) and email (fallback).
	recordedAcctID, hasAcctID, err := e.State.GetMeta("sync_account_id")
	if err != nil {
		return "", err
	}
	if hasAcctID && recordedAcctID != "" && acct.PermissionID != "" && recordedAcctID != acct.PermissionID {
		return "", fmt.Errorf(
			"%w: state database %s is bound to Google account ID %q, refusing to sync with %q (%s)",
			models.ErrGDriveSync, e.State.DBPath, recordedAcctID, acct.PermissionID, acct.Email,
		)
	}
	recordedEmail, hasEmail, err := e.State.GetMeta("sync_account_email")
	if err != nil {
		return "", err
	}
	if hasEmail && recordedEmail != "" && acct.Email != "" && !strings.EqualFold(recordedEmail, acct.Email) && (!hasAcctID || recordedAcctID == "") {
		return "", fmt.Errorf(
			"%w: state database %s is bound to Google account %q, refusing to sync with %q",
			models.ErrGDriveSync, e.State.DBPath, recordedEmail, acct.Email,
		)
	}
	if e.Config.AccountEmail != "" && acct.Email != "" && !strings.EqualFold(e.Config.AccountEmail, acct.Email) {
		return "", fmt.Errorf(
			"%w: config account_email is %q but OAuth session is authenticated as %q; update config or run 'gdrive-sync login --refresh'",
			models.ErrGDriveSync, e.Config.AccountEmail, acct.Email,
		)
	}

	var curRuntimeID, curPersistID string
	if info, statErr := os.Stat(localDir); statErr == nil && info.IsDir() {
		curRuntimeID = dirFSIdentity(info)
		curPersistID = persistentDirFSIdentity(localDir, info)
	} else if hasBaseline || opts.RebindRoot {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", fmt.Errorf(
				"%w: local sync root %q does not exist while state database %s tracks existing files; refusing to recreate an empty directory and delete cloud files",
				models.ErrGDriveSync, localDir, e.State.DBPath,
			)
		}
		if statErr != nil {
			return "", statErr
		}
		return "", fmt.Errorf("%w: local sync root %q is not a directory", models.ErrGDriveSync, localDir)
	}

	if hasBaseline && !opts.RebindRoot {
		if hasDirID && recordedDirID != "" && curPersistID != "" && recordedDirID != curPersistID {
			legacyExactMatch := curRuntimeID != "" && recordedDirID == curRuntimeID
			if !legacyExactMatch && !isLegacyAnonDevMigration(recordedDirID, curRuntimeID, localDir, baseline) {
				return "", fmt.Errorf(
					"%w: local sync root %q filesystem identity changed (%s -> %s); refusing to sync an unmounted or replaced directory and delete cloud files (run 'gdrive-sync sync --rebind-root' to explicitly bind this directory while preserving your baseline)",
					models.ErrGDriveSync, localDir, recordedDirID, curPersistID,
				)
			}
		}
		if !hasDir || recordedDir == "" || !hasDirID || recordedDirID == "" {
			if !verifyBaselineContentMatch(localDir, baseline) {
				return "", fmt.Errorf(
					"%w: state database %s tracks existing files without a bound local_dir identity, and no verified tracked file exists in %q; refusing to bind to an unmounted, unrelated, or empty directory",
					models.ErrGDriveSync, e.State.DBPath, localDir,
				)
			}
		}
	}

	if !opts.DryRun {
		if !hasDir || recordedDir == "" || (opts.RebindRoot && recordedDir != canonDir) {
			if err := e.State.SetMeta("sync_local_dir", canonDir); err != nil {
				return "", err
			}
		}
		if curPersistID != "" && (!hasDirID || recordedDirID == "" || recordedDirID != curPersistID) {
			if err := e.State.SetMeta("sync_local_dir_id", curPersistID); err != nil {
				return "", err
			}
		}
		if acct.PermissionID != "" && (!hasAcctID || recordedAcctID == "") {
			if err := e.State.SetMeta("sync_account_id", acct.PermissionID); err != nil {
				return "", err
			}
		}
		if acct.Email != "" && (!hasEmail || recordedEmail == "") {
			if err := e.State.SetMeta("sync_account_email", strings.ToLower(acct.Email)); err != nil {
				return "", err
			}
		}
	}
	return curRuntimeID, nil
}

// RunSync performs one complete 3-way sync pass.
func (e *Engine) RunSync(ctx context.Context, opts SyncOptions) (res *models.SyncResult, retErr error) {
	startedAt := nowUnixFloat()
	if !opts.DryRun {
		defer func() {
			e.recordRunSummary(startedAt, res, retErr)
		}()
	}

	localDir := e.Config.LocalDir
	sessionRel, err := filepath.Rel(canonicalDirPath(config.GetSessionDir()), canonicalDirPath(localDir))
	if err != nil {
		return nil, err
	}
	if sessionRel == "." || filepath.IsLocal(sessionRel) {
		return nil, fmt.Errorf("local sync root %q is inside the private gdrive-sync session directory", localDir)
	}

	acct, err := e.Remote.About(ctx)
	if err != nil {
		return nil, err
	}

	baseline, err := e.State.GetAll()
	if err != nil {
		return nil, err
	}
	pendingRestores, err := e.State.GetPendingRestores()
	if err != nil {
		return nil, err
	}

	if len(baseline) == 0 && !opts.DryRun {
		if err := os.MkdirAll(localDir, 0o755); err != nil {
			return nil, err
		}
	}

	expectedDirID, err := e.verifyBaselineBinding(localDir, baseline, acct, opts)
	if err != nil {
		return nil, err
	}

	pathFilter, err := SyncPathFilter(e.Config, e.State.DBPath)
	if err != nil {
		return nil, err
	}
	for rel, rec := range baseline {
		inScope := pathFilter.ShouldSync(rel, rec.ItemType == models.ItemTypeFolder)
		for parent := path.Dir(rel); inScope && parent != "." && parent != "/"; parent = path.Dir(parent) {
			inScope = pathFilter.ShouldSync(parent, true)
		}
		if !inScope {
			delete(baseline, rel)
		}
	}

	combinedSig := pathFilter.Signature() + "|ws:" + string(e.Config.WorkspaceFiles)
	prevFilterSig, hasFilterSig, err := e.State.GetMeta("filter_signature")
	if err != nil {
		return nil, err
	}
	filterChanged := !hasFilterSig || prevFilterSig != combinedSig

	// Phase 1: Local scan
	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("scan_local")
	}
	localItems, skippedSymlinks, err := scanLocalTreeWithSymlinks(localDir, pathFilter)
	if err != nil {
		return nil, err
	}

	// Phase 2: Remote scan (Changes API incremental or Full scan)
	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("scan_remote")
	}
	rootID, cachedNodes, err := e.syncRemoteCache(ctx, opts, combinedSig, filterChanged)
	if err != nil {
		return nil, err
	}

	remoteItems, buildSkipped := gdrive.BuildRemoteTree(rootID, cachedNodes, pathFilter, e.Config.WorkspaceFiles, baseline)

	// Phase 3: Deterministic 3-way planning
	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("plan")
	}
	actions := planner.PlanSync(baseline, localItems, remoteItems, planner.Options{
		ConflictPolicy:  e.Config.ConflictPolicy,
		DeletePolicy:    e.Config.DeletePolicy,
		HashFn:          func(li *models.LocalItem) (string, error) { return ComputeSHA256(li.AbsPath) },
		MD5Fn:           func(li *models.LocalItem) (string, error) { return ComputeMD5(li.AbsPath) },
		VerifyContent:   opts.FullScan,
		SkippedSymlinks: skippedSymlinks,
		PendingRestores: pendingRestores,
	})

	result := &models.SyncResult{
		DryRun:         opts.DryRun,
		ActionsPlanned: actions,
		Skipped:        buildSkipped,
	}
	recordSkippedBaselineSymlinks(baseline, skippedSymlinks, result)

	if opts.Progress != nil && opts.Progress.OnPlanReady != nil {
		opts.Progress.OnPlanReady(len(localItems), len(remoteItems), actions)
	}
	if opts.DryRun {
		return result, nil
	}

	// Re-verify root identity before mutating either side.
	if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
		return nil, err
	}

	// Phase 4: Execute planned actions
	e.executeActions(ctx, rootID, expectedDirID, baseline, remoteItems, actions, result, opts.Progress)
	return result, nil
}

func (e *Engine) syncRemoteCache(
	ctx context.Context,
	opts SyncOptions,
	combinedSig string,
	filterChanged bool,
) (string, map[string]state.CachedRemoteNode, error) {
	savedToken, hasToken, err := e.State.GetMeta("change_page_token")
	if err != nil {
		return "", nil, err
	}
	savedRootID, hasRootID, err := e.State.GetMeta("drive_root_id")
	if err != nil {
		return "", nil, err
	}
	lastFull, err := e.State.GetLastFullScanTime()
	if err != nil {
		return "", nil, err
	}
	staleFull := lastFull == nil || (nowUnixFloat()-*lastFull) >= 86400.0

	canUseChanges := !opts.FullScan && !filterChanged && !staleFull && hasToken && savedToken != "" && hasRootID && savedRootID != ""
	if canUseChanges {
		upserts, deletes, nextToken, chErr := e.Remote.FetchChanges(ctx, savedToken)
		if chErr == nil {
			if !opts.DryRun {
				if err := e.State.ApplyRemoteCacheChanges(upserts, deletes, nextToken); err != nil {
					return "", nil, err
				}
			}
			cached, err := e.State.GetAllRemoteCache()
			if err != nil {
				return "", nil, err
			}
			if opts.DryRun {
				// Apply deltas in memory only for dry-run preview without mutating DB.
				for _, id := range deletes {
					delete(cached, id)
				}
				for _, n := range upserts {
					cached[n.RemoteID] = n
				}
			}
			return savedRootID, cached, nil
		}
		if !errors.Is(chErr, models.ErrChangeTokenExpired) {
			return "", nil, chErr
		}
		slog.Info("Google Drive change page token expired; falling back to full scan")
	}

	var onProgress func(foldersScanned, itemsFound int, currentPath string)
	if opts.Progress != nil {
		onProgress = opts.Progress.OnScanRemote
	}
	rootID, nodes, startToken, err := e.Remote.FetchFullTreeNodes(ctx, e.Config.IncludeFolders, onProgress)
	if err != nil {
		return "", nil, err
	}
	if !opts.DryRun {
		if err := e.State.ReplaceRemoteCache(nodes, rootID, startToken, combinedSig, true); err != nil {
			return "", nil, err
		}
	}
	nodeMap := make(map[string]state.CachedRemoteNode, len(nodes))
	for _, n := range nodes {
		nodeMap[n.RemoteID] = n
	}
	return rootID, nodeMap, nil
}

func (e *Engine) recordRunSummary(startedAt float64, res *models.SyncResult, retErr error) {
	finishedAt := nowUnixFloat()
	run := state.SyncRunInfo{
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
		Status:     "ok",
	}
	if retErr != nil {
		run.Errors = 1
		run.Message = retErr.Error()
		if errors.Is(retErr, models.ErrAuthRequired) {
			run.Status = "auth_required"
		} else {
			run.Status = "error"
		}
		_ = e.State.RecordRun(run)
		return
	}
	if res == nil {
		_ = e.State.RecordRun(run)
		return
	}

	run.Uploaded = len(res.Uploaded)
	run.Downloaded = len(res.Downloaded)
	run.DeletedLocal = len(res.DeletedLocal)
	run.DeletedRemote = len(res.DeletedRemote)
	run.Conflicts = len(res.Conflicts)
	run.Errors = len(res.Errors)
	if len(res.Errors) > 0 {
		run.Status = "error"
		limit := len(res.Errors)
		if limit > 3 {
			limit = 3
		}
		errParts := make([]string, 0, limit)
		for _, item := range res.Errors[:limit] {
			errParts = append(errParts, fmt.Sprintf("%s: %s", item.RelPath, item.Message))
		}
		run.Message = strings.Join(errParts, "; ")
	}
	_ = e.State.RecordRun(run)

	events := make([]state.SyncEvent, 0,
		len(res.Uploaded)+len(res.Downloaded)+
			len(res.DeletedLocal)+len(res.DeletedRemote)+
			len(res.MkdirLocal)+len(res.MkdirRemote)+
			len(res.Conflicts)+len(res.Errors),
	)
	for _, p := range res.Uploaded {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "uploaded", RelPath: p})
	}
	for _, p := range res.Downloaded {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "downloaded", RelPath: p})
	}
	for _, p := range res.DeletedLocal {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "deleted_local", RelPath: p})
	}
	for _, p := range res.DeletedRemote {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "deleted_remote", RelPath: p})
	}
	for _, p := range res.MkdirLocal {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "mkdir_local", RelPath: p})
	}
	for _, p := range res.MkdirRemote {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "mkdir_remote", RelPath: p})
	}
	for _, c := range res.Conflicts {
		events = append(events, state.SyncEvent{
			OccurredAt: finishedAt,
			Action:     "conflict",
			RelPath:    c.OriginalPath,
			Detail:     c.ConflictCopy,
		})
	}
	for _, item := range res.Errors {
		events = append(events, state.SyncEvent{
			OccurredAt: finishedAt,
			Action:     "error",
			RelPath:    item.RelPath,
			Detail:     item.Message,
		})
	}
	if len(events) > 0 {
		_ = e.State.RecordEvents(events)
	}
}
