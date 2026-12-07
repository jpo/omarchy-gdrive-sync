package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/planner"
)

// FileDownloadBackend is an optional extension allowing remote adapters to stream downloaded
// bytes directly into an already-opened, directory-FD-pinned staging file without resolving
// local filesystem paths.
type FileDownloadBackend interface {
	DownloadToFile(ctx context.Context, remote models.RemoteItem, dst *os.File, maxBytes *int64) error
}

var errUploadExceedsMaxSize = errors.New("local upload exceeds max_file_size_mb")

func isSafeSingleName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func statFSIdentity(st *unix.Stat_t) string {
	if st == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func statIsDir(st unix.Stat_t) bool     { return (st.Mode & unix.S_IFMT) == unix.S_IFDIR }
func statIsRegular(st unix.Stat_t) bool { return (st.Mode & unix.S_IFMT) == unix.S_IFREG }
func statIsSymlink(st unix.Stat_t) bool { return (st.Mode & unix.S_IFMT) == unix.S_IFLNK }

func openVerifiedRootFD(localDir, expectedDirID string) (int, unix.Stat_t, error) {
	fd, err := unix.Open(localDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if expectedDirID != "" {
			return -1, unix.Stat_t{}, fmt.Errorf("%w: local sync root %q became inaccessible during sync: %v", errRootIdentityChanged, localDir, err)
		}
		return -1, unix.Stat_t{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		if expectedDirID != "" {
			return -1, unix.Stat_t{}, fmt.Errorf("%w: cannot stat pinned sync root %q: %v", errRootIdentityChanged, localDir, err)
		}
		return -1, unix.Stat_t{}, err
	}
	if expectedDirID != "" {
		if curID := statFSIdentity(&st); curID == "" || curID != expectedDirID {
			_ = unix.Close(fd)
			return -1, unix.Stat_t{}, fmt.Errorf(
				"%w: local sync root %q filesystem identity changed mid-sync (%s -> %s); aborting",
				errRootIdentityChanged, localDir, expectedDirID, curID,
			)
		}
	}
	return fd, st, nil
}

// openVerifiedDirFD opens relDir beneath localDir by descending one path component at a time
// from a verified root directory descriptor using O_DIRECTORY|O_NOFOLLOW. When createMissing
// is true, missing intermediate directories are created strictly beneath the pinned parent FD.
func openVerifiedDirFD(localDir, expectedDirID, relDir string, createMissing bool) (int, unix.Stat_t, error) {
	curFD, curSt, err := openVerifiedRootFD(localDir, expectedDirID)
	if err != nil {
		return -1, unix.Stat_t{}, err
	}
	if relDir == "" || relDir == "." || relDir == "/" {
		return curFD, curSt, nil
	}
	if !isSafeRelPath(relDir) {
		_ = unix.Close(curFD)
		return -1, unix.Stat_t{}, fmt.Errorf("unsafe relative directory %q rejected", relDir)
	}

	curRel := ""
	for _, seg := range strings.Split(relDir, "/") {
		if curRel == "" {
			curRel = seg
		} else {
			curRel += "/" + seg
		}
		nextFD, openErr := unix.Openat(curFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(openErr, unix.ENOENT) && createMissing {
			if mkErr := unix.Mkdirat(curFD, seg, 0o755); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(curFD)
				return -1, unix.Stat_t{}, mkErr
			}
			nextFD, openErr = unix.Openat(curFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if openErr != nil {
			_ = unix.Close(curFD)
			if errors.Is(openErr, unix.ELOOP) {
				return -1, unix.Stat_t{}, fmt.Errorf("refusing to traverse symlink %q inside local_dir", curRel)
			}
			if errors.Is(openErr, unix.ENOTDIR) {
				return -1, unix.Stat_t{}, fmt.Errorf("path component %q is not a directory", curRel)
			}
			return -1, unix.Stat_t{}, openErr
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}

	if err := unix.Fstat(curFD, &curSt); err != nil {
		_ = unix.Close(curFD)
		return -1, unix.Stat_t{}, err
	}
	return curFD, curSt, nil
}

// verifyPinnedDirFD re-validates that localDir still matches expectedDirID and that relDir
// still traverses only non-symlink directories to the exact same directory inode as pinnedSt.
func verifyPinnedDirFD(localDir, expectedDirID, relDir string, pinnedSt unix.Stat_t) error {
	checkFD, checkSt, err := openVerifiedDirFD(localDir, expectedDirID, relDir, false)
	if err != nil {
		return err
	}
	_ = unix.Close(checkFD)
	if checkSt.Dev != pinnedSt.Dev || checkSt.Ino != pinnedSt.Ino {
		return fmt.Errorf("parent directory %q changed during sync; aborting publication", relDir)
	}
	return nil
}

func lstatAt(dirFD int, name string) (unix.Stat_t, error) {
	if !isSafeSingleName(name) {
		return unix.Stat_t{}, fmt.Errorf("unsafe filename %q rejected", name)
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return unix.Stat_t{}, err
	}
	return st, nil
}

func openRegularAt(dirFD int, name string) (*os.File, os.FileInfo, error) {
	if !isSafeSingleName(name) {
		return nil, nil, fmt.Errorf("unsafe filename %q rejected", name)
	}
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("path %q is not a regular file", name)
	}
	return f, fi, nil
}

func computeSHA256At(dirFD int, name string) (string, error) {
	f, _, err := openRegularAt(dirFD, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func createTempFileAt(dirFD int, prefix string) (*os.File, string, error) {
	name := prefix + uuid.New().String()
	if !isSafeSingleName(name) {
		return nil, "", fmt.Errorf("unsafe temp filename %q", name)
	}
	fd, err := unix.Openat(dirFD, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return nil, "", err
	}
	return os.NewFile(uintptr(fd), name), name, nil
}

func moveBetweenDirFDsNoReplace(srcDirFD int, srcName string, dstDirFD int, dstName string) error {
	if !isSafeSingleName(srcName) || !isSafeSingleName(dstName) {
		return fmt.Errorf("unsafe rename names %q -> %q", srcName, dstName)
	}
	err := unix.Renameat2(srcDirFD, srcName, dstDirFD, dstName, unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	if err := unix.Linkat(srcDirFD, srcName, dstDirFD, dstName, 0); err != nil {
		return err
	}
	return unix.Unlinkat(srcDirFD, srcName, 0)
}

func moveAtNoReplace(dirFD int, srcName, dstName string) error {
	return moveBetweenDirFDsNoReplace(dirFD, srcName, dirFD, dstName)
}

// moveToLocalTrashAt moves baseName strictly out of the verified parentFD into FreeDesktop Trash
// (or a verified .gdrive-sync-trash/<timestamp> directory beneath localDir) using FD-rooted
// RENAME_NOREPLACE so a concurrent symlink swap on parent directories cannot escape localDir.
func moveToLocalTrashAt(parentFD int, baseName, targetPath, localDir, expectedDirID string) (string, error) {
	const maxTrashCollisionAttempts = 1000
	if !isSafeSingleName(baseName) {
		return "", fmt.Errorf("unsafe filename %q rejected", baseName)
	}
	st, err := lstatAt(parentFD, baseName)
	if err != nil {
		return "", err
	}
	if !statIsDir(st) && !statIsRegular(st) {
		return "", fmt.Errorf("refusing to trash symlink or special file %q", baseName)
	}
	isFile := !statIsDir(st)

	xdgData := os.Getenv("XDG_DATA_HOME")
	if xdgData == "" {
		home, _ := os.UserHomeDir()
		xdgData = filepath.Join(home, ".local", "share")
	}
	trashFiles := filepath.Join(xdgData, "Trash", "files")
	trashInfo := filepath.Join(xdgData, "Trash", "info")

	if os.MkdirAll(trashFiles, 0o755) == nil && os.MkdirAll(trashInfo, 0o755) == nil {
		if trashFD, openErr := unix.Open(trashFiles, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); openErr == nil {
			defer unix.Close(trashFD)
			cleanBase := truncateTrashName(baseName, isFile, 200)
			candidate := cleanBase
			foundSlot := false
			for counter := 1; counter <= maxTrashCollisionAttempts; counter++ {
				_, e1 := lstatAt(trashFD, candidate)
				_, e2 := os.Lstat(filepath.Join(trashInfo, candidate+".trashinfo"))
				if errors.Is(e1, os.ErrNotExist) && errors.Is(e2, os.ErrNotExist) {
					foundSlot = true
					break
				}
				if (e1 != nil && !errors.Is(e1, os.ErrNotExist)) || (e2 != nil && !errors.Is(e2, os.ErrNotExist)) {
					break
				}
				if isFile {
					stem, ext := splitStemExt(cleanBase)
					candidate = fmt.Sprintf("%s.%d%s", stem, counter, ext)
				} else {
					candidate = fmt.Sprintf("%s.%d", cleanBase, counter)
				}
			}
			if foundSlot {
				dest := filepath.Join(trashFiles, candidate)
				infoPath := filepath.Join(trashInfo, candidate+".trashinfo")
				absPath, _ := filepath.Abs(targetPath)
				deletionDate := time.Now().Format("2006-01-02T15:04:05")
				infoContent := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n", encodeTrashPath(absPath), deletionDate)
				if f, ferr := os.OpenFile(infoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); ferr == nil {
					_, writeErr := f.WriteString(infoContent)
					closeErr := f.Close()
					if writeErr == nil && closeErr == nil && moveBetweenDirFDsNoReplace(parentFD, baseName, trashFD, candidate) == nil {
						return dest, nil
					}
					_ = os.Remove(infoPath)
				}
			}
		}
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	fallbackRel := path.Join(".gdrive-sync-trash", stamp)
	fallbackFD, _, fbErr := openVerifiedDirFD(localDir, expectedDirID, fallbackRel, true)
	if fbErr != nil {
		return "", fbErr
	}
	defer unix.Close(fallbackFD)

	fallbackDir := filepath.Join(localDir, ".gdrive-sync-trash", stamp)
	cleanBase := truncateTrashName(baseName, isFile, 200)
	candidate := cleanBase
	for counter := 1; counter <= maxTrashCollisionAttempts; counter++ {
		_, lerr := lstatAt(fallbackFD, candidate)
		if errors.Is(lerr, os.ErrNotExist) {
			if err := moveBetweenDirFDsNoReplace(parentFD, baseName, fallbackFD, candidate); err != nil {
				return "", err
			}
			return filepath.Join(fallbackDir, candidate), nil
		}
		if lerr != nil {
			return "", lerr
		}
		if isFile {
			stem, ext := splitStemExt(cleanBase)
			candidate = fmt.Sprintf("%s.%d%s", stem, counter, ext)
		} else {
			candidate = fmt.Sprintf("%s.%d", cleanBase, counter)
		}
	}
	fallbackName := truncateTrashName(cleanBase, isFile, 160) + "-" + uuid.New().String()
	if err := moveBetweenDirFDsNoReplace(parentFD, baseName, fallbackFD, fallbackName); err != nil {
		return "", err
	}
	return filepath.Join(fallbackDir, fallbackName), nil
}

func renameAtReplace(dirFD int, srcName, dstName string) error {
	if !isSafeSingleName(srcName) || !isSafeSingleName(dstName) {
		return fmt.Errorf("unsafe rename names %q -> %q", srcName, dstName)
	}
	return unix.Renameat(dirFD, srcName, dirFD, dstName)
}

func unlinkAt(dirFD int, name string) error {
	if !isSafeSingleName(name) {
		return fmt.Errorf("unsafe unlink name %q", name)
	}
	return unix.Unlinkat(dirFD, name, 0)
}

func unlinkDirAt(dirFD int, name string) error {
	if !isSafeSingleName(name) {
		return fmt.Errorf("unsafe rmdir name %q", name)
	}
	return unix.Unlinkat(dirFD, name, unix.AT_REMOVEDIR)
}

func setMtimeAt(dirFD int, name string, mtime float64) error {
	if mtime <= 0 {
		return nil
	}
	if !isSafeSingleName(name) {
		return fmt.Errorf("unsafe filename %q", name)
	}
	ns := int64(mtime * 1e9)
	ts := []unix.Timespec{unix.NsecToTimespec(ns), unix.NsecToTimespec(ns)}
	return unix.UtimesNanoAt(dirFD, name, ts, unix.AT_SYMLINK_NOFOLLOW)
}

func conflictRelPath(parentRel, conflictName string) string {
	if parentRel == "" || parentRel == "." || parentRel == "/" {
		return conflictName
	}
	return path.Join(parentRel, conflictName)
}

func conflictHostStamp() (string, string) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "linux"
	} else {
		host = strings.SplitN(host, ".", 2)[0]
	}
	host = truncateTrashName(host, false, 32)
	stamp := time.Now().UTC().Format("20060102-150405")
	return host, stamp
}

func makeConflictNameAt(dirFD int, baseName string, isDir bool) string {
	const maxConflictAttempts = 1000
	host, stamp := conflictHostStamp()
	suffix := fmt.Sprintf(".conflict-%s-%s", host, stamp)

	if isDir {
		maxStem := 240 - len(suffix)
		if maxStem < 16 {
			maxStem = 16
		}
		trimmedBase := truncateTrashName(baseName, false, maxStem)
		base := trimmedBase + suffix
		candidate := base
		for idx := 1; idx <= maxConflictAttempts; idx++ {
			_, lerr := lstatAt(dirFD, candidate)
			if errors.Is(lerr, os.ErrNotExist) {
				return candidate
			}
			if lerr != nil {
				break
			}
			candidate = fmt.Sprintf("%s-%d", base, idx)
		}
		return truncateTrashName(baseName, false, 160) + "-conflict-" + uuid.New().String()
	}

	stem, ext := splitStemExt(baseName)
	if len(ext) > 32 {
		stem = baseName
		ext = ""
	}
	maxStem := 240 - len(suffix) - len(ext)
	if maxStem < 16 {
		maxStem = 16
	}
	trimmedStem := truncateTrashName(stem, false, maxStem)
	base := trimmedStem + suffix
	candidate := base + ext
	for idx := 1; idx <= maxConflictAttempts; idx++ {
		_, lerr := lstatAt(dirFD, candidate)
		if errors.Is(lerr, os.ErrNotExist) {
			return candidate
		}
		if lerr != nil {
			break
		}
		candidate = fmt.Sprintf("%s-%d%s", base, idx, ext)
	}
	return truncateTrashName(stem, false, 140) + "-conflict-" + uuid.New().String() + ext
}

func preserveExistingAt(dirFD int, baseName, parentRel, relPath string, isDir bool) (*models.ConflictRecord, string, error) {
	conflictName := makeConflictNameAt(dirFD, baseName, isDir)
	err := moveAtNoReplace(dirFD, baseName, conflictName)
	if errors.Is(err, os.ErrExist) {
		if isDir {
			conflictName = truncateTrashName(baseName, false, 160) + "-conflict-" + uuid.New().String()
		} else {
			stem, ext := splitStemExt(baseName)
			if len(ext) > 32 {
				stem = baseName
				ext = ""
			}
			conflictName = truncateTrashName(stem, false, 140) + "-conflict-" + uuid.New().String() + ext
		}
		err = moveAtNoReplace(dirFD, baseName, conflictName)
	}
	if err != nil {
		return nil, "", err
	}
	return &models.ConflictRecord{
		OriginalPath: relPath,
		ConflictCopy: conflictRelPath(parentRel, conflictName),
	}, conflictName, nil
}

// stageDownloadToDirFD downloads remote into a temporary file created strictly inside dirFD.
// Backends implementing FileDownloadBackend stream straight into the pinned file descriptor;
// legacy RemoteDriveBackend implementations download into an isolated 0700 temp directory first
// and are then copied into the pinned temp file so absolute path traversal never touches local_dir.
func stageDownloadToDirFD(
	ctx context.Context,
	remoteBackend RemoteDriveBackend,
	remote models.RemoteItem,
	dirFD int,
	maxBytes *int64,
) (tmpFile *os.File, tmpName string, stagedSt os.FileInfo, stagedSHA string, err error) {
	tmpFile, tmpName, err = createTempFileAt(dirFD, ".gdrive-sync-tmp-")
	if err != nil {
		return nil, "", nil, "", err
	}
	cleanup := func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		_ = unlinkAt(dirFD, tmpName)
	}

	if fb, ok := remoteBackend.(FileDownloadBackend); ok {
		if err = fb.DownloadToFile(ctx, remote, tmpFile, maxBytes); err != nil {
			cleanup()
			return nil, "", nil, "", err
		}
	} else {
		stageDir, mkErr := os.MkdirTemp("", "gdrive-sync-dl-*")
		if mkErr != nil {
			cleanup()
			return nil, "", nil, "", mkErr
		}
		if chErr := os.Chmod(stageDir, 0o700); chErr != nil {
			_ = os.RemoveAll(stageDir)
			cleanup()
			return nil, "", nil, "", chErr
		}
		defer os.RemoveAll(stageDir)

		stagePath := filepath.Join(stageDir, "payload")
		if err = remoteBackend.DownloadFile(ctx, remote, stagePath, maxBytes); err != nil {
			cleanup()
			return nil, "", nil, "", err
		}
		src, _, openErr := openRegularNoFollow(stagePath)
		if openErr != nil {
			cleanup()
			return nil, "", nil, "", openErr
		}
		var reader io.Reader = src
		if maxBytes != nil && *maxBytes > 0 {
			reader = io.LimitReader(src, *maxBytes+1)
		}
		written, copyErr := io.Copy(tmpFile, reader)
		_ = src.Close()
		if copyErr != nil {
			cleanup()
			return nil, "", nil, "", copyErr
		}
		if maxBytes != nil && *maxBytes > 0 && written > *maxBytes {
			cleanup()
			return nil, "", nil, "", fmt.Errorf("remote download exceeded max_file_size_mb limit (%d bytes)", *maxBytes)
		}
		if err = tmpFile.Sync(); err != nil {
			cleanup()
			return nil, "", nil, "", err
		}
	}

	if _, err = tmpFile.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, "", nil, "", err
	}
	h := sha256.New()
	if _, err = io.Copy(h, tmpFile); err != nil {
		cleanup()
		return nil, "", nil, "", err
	}
	stagedSHA = hex.EncodeToString(h.Sum(nil))

	if remote.Mtime > 0 {
		_ = setMtimeAt(dirFD, tmpName, remote.Mtime)
	}
	stagedSt, err = tmpFile.Stat()
	if err != nil {
		cleanup()
		return nil, "", nil, "", err
	}
	return tmpFile, tmpName, stagedSt, stagedSHA, nil
}

// commitDownloadedFileAt atomically places a staged temp file at baseName inside dirFD while
// keeping all stat, checksum, permission, conflict-preservation, and rename operations strictly
// rooted at dirFD.
func commitDownloadedFileAt(
	dirFD int,
	tmpFile *os.File,
	tmpName, baseName, parentRel, relPath string,
	expectedLocal *models.LocalItem,
	expectedSHA string,
) (*models.ConflictRecord, error) {
	closeTmp := func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
			tmpFile = nil
		}
	}
	defer closeTmp()

	placeNoClobberPreservingExisting := func() (*models.ConflictRecord, error) {
		closeTmp()
		if err := moveAtNoReplace(dirFD, tmpName, baseName); !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		st, err := lstatAt(dirFD, baseName)
		if err != nil {
			return nil, err
		}
		if !statIsDir(st) && !statIsRegular(st) {
			return nil, fmt.Errorf("refusing to replace a symlink or special file %q", relPath)
		}
		rec, conflictName, err := preserveExistingAt(dirFD, baseName, parentRel, relPath, statIsDir(st))
		if err != nil {
			return nil, err
		}
		if err := moveAtNoReplace(dirFD, tmpName, baseName); err != nil {
			_ = moveAtNoReplace(dirFD, conflictName, baseName)
			return nil, err
		}
		return rec, nil
	}

	if expectedLocal == nil {
		return placeNoClobberPreservingExisting()
	}

	// File existed at scan time: re-verify immediately via dirFD before replacing so an edit
	// during transfer is preserved, and preserve existing regular-file permission bits on
	// in-place replacement via fchmod on the open temp FD.
	var conflictRec *models.ConflictRecord
	var conflictName string
	var existingPerm fs.FileMode
	var hasExistingPerm bool

	st, statErr := lstatAt(dirFD, baseName)
	if errors.Is(statErr, os.ErrNotExist) {
		return placeNoClobberPreservingExisting()
	}
	if statErr != nil {
		return nil, statErr
	}
	if !statIsDir(st) && !statIsRegular(st) {
		return nil, fmt.Errorf("refusing to replace symlink or special file %q", relPath)
	}
	if statIsDir(st) {
		var perr error
		conflictRec, conflictName, perr = preserveExistingAt(dirFD, baseName, parentRel, relPath, true)
		if perr != nil {
			return nil, perr
		}
	} else {
		existingFile, fi, openErr := openRegularAt(dirFD, baseName)
		if openErr != nil {
			return nil, fmt.Errorf("cannot verify local file before overwriting %q: %w", relPath, openErr)
		}
		existingPerm = fi.Mode().Perm()
		hasExistingPerm = true
		curMtime := float64(fi.ModTime().UnixNano()) / 1e9
		changed := fi.Size() != expectedLocal.Size || math.Abs(curMtime-expectedLocal.Mtime) > planner.LocalMtimeToleranceSeconds
		if !changed && expectedSHA != "" {
			h := sha256.New()
			_, copyErr := io.Copy(h, existingFile)
			if copyErr != nil {
				_ = existingFile.Close()
				return nil, fmt.Errorf("cannot verify local file checksum before overwriting %q: %w", relPath, copyErr)
			}
			if hex.EncodeToString(h.Sum(nil)) != expectedSHA {
				changed = true
			}
		}
		_ = existingFile.Close()

		if changed {
			var perr error
			conflictRec, conflictName, perr = preserveExistingAt(dirFD, baseName, parentRel, relPath, false)
			if perr != nil {
				return nil, perr
			}
			hasExistingPerm = false
		}
	}

	if hasExistingPerm && tmpFile != nil {
		if err := tmpFile.Chmod(existingPerm); err != nil {
			return nil, fmt.Errorf("failed to preserve permissions on %q: %w", relPath, err)
		}
	}
	closeTmp()

	if conflictRec != nil {
		if err := moveAtNoReplace(dirFD, tmpName, baseName); err != nil {
			_ = moveAtNoReplace(dirFD, conflictName, baseName)
			return nil, err
		}
		return conflictRec, nil
	}
	if err := renameAtReplace(dirFD, tmpName, baseName); err != nil {
		return nil, err
	}
	return nil, nil
}

// stageUploadSnapshot opens relPath through a root FD verified against expectedDirID and copies
// + SHA-256 hashes the exact bytes into a private 0600 temp snapshot so a concurrent root swap or
// path replacement can never cause an unrelated file to be uploaded to Google Drive.
func stageUploadSnapshot(localDir, relPath, expectedDirID string, maxBytes *int64) (snapPath string, stBefore os.FileInfo, shaHex string, err error) {
	root, err := os.OpenRoot(localDir)
	if err != nil {
		return "", nil, "", err
	}
	defer root.Close()

	if expectedDirID != "" {
		rootInfo, statErr := root.Stat(".")
		if statErr != nil {
			return "", nil, "", fmt.Errorf("%w: cannot stat pinned sync root %q: %v", errRootIdentityChanged, localDir, statErr)
		}
		if curID := dirFSIdentity(rootInfo); curID == "" || curID != expectedDirID {
			return "", nil, "", fmt.Errorf(
				"%w: local sync root %q filesystem identity changed mid-sync (%s -> %s); aborting upload",
				errRootIdentityChanged, localDir, expectedDirID, curID,
			)
		}
	}

	relOS := filepath.FromSlash(relPath)
	stLstat, err := root.Lstat(relOS)
	if err != nil {
		return "", nil, "", err
	}
	if !stLstat.Mode().IsRegular() {
		return "", nil, "", fmt.Errorf("refusing to upload non-regular file %q", relPath)
	}
	if maxBytes != nil && stLstat.Size() > *maxBytes {
		return "", stLstat, "", errUploadExceedsMaxSize
	}

	src, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", nil, "", err
	}
	defer src.Close()

	stBefore, err = src.Stat()
	if err != nil {
		return "", nil, "", err
	}
	if !stBefore.Mode().IsRegular() || !os.SameFile(stLstat, stBefore) {
		return "", nil, "", fmt.Errorf("upload source %q changed during open", relPath)
	}
	if maxBytes != nil && stBefore.Size() > *maxBytes {
		return "", stBefore, "", errUploadExceedsMaxSize
	}

	snap, err := os.CreateTemp("", "gdrive-sync-upload-*")
	if err != nil {
		return "", nil, "", err
	}
	snapPath = snap.Name()
	cleanup := func() {
		_ = snap.Close()
		_ = os.Remove(snapPath)
	}
	if err := snap.Chmod(0o600); err != nil {
		cleanup()
		return "", nil, "", err
	}

	h := sha256.New()
	var reader io.Reader = src
	if maxBytes != nil {
		reader = io.LimitReader(src, *maxBytes+1)
	}
	written, copyErr := io.Copy(io.MultiWriter(snap, h), reader)
	if copyErr != nil {
		cleanup()
		return "", nil, "", copyErr
	}
	if maxBytes != nil && written > *maxBytes {
		cleanup()
		return "", stBefore, "", errUploadExceedsMaxSize
	}
	stAfter, err := src.Stat()
	if err != nil {
		cleanup()
		return "", nil, "", err
	}
	if written != stBefore.Size() || stAfter.Size() != written || !stBefore.ModTime().Equal(stAfter.ModTime()) {
		cleanup()
		return "", nil, "", fmt.Errorf("upload source %q changed during snapshot", relPath)
	}
	if err := snap.Close(); err != nil {
		_ = os.Remove(snapPath)
		return "", nil, "", err
	}
	if !stBefore.ModTime().IsZero() {
		mt := stBefore.ModTime()
		_ = os.Chtimes(snapPath, mt, mt)
	}
	return snapPath, stBefore, hex.EncodeToString(h.Sum(nil)), nil
}
