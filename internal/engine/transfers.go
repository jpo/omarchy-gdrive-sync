package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/planner"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

func strPtrOpt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func i64PtrVal(v int64) *int64     { return &v }
func f64PtrVal(v float64) *float64 { return &v }

func remoteToCachedNode(r models.RemoteItem) state.CachedRemoteNode {
	return state.CachedRemoteNode{
		RemoteID:    r.RemoteID,
		ParentID:    r.ParentID,
		Name:        path.Base(r.RelPath),
		MimeType:    r.MimeType,
		Version:     r.Version,
		Size:        r.Size,
		Mtime:       r.Mtime,
		SHA256:      r.SHA256,
		MD5:         r.MD5,
		WebViewLink: r.WebViewLink,
		CanEdit:     r.CanEdit,
		CanTrash:    r.CanTrash,
		CanDelete:   r.CanDelete,
	}
}

func (e *Engine) buildSyncRecord(relPath string, itemType models.ItemType, remote *models.RemoteItem, localPath string, knownSHA256 string) (state.SyncRecord, error) {
	rec := state.SyncRecord{
		RelPath:      relPath,
		ItemType:     itemType,
		LastSyncedAt: nowUnixFloat(),
	}
	if remote != nil {
		rec.RemoteID = strPtrOpt(remote.RemoteID)
		if remote.Version > 0 {
			rec.RemoteVersion = i64PtrVal(remote.Version)
		}
		rec.RemoteMimeType = strPtrOpt(remote.MimeType)
		rec.RemoteSHA256 = strPtrOpt(remote.SHA256)
		rec.RemoteMD5 = strPtrOpt(remote.MD5)
		rec.RemoteMtime = f64PtrVal(remote.Mtime)
		rec.RemoteSize = i64PtrVal(remote.Size)
	}
	if localPath != "" {
		fi, err := os.Lstat(localPath)
		if err != nil {
			return rec, err
		}
		mtime := float64(fi.ModTime().UnixNano()) / 1e9
		rec.LocalMtime = f64PtrVal(mtime)
		if itemType != models.ItemTypeFolder {
			sz := fi.Size()
			rec.LocalSize = i64PtrVal(sz)
			sha := knownSHA256
			if sha == "" {
				sha, err = ComputeSHA256(localPath)
				if err != nil {
					return rec, err
				}
			}
			rec.LocalSHA256 = strPtrOpt(sha)
		}
	}
	return rec, nil
}

func isParallelKind(k models.ActionKind) bool {
	switch k {
	case models.ActionDownload, models.ActionUpload, models.ActionConflictKeepBoth, models.ActionRecordOnly:
		return true
	default:
		return false
	}
}

func (e *Engine) executeActions(
	ctx context.Context,
	rootID string,
	expectedDirID string,
	baseline map[string]state.SyncRecord,
	remoteItems map[string]models.RemoteItem,
	actions []models.SyncAction,
	result *models.SyncResult,
	prog *SyncProgress,
) {
	if len(actions) == 0 {
		return
	}

	var (
		mu        sync.Mutex
		folderIDs = map[string]string{"": rootID}
		total     = len(actions)
		doneCount = 0
	)
	for rel, rem := range remoteItems {
		if rem.ItemType == models.ItemTypeFolder && rem.RemoteID != "" {
			folderIDs[rel] = rem.RemoteID
		}
	}

	lookupParentID := func(relPath string) (string, error) {
		parent := path.Dir(relPath)
		if parent == "." || parent == "/" {
			parent = ""
		}
		mu.Lock()
		id, ok := folderIDs[parent]
		mu.Unlock()
		if ok && id != "" {
			return id, nil
		}
		return "", fmt.Errorf("missing remote parent folder ID for %q (parent %q)", relPath, parent)
	}

	recordFolderID := func(relPath, id string) {
		if id == "" {
			return
		}
		mu.Lock()
		folderIDs[relPath] = id
		mu.Unlock()
	}

	runOne := func(idx int, act models.SyncAction) {
		if ctx.Err() != nil {
			return
		}
		if prog != nil && prog.OnActionStart != nil {
			prog.OnActionStart(idx, total, act)
		}
		err := e.executeSingleAction(ctx, expectedDirID, baseline, remoteItems, act, lookupParentID, recordFolderID, result, &mu)
		mu.Lock()
		doneCount++
		if err != nil {
			result.Errors = append(result.Errors, models.ItemNote{RelPath: act.RelPath, Message: err.Error()})
		}
		mu.Unlock()
		if prog != nil && prog.OnActionDone != nil {
			prog.OnActionDone(idx, total, act, err)
		}
	}

	// Split into phase 0 (sequential mkdirs & folder conflicts), phase 1 (parallel file transfers),
	// and phase 2+3 (sequential deletes & baseline cleanup).
	var phase0, phase1, phaseRest []models.SyncAction
	for _, a := range actions {
		switch {
		case a.Kind == models.ActionMkdirLocal || a.Kind == models.ActionMkdirRemote || (a.Kind == models.ActionConflictKeepBoth && a.ItemType == models.ItemTypeFolder):
			phase0 = append(phase0, a)
		case isParallelKind(a.Kind):
			phase1 = append(phase1, a)
		default:
			phaseRest = append(phaseRest, a)
		}
	}

	seqIdx := 0
	for _, act := range phase0 {
		seqIdx++
		if err := verifyRootIdentity(e.Config.LocalDir, expectedDirID); err != nil {
			result.Errors = append(result.Errors, models.ItemNote{RelPath: act.RelPath, Message: err.Error()})
			return
		}
		runOne(seqIdx, act)
	}

	if len(phase1) > 0 {
		workers := e.Config.TransferWorkers
		if workers < 1 {
			workers = 4
		}
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for _, act := range phase1 {
			if ctx.Err() != nil {
				break
			}
			seqIdx++
			curIdx := seqIdx
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, a models.SyncAction) {
				defer wg.Done()
				defer func() { <-sem }()
				runOne(i, a)
			}(curIdx, act)
		}
		wg.Wait()
	}

	for _, act := range phaseRest {
		seqIdx++
		if err := verifyRootIdentity(e.Config.LocalDir, expectedDirID); err != nil {
			result.Errors = append(result.Errors, models.ItemNote{RelPath: act.RelPath, Message: err.Error()})
			return
		}
		runOne(seqIdx, act)
	}
}

func (e *Engine) executeSingleAction(
	ctx context.Context,
	expectedDirID string,
	baseline map[string]state.SyncRecord,
	remoteItems map[string]models.RemoteItem,
	act models.SyncAction,
	lookupParentID func(relPath string) (string, error),
	recordFolderID func(relPath, id string),
	result *models.SyncResult,
	resMu *sync.Mutex,
) error {
	if err := verifyRootIdentity(e.Config.LocalDir, expectedDirID); err != nil {
		return err
	}
	localDir := e.Config.LocalDir
	localPath, err := safeResolveLocalPath(localDir, act.RelPath)
	if err != nil {
		return err
	}

	maxBytes := e.Config.MaxFileSizeBytes()

	switch act.Kind {
	case models.ActionMkdirLocal:
		if err := mkdirAllUnderRoot(localDir, act.RelPath); err != nil {
			return err
		}
		rec, err := e.buildSyncRecord(act.RelPath, models.ItemTypeFolder, act.RemoteItem, localPath, "")
		if err != nil {
			return err
		}
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		result.MkdirLocal = append(result.MkdirLocal, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionMkdirRemote:
		parentID, err := lookupParentID(act.RelPath)
		if err != nil {
			return err
		}
		created, err := e.Remote.Mkdir(ctx, act.RelPath, parentID)
		if err != nil {
			return err
		}
		recordFolderID(act.RelPath, created.RemoteID)
		_ = e.State.ApplyRemoteCacheChanges([]state.CachedRemoteNode{remoteToCachedNode(created)}, nil, "")
		rec, err := e.buildSyncRecord(act.RelPath, models.ItemTypeFolder, &created, localPath, "")
		if err != nil {
			return err
		}
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		result.MkdirRemote = append(result.MkdirRemote, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionDownload:
		if act.RemoteItem == nil {
			return errors.New("missing remote metadata for download")
		}
		if maxBytes != nil && act.RemoteItem.ItemType == models.ItemTypeFile && act.RemoteItem.Size > *maxBytes {
			resMu.Lock()
			result.Skipped = append(result.Skipped, models.ItemNote{
				RelPath: act.RelPath,
				Message: fmt.Sprintf("remote file exceeds max_file_size_mb (%d bytes > %d bytes)", act.RemoteItem.Size, *maxBytes),
			})
			resMu.Unlock()
			return nil
		}
		parentRel := path.Dir(act.RelPath)
		if parentRel != "." && parentRel != "/" {
			if err := mkdirAllUnderRoot(localDir, parentRel); err != nil {
				return err
			}
		}
		if err := checkNoSymlinkComponents(localDir, act.RelPath); err != nil {
			return err
		}
		if err := e.Remote.DownloadFile(ctx, *act.RemoteItem, localPath, maxBytes); err != nil {
			return err
		}
		rec, err := e.buildSyncRecord(act.RelPath, act.RemoteItem.ItemType, act.RemoteItem, localPath, "")
		if err != nil {
			return err
		}
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		result.Downloaded = append(result.Downloaded, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionUpload:
		if err := checkNoSymlinkComponents(localDir, act.RelPath); err != nil {
			return err
		}
		fi, err := os.Lstat(localPath)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to upload non-regular file %q", act.RelPath)
		}
		if maxBytes != nil && fi.Size() > *maxBytes {
			resMu.Lock()
			result.Skipped = append(result.Skipped, models.ItemNote{
				RelPath: act.RelPath,
				Message: fmt.Sprintf("local file exceeds max_file_size_mb (%d bytes > %d bytes)", fi.Size(), *maxBytes),
			})
			resMu.Unlock()
			return nil
		}
		parentID := ""
		if act.RemoteItem == nil || act.RemoteItem.RemoteID == "" {
			parentID, err = lookupParentID(act.RelPath)
			if err != nil {
				return err
			}
		} else {
			parentID = act.RemoteItem.ParentID
		}
		uploaded, err := e.Remote.UploadFile(ctx, act.RelPath, localPath, parentID, act.RemoteItem)
		if err != nil {
			return err
		}
		if uploaded.ParentID == "" {
			uploaded.ParentID = parentID
		}
		_ = e.State.ApplyRemoteCacheChanges([]state.CachedRemoteNode{remoteToCachedNode(uploaded)}, nil, "")
		rec, err := e.buildSyncRecord(act.RelPath, models.ItemTypeFile, &uploaded, localPath, "")
		if err != nil {
			return err
		}
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		result.Uploaded = append(result.Uploaded, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionConflictKeepBoth:
		return e.executeConflictKeepBoth(ctx, localDir, localPath, baseline, remoteItems, act, maxBytes, result, resMu)

	case models.ActionRecordOnly:
		itemType := act.ItemType
		if act.RemoteItem != nil {
			itemType = act.RemoteItem.ItemType
		}
		rec, err := e.buildSyncRecord(act.RelPath, itemType, act.RemoteItem, localPath, act.ExpectedLocalSHA256)
		if err != nil {
			return err
		}
		return e.State.Upsert(rec)

	case models.ActionDeleteLocal:
		if err := checkNoSymlinkComponents(localDir, act.RelPath); err != nil {
			return err
		}
		// Safety re-check: refuse to delete if local file changed since scan.
		if act.ItemType != models.ItemTypeFolder && act.LocalItem != nil {
			if fi, serr := os.Lstat(localPath); serr == nil {
				curMtime := float64(fi.ModTime().UnixNano()) / 1e9
				if fi.Size() != act.LocalItem.Size || math.Abs(curMtime-act.LocalItem.Mtime) > planner.LocalMtimeToleranceSeconds {
					resMu.Lock()
					result.Skipped = append(result.Skipped, models.ItemNote{
						RelPath: act.RelPath,
						Message: "local file modified during sync; skipping local deletion",
					})
					resMu.Unlock()
					return nil
				}
			}
		}
		if _, serr := os.Lstat(localPath); errors.Is(serr, os.ErrNotExist) {
			return e.State.Delete(act.RelPath)
		}
		if act.ItemType == models.ItemTypeFolder {
			entries, rerr := os.ReadDir(localPath)
			if rerr == nil && len(entries) > 0 {
				resMu.Lock()
				result.Skipped = append(result.Skipped, models.ItemNote{
					RelPath: act.RelPath,
					Message: "local folder is not empty; skipping local deletion",
				})
				resMu.Unlock()
				return nil
			}
		}
		if e.Config.DeletePolicy == config.DeleteTrash {
			if _, err := MoveToLocalTrash(localPath, localDir); err != nil {
				return err
			}
		} else {
			if err := os.Remove(localPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := e.State.Delete(act.RelPath); err != nil {
			return err
		}
		resMu.Lock()
		result.DeletedLocal = append(result.DeletedLocal, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionDeleteRemote:
		if act.RemoteItem == nil {
			return e.State.Delete(act.RelPath)
		}
		useTrash := e.Config.DeletePolicy == config.DeleteTrash
		err := e.Remote.Delete(ctx, *act.RemoteItem, useTrash)
		if errors.Is(err, models.ErrRemoteFolderNotEmpty) {
			resMu.Lock()
			result.Skipped = append(result.Skipped, models.ItemNote{
				RelPath: act.RelPath,
				Message: "remote folder is not empty; skipping remote deletion",
			})
			resMu.Unlock()
			return nil
		}
		if err != nil {
			return err
		}
		_ = e.State.ApplyRemoteCacheChanges(nil, []string{act.RemoteItem.RemoteID}, "")
		if err := e.State.Delete(act.RelPath); err != nil {
			return err
		}
		resMu.Lock()
		result.DeletedRemote = append(result.DeletedRemote, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionForgetBaseline:
		return e.State.Delete(act.RelPath)

	default:
		return fmt.Errorf("unknown sync action %q", act.Kind)
	}
}

func (e *Engine) executeConflictKeepBoth(
	ctx context.Context,
	localDir, localPath string,
	baseline map[string]state.SyncRecord,
	remoteItems map[string]models.RemoteItem,
	act models.SyncAction,
	maxBytes *int64,
	result *models.SyncResult,
	resMu *sync.Mutex,
) error {
	if act.RemoteItem == nil {
		return errors.New("missing remote item for conflict_keep_both")
	}
	if err := checkNoSymlinkComponents(localDir, act.RelPath); err != nil {
		return err
	}

	// If remote is a folder, record pending_restore for all remote descendants BEFORE moving local aside.
	if act.RemoteItem.ItemType == models.ItemTypeFolder {
		prefix := act.RelPath + "/"
		var descendants []string
		for rel := range remoteItems {
			if strings.HasPrefix(rel, prefix) {
				descendants = append(descendants, rel)
			}
		}
		for rel := range baseline {
			if strings.HasPrefix(rel, prefix) {
				descendants = append(descendants, rel)
			}
		}
		if err := e.State.AddPendingRestores(descendants); err != nil {
			return err
		}
	}

	conflictAbs := MakeConflictPath(localPath)
	if err := movePath(localPath, conflictAbs); err != nil {
		return fmt.Errorf("failed to move local item aside for conflict copy: %w", err)
	}

	rollback := func() {
		_ = movePath(conflictAbs, localPath)
	}

	if act.RemoteItem.ItemType == models.ItemTypeFolder {
		if err := mkdirAllUnderRoot(localDir, act.RelPath); err != nil {
			rollback()
			return err
		}
		rec, err := e.buildSyncRecord(act.RelPath, models.ItemTypeFolder, act.RemoteItem, localPath, "")
		if err != nil {
			return err
		}
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
	} else {
		if maxBytes != nil && act.RemoteItem.ItemType == models.ItemTypeFile && act.RemoteItem.Size > *maxBytes {
			rollback()
			resMu.Lock()
			result.Skipped = append(result.Skipped, models.ItemNote{
				RelPath: act.RelPath,
				Message: fmt.Sprintf("conflicting remote file exceeds max_file_size_mb (%d bytes)", act.RemoteItem.Size),
			})
			resMu.Unlock()
			return nil
		}
		if err := e.Remote.DownloadFile(ctx, *act.RemoteItem, localPath, maxBytes); err != nil {
			rollback()
			return err
		}
		// Deduplicate if remote had no server checksum and downloaded bytes actually match moved local file!
		if act.LocalItem != nil && act.LocalItem.ItemType == models.ItemTypeFile {
			localSHA, err1 := ComputeSHA256(conflictAbs)
			remoteSHA, err2 := ComputeSHA256(localPath)
			if err1 == nil && err2 == nil && localSHA == remoteSHA {
				_ = os.Remove(conflictAbs)
				rec, err := e.buildSyncRecord(act.RelPath, act.RemoteItem.ItemType, act.RemoteItem, localPath, remoteSHA)
				if err != nil {
					return err
				}
				return e.State.Upsert(rec)
			}
		}
		rec, err := e.buildSyncRecord(act.RelPath, act.RemoteItem.ItemType, act.RemoteItem, localPath, "")
		if err != nil {
			return err
		}
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
	}

	conflictRel := filepath.ToSlash(conflictAbs)
	if rel, rerr := filepath.Rel(localDir, conflictAbs); rerr == nil {
		conflictRel = filepath.ToSlash(rel)
	}
	resMu.Lock()
	result.Conflicts = append(result.Conflicts, models.ConflictRecord{
		OriginalPath: act.RelPath,
		ConflictCopy: conflictRel,
	})
	if act.RemoteItem.ItemType == models.ItemTypeFolder {
		result.MkdirLocal = append(result.MkdirLocal, act.RelPath)
	} else {
		result.Downloaded = append(result.Downloaded, act.RelPath)
	}
	resMu.Unlock()
	return nil
}
