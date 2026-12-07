package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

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

func buildSyncRecordFromStat(relPath string, itemType models.ItemType, remote *models.RemoteItem, fi os.FileInfo, knownSHA256 string) state.SyncRecord {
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
	if fi != nil {
		mtime := float64(fi.ModTime().UnixNano()) / 1e9
		rec.LocalMtime = f64PtrVal(mtime)
		if itemType != models.ItemTypeFolder {
			sz := fi.Size()
			rec.LocalSize = i64PtrVal(sz)
			rec.LocalSHA256 = strPtrOpt(knownSHA256)
		}
	}
	return rec
}

func (e *Engine) buildSyncRecord(relPath string, itemType models.ItemType, remote *models.RemoteItem, localPath string, knownSHA256 string) (state.SyncRecord, error) {
	if localPath == "" {
		return buildSyncRecordFromStat(relPath, itemType, remote, nil, knownSHA256), nil
	}
	fi, err := os.Lstat(localPath)
	if err != nil {
		return state.SyncRecord{}, err
	}
	sha := knownSHA256
	if itemType != models.ItemTypeFolder && sha == "" {
		sha, err = ComputeSHA256(localPath)
		if err != nil {
			return state.SyncRecord{}, err
		}
	}
	return buildSyncRecordFromStat(relPath, itemType, remote, fi, sha), nil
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
	parentRel := path.Dir(act.RelPath)
	baseName := path.Base(act.RelPath)
	maxBytes := e.Config.MaxFileSizeBytes()

	switch act.Kind {
	case models.ActionMkdirLocal:
		dirFD, _, err := openVerifiedDirFD(localDir, expectedDirID, act.RelPath, true)
		if err != nil {
			return err
		}
		dirFile := os.NewFile(uintptr(dirFD), baseName)
		fi, statErr := dirFile.Stat()
		_ = dirFile.Close()
		if statErr != nil {
			return statErr
		}
		rec := buildSyncRecordFromStat(act.RelPath, models.ItemTypeFolder, act.RemoteItem, fi, "")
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
		dirFD, _, err := openVerifiedDirFD(localDir, expectedDirID, act.RelPath, false)
		if err != nil {
			return err
		}
		dirFile := os.NewFile(uintptr(dirFD), baseName)
		fi, statErr := dirFile.Stat()
		_ = dirFile.Close()
		if statErr != nil {
			return statErr
		}
		created, err := e.Remote.Mkdir(ctx, act.RelPath, parentID)
		if err != nil {
			return err
		}
		recordFolderID(act.RelPath, created.RemoteID)
		_ = e.State.ApplyRemoteCacheChanges([]state.CachedRemoteNode{remoteToCachedNode(created)}, nil, "")
		rec := buildSyncRecordFromStat(act.RelPath, models.ItemTypeFolder, &created, fi, "")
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
		parentFD, parentSt, err := openVerifiedDirFD(localDir, expectedDirID, parentRel, true)
		if err != nil {
			return err
		}
		defer unix.Close(parentFD)

		// Capture expected local SHA-256 through the verified parent FD before downloading so even
		// a same-size, preserved-mtime edit made between scan and commit (or during transfer) is
		// preserved as a conflict copy.
		expectedSHA := ""
		if act.LocalItem != nil {
			if e.Config.ConflictPolicy != config.ConflictPreferRemote {
				if baseRec, ok := baseline[act.RelPath]; ok && baseRec.LocalSHA256 != nil && *baseRec.LocalSHA256 != "" {
					expectedSHA = *baseRec.LocalSHA256
				}
			}
			if expectedSHA == "" {
				preSHA, shaErr := computeSHA256At(parentFD, baseName)
				if shaErr != nil && !errors.Is(shaErr, os.ErrNotExist) {
					return fmt.Errorf("cannot verify local file checksum before download for %q: %w", act.RelPath, shaErr)
				}
				expectedSHA = preSHA
			}
		}

		// Stage the download directly inside the verified parent directory FD (never resolving
		// localDir paths during download) and capture stat + SHA-256 from the staged FD before publish.
		tmpFile, tmpName, stagedSt, stagedSHA, err := stageDownloadToDirFD(ctx, e.Remote, *act.RemoteItem, parentFD, maxBytes)
		if err != nil {
			return err
		}

		// Re-verify root identity and that parentRel still resolves through non-symlink components
		// to the exact same pinned parent directory inode immediately before publication.
		if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
			_ = tmpFile.Close()
			_ = unlinkAt(parentFD, tmpName)
			return err
		}

		// Re-check destination AFTER transfer completes using FD-rooted atomic no-clobber placement
		// so a file created or edited locally during download is preserved as a conflict copy and
		// publication can never escape the verified sync root.
		conflictRec, err := commitDownloadedFileAt(parentFD, tmpFile, tmpName, baseName, parentRel, act.RelPath, act.LocalItem, expectedSHA)
		if err != nil {
			_ = unlinkAt(parentFD, tmpName)
			return err
		}
		rec := buildSyncRecordFromStat(act.RelPath, act.RemoteItem.ItemType, act.RemoteItem, stagedSt, stagedSHA)
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		if conflictRec != nil {
			result.Conflicts = append(result.Conflicts, *conflictRec)
		} else {
			result.Downloaded = append(result.Downloaded, act.RelPath)
		}
		resMu.Unlock()
		return nil

	case models.ActionUpload:
		if err := checkNoSymlinkComponents(localDir, act.RelPath); err != nil {
			return err
		}
		// Pin the upload source to a verified root FD and snapshot + hash the exact bytes so a
		// concurrent root swap or edit can never send an unrelated file or falsely mark newer bytes synced.
		snapPath, stBefore, shaBefore, err := stageUploadSnapshot(localDir, act.RelPath, expectedDirID, maxBytes)
		if err != nil {
			if errors.Is(err, errUploadExceedsMaxSize) {
				size := int64(0)
				if stBefore != nil {
					size = stBefore.Size()
				}
				resMu.Lock()
				result.Skipped = append(result.Skipped, models.ItemNote{
					RelPath: act.RelPath,
					Message: fmt.Sprintf("local file exceeds max_file_size_mb (%d bytes > %d bytes)", size, *maxBytes),
				})
				resMu.Unlock()
				return nil
			}
			return err
		}
		defer os.Remove(snapPath)

		parentID := ""
		if act.RemoteItem == nil || act.RemoteItem.RemoteID == "" {
			parentID, err = lookupParentID(act.RelPath)
			if err != nil {
				return err
			}
		} else {
			parentID = act.RemoteItem.ParentID
		}
		uploaded, err := e.Remote.UploadFile(ctx, act.RelPath, snapPath, parentID, act.RemoteItem)
		if err != nil {
			return err
		}
		if uploaded.ParentID == "" {
			uploaded.ParentID = parentID
		}
		_ = e.State.ApplyRemoteCacheChanges([]state.CachedRemoteNode{remoteToCachedNode(uploaded)}, nil, "")
		rec := buildSyncRecordFromStat(act.RelPath, models.ItemTypeFile, &uploaded, stBefore, shaBefore)
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		result.Uploaded = append(result.Uploaded, act.RelPath)
		resMu.Unlock()
		return nil

	case models.ActionConflictKeepBoth:
		return e.executeConflictKeepBoth(ctx, localDir, expectedDirID, baseline, remoteItems, act, maxBytes, result, resMu)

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
		parentFD, parentSt, err := openVerifiedDirFD(localDir, expectedDirID, parentRel, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return e.State.Delete(act.RelPath)
			}
			return err
		}
		defer unix.Close(parentFD)

		st, lerr := lstatAt(parentFD, baseName)
		if errors.Is(lerr, os.ErrNotExist) {
			return e.State.Delete(act.RelPath)
		}
		if lerr != nil {
			return lerr
		}
		if !statIsDir(st) && !statIsRegular(st) {
			return fmt.Errorf("refusing to delete symlink or special file %q", act.RelPath)
		}
		// Safety re-check: refuse to delete if local file changed since scan.
		if act.ItemType != models.ItemTypeFolder && act.LocalItem != nil && statIsRegular(st) {
			curMtime := float64(st.Mtim.Sec) + float64(st.Mtim.Nsec)/1e9
			if st.Size != act.LocalItem.Size || math.Abs(curMtime-act.LocalItem.Mtime) > planner.LocalMtimeToleranceSeconds {
				resMu.Lock()
				result.Skipped = append(result.Skipped, models.ItemNote{
					RelPath: act.RelPath,
					Message: "local file modified during sync; skipping local deletion",
				})
				resMu.Unlock()
				return nil
			}
		}
		if act.ItemType == models.ItemTypeFolder && statIsDir(st) {
			dirFD, openErr := unix.Openat(parentFD, baseName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if openErr != nil {
				return openErr
			}
			dirFile := os.NewFile(uintptr(dirFD), baseName)
			entries, rerr := dirFile.ReadDir(1)
			_ = dirFile.Close()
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
		if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
			return err
		}
		if e.Config.DeletePolicy == config.DeleteTrash {
			if _, err := moveToLocalTrashAt(parentFD, baseName, localPath, localDir, expectedDirID); err != nil {
				return err
			}
		} else if statIsDir(st) {
			if err := unlinkDirAt(parentFD, baseName); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else {
			if err := unlinkAt(parentFD, baseName); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	localDir, expectedDirID string,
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
	parentRel := path.Dir(act.RelPath)
	baseName := path.Base(act.RelPath)

	parentFD, parentSt, err := openVerifiedDirFD(localDir, expectedDirID, parentRel, true)
	if err != nil {
		return err
	}
	defer unix.Close(parentFD)

	if act.RemoteItem.ItemType == models.ItemTypeFolder {
		// Record pending_restore for all remote/baseline descendants BEFORE moving local aside.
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

		conflictRel := ""
		movedName := ""
		if st, statErr := lstatAt(parentFD, baseName); statErr == nil {
			if statIsSymlink(st) {
				return fmt.Errorf("refusing to move symlink %q during conflict", act.RelPath)
			}
			rec, conflictName, perr := preserveExistingAt(parentFD, baseName, parentRel, act.RelPath, statIsDir(st))
			if perr != nil {
				return fmt.Errorf("failed to move local item aside for conflict copy: %w", perr)
			}
			movedName = conflictName
			conflictRel = rec.ConflictCopy
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}

		if mkErr := unix.Mkdirat(parentFD, baseName, 0o755); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			if movedName != "" {
				_ = moveAtNoReplace(parentFD, movedName, baseName)
			}
			return mkErr
		}
		if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
			return err
		}
		dirFD, openErr := unix.Openat(parentFD, baseName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			return openErr
		}
		dirFile := os.NewFile(uintptr(dirFD), baseName)
		fi, statErr := dirFile.Stat()
		_ = dirFile.Close()
		if statErr != nil {
			return statErr
		}
		rec := buildSyncRecordFromStat(act.RelPath, models.ItemTypeFolder, act.RemoteItem, fi, "")
		if err := e.State.Upsert(rec); err != nil {
			return err
		}
		resMu.Lock()
		if conflictRel != "" {
			result.Conflicts = append(result.Conflicts, models.ConflictRecord{
				OriginalPath: act.RelPath,
				ConflictCopy: conflictRel,
			})
		}
		result.MkdirLocal = append(result.MkdirLocal, act.RelPath)
		resMu.Unlock()
		return nil
	}

	// Remote is a file (or Workspace export/link): enforce size limit and stage/verify the
	// download inside the verified parent FD BEFORE moving baseName aside so a failed download
	// never leaves the local path absent and publication never escapes the verified sync tree.
	if maxBytes != nil && act.RemoteItem.ItemType == models.ItemTypeFile && act.RemoteItem.Size > *maxBytes {
		resMu.Lock()
		result.Skipped = append(result.Skipped, models.ItemNote{
			RelPath: act.RelPath,
			Message: fmt.Sprintf("conflicting remote file exceeds max_file_size_mb (%d bytes)", act.RemoteItem.Size),
		})
		resMu.Unlock()
		return nil
	}

	tmpFile, tmpName, stagedSt, stagedSHA, err := stageDownloadToDirFD(ctx, e.Remote, *act.RemoteItem, parentFD, maxBytes)
	if err != nil {
		return err
	}

	if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
		_ = tmpFile.Close()
		_ = unlinkAt(parentFD, tmpName)
		return err
	}

	conflictRel := ""
	movedName := ""
	if st, statErr := lstatAt(parentFD, baseName); statErr == nil {
		if statIsSymlink(st) {
			_ = tmpFile.Close()
			_ = unlinkAt(parentFD, tmpName)
			return fmt.Errorf("refusing to move symlink %q during conflict", act.RelPath)
		}
		// Content-verified deduplication: if local is a regular file with the exact same
		// SHA-256 as the downloaded remote copy, record the shared baseline without creating
		// a duplicate .conflict-* copy.
		if statIsRegular(st) {
			if localSHA, shaErr := computeSHA256At(parentFD, baseName); shaErr == nil && localSHA == stagedSHA {
				_ = tmpFile.Close()
				_ = unlinkAt(parentFD, tmpName)
				existingFile, existingFI, openErr := openRegularAt(parentFD, baseName)
				if openErr == nil {
					_ = existingFile.Close()
					rec := buildSyncRecordFromStat(act.RelPath, act.RemoteItem.ItemType, act.RemoteItem, existingFI, localSHA)
					return e.State.Upsert(rec)
				}
			}
		}
		rec, conflictName, perr := preserveExistingAt(parentFD, baseName, parentRel, act.RelPath, statIsDir(st))
		if perr != nil {
			_ = tmpFile.Close()
			_ = unlinkAt(parentFD, tmpName)
			return fmt.Errorf("failed to move local item aside for conflict copy: %w", perr)
		}
		movedName = conflictName
		conflictRel = rec.ConflictCopy
	} else if !errors.Is(statErr, os.ErrNotExist) {
		_ = tmpFile.Close()
		_ = unlinkAt(parentFD, tmpName)
		return statErr
	}

	_ = tmpFile.Close()
	if err := moveAtNoReplace(parentFD, tmpName, baseName); err != nil {
		_ = unlinkAt(parentFD, tmpName)
		if movedName != "" {
			_ = moveAtNoReplace(parentFD, movedName, baseName)
		}
		return err
	}

	rec := buildSyncRecordFromStat(act.RelPath, act.RemoteItem.ItemType, act.RemoteItem, stagedSt, stagedSHA)
	if err := e.State.Upsert(rec); err != nil {
		return err
	}
	resMu.Lock()
	if conflictRel != "" {
		result.Conflicts = append(result.Conflicts, models.ConflictRecord{
			OriginalPath: act.RelPath,
			ConflictCopy: conflictRel,
		})
	}
	result.Downloaded = append(result.Downloaded, act.RelPath)
	resMu.Unlock()
	return nil
}
