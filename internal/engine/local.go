package engine

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/ignore"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

func openRegularNoFollow(filePath string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("path %q is not a regular file", filePath)
	}
	return f, fi, nil
}

// isSafeRelPath validates that relPath is a clean relative POSIX path with no traversal or control chars.
func isSafeRelPath(relPath string) bool {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return false
	}
	if strings.ContainsAny(relPath, "\\\x00") {
		return false
	}
	for _, r := range relPath {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func safeResolveLocalPath(localDir, relPath string) (string, error) {
	if !isSafeRelPath(relPath) {
		return "", fmt.Errorf("unsafe relative path %q rejected", relPath)
	}
	cleanRoot := filepath.Clean(localDir)
	target := filepath.Join(cleanRoot, filepath.FromSlash(relPath))
	rel, err := filepath.Rel(cleanRoot, target)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %q under %q: %w", relPath, localDir, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path traversal rejected for %q", relPath)
	}
	return target, nil
}

func checkNoSymlinkComponents(localDir, relPath string) error {
	if !isSafeRelPath(relPath) {
		return fmt.Errorf("unsafe relative path %q rejected", relPath)
	}
	root, err := os.OpenRoot(canonicalDirPath(localDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()

	cur := ""
	for _, seg := range strings.Split(relPath, "/") {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("refusing unsafe path %q: %w", relPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to follow symlink component %q inside local_dir", cur)
		}
	}
	return nil
}

func mkdirAllUnderRoot(localDir, relDir string) error {
	if relDir == "" || relDir == "." {
		return nil
	}
	if !isSafeRelPath(relDir) {
		return fmt.Errorf("unsafe relative directory %q rejected", relDir)
	}
	root, err := os.OpenRoot(canonicalDirPath(localDir))
	if err != nil {
		return err
	}
	defer root.Close()

	cur := ""
	for _, seg := range strings.Split(relDir, "/") {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		info, err := root.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to traverse symlink %q inside local_dir", cur)
			}
			if !info.IsDir() {
				return fmt.Errorf("path component %q is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// ComputeSHA256 computes the hex SHA-256 digest of a regular file without following symlinks.
func ComputeSHA256(filePath string) (string, error) {
	f, _, err := openRegularNoFollow(filePath)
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

// ComputeMD5 computes the hex MD5 digest of a regular file without following symlinks.
func ComputeMD5(filePath string) (string, error) {
	f, _, err := openRegularNoFollow(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ScanLocalTree walks localDir and returns filtered LocalItem snapshots.
func ScanLocalTree(localDir string, pathFilter *ignore.PathFilter) (map[string]models.LocalItem, error) {
	items, _, err := scanLocalTreeWithSymlinks(localDir, pathFilter)
	return items, err
}

func scanLocalTreeWithSymlinks(localDir string, pathFilter *ignore.PathFilter) (map[string]models.LocalItem, map[string]struct{}, error) {
	items := make(map[string]models.LocalItem)
	skippedSymlinks := make(map[string]struct{})
	info, err := os.Stat(localDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return items, skippedSymlinks, nil
		}
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("local sync root %q is not a directory", localDir)
	}

	walkRoot := localDir
	if resolved, err := filepath.EvalSymlinks(localDir); err == nil {
		walkRoot = resolved
	}

	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			if p != walkRoot {
				if relOS, rerr := filepath.Rel(walkRoot, p); rerr == nil {
					rel := filepath.ToSlash(relOS)
					if !pathFilter.ShouldSync(rel, true) && !pathFilter.ShouldSync(rel, false) {
						if d != nil && d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
			}
			return fmt.Errorf("failed to scan local path %s: %w", p, walkErr)
		}
		if p == walkRoot {
			return nil
		}
		relOS, err := filepath.Rel(walkRoot, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if !d.IsDir() && !d.Type().IsRegular() {
			if pathFilter.ShouldSync(rel, false) || pathFilter.ShouldSync(rel, true) {
				skippedSymlinks[rel] = struct{}{}
			}
			return nil
		}
		if d.IsDir() {
			if !pathFilter.ShouldSync(rel, true) {
				return filepath.SkipDir
			}
			st, err := os.Stat(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			items[rel] = models.LocalItem{
				RelPath:  rel,
				ItemType: models.ItemTypeFolder,
				AbsPath:  filepath.Join(localDir, relOS),
				Size:     0,
				Mtime:    float64(st.ModTime().UnixNano()) / 1e9,
			}
			return nil
		}
		if !pathFilter.ShouldSync(rel, false) {
			return nil
		}
		st, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		items[rel] = models.LocalItem{
			RelPath:  rel,
			ItemType: models.ItemTypeFile,
			AbsPath:  filepath.Join(localDir, relOS),
			Size:     st.Size(),
			Mtime:    float64(st.ModTime().UnixNano()) / 1e9,
		}
		return nil
	})
	return items, skippedSymlinks, err
}

func recordSkippedBaselineSymlinks(baseline map[string]state.SyncRecord, skippedSymlinks map[string]struct{}, result *models.SyncResult) {
	if len(skippedSymlinks) == 0 || len(baseline) == 0 || result == nil {
		return
	}
	var shadowed []string
	for sym := range skippedSymlinks {
		if _, ok := baseline[sym]; ok {
			shadowed = append(shadowed, sym)
			continue
		}
		prefix := sym + "/"
		for rel := range baseline {
			if strings.HasPrefix(rel, prefix) {
				shadowed = append(shadowed, sym)
				break
			}
		}
	}
	sort.Strings(shadowed)
	for _, sym := range shadowed {
		result.Skipped = append(result.Skipped, models.ItemNote{
			RelPath: sym,
			Message: "local path is a symlink or special file; skipping sync for this path and its descendants",
		})
	}
}

func splitStemExt(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	if ext == name || ext == "" {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

func encodeTrashPath(absPath string) string {
	parts := strings.Split(absPath, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func movePath(src, dst string) error {
	err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	if err := os.Link(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

func truncateTrashName(baseName string, isFile bool, maxBytes int) string {
	if len(baseName) <= maxBytes {
		return baseName
	}
	trimUTF8 := func(s string, limit int) string {
		if limit <= 0 {
			return ""
		}
		if len(s) <= limit {
			return s
		}
		n := 0
		for _, r := range s {
			rl := utf8.RuneLen(r)
			if n+rl > limit {
				break
			}
			n += rl
		}
		return s[:n]
	}
	if isFile {
		stem, ext := splitStemExt(baseName)
		if ext != "" && len(ext) <= 32 && maxBytes > len(ext)+8 {
			return trimUTF8(stem, maxBytes-len(ext)) + ext
		}
	}
	return trimUTF8(baseName, maxBytes)
}

// MoveToLocalTrash moves a local file or directory to FreeDesktop Trash (or .gdrive-sync-trash/ fallback).
func MoveToLocalTrash(targetPath, localDir string) (string, error) {
	const maxTrashCollisionAttempts = 1000
	xdgData := os.Getenv("XDG_DATA_HOME")
	if xdgData == "" {
		home, _ := os.UserHomeDir()
		xdgData = filepath.Join(home, ".local", "share")
	}
	trashFiles := filepath.Join(xdgData, "Trash", "files")
	trashInfo := filepath.Join(xdgData, "Trash", "info")

	if err := os.MkdirAll(trashFiles, 0o755); err == nil {
		if err2 := os.MkdirAll(trashInfo, 0o755); err2 == nil {
			info, statErr := os.Lstat(targetPath)
			isFile := statErr == nil && !info.IsDir()
			baseName := truncateTrashName(filepath.Base(targetPath), isFile, 200)
			candidate := baseName
			foundSlot := false
			for counter := 1; counter <= maxTrashCollisionAttempts; counter++ {
				_, e1 := os.Lstat(filepath.Join(trashFiles, candidate))
				_, e2 := os.Lstat(filepath.Join(trashInfo, candidate+".trashinfo"))
				if errors.Is(e1, os.ErrNotExist) && errors.Is(e2, os.ErrNotExist) {
					foundSlot = true
					break
				}
				if (e1 != nil && !errors.Is(e1, os.ErrNotExist)) || (e2 != nil && !errors.Is(e2, os.ErrNotExist)) {
					break
				}
				if isFile {
					stem, ext := splitStemExt(baseName)
					candidate = fmt.Sprintf("%s.%d%s", stem, counter, ext)
				} else {
					candidate = fmt.Sprintf("%s.%d", baseName, counter)
				}
			}
			if foundSlot {
				dest := filepath.Join(trashFiles, candidate)
				infoPath := filepath.Join(trashInfo, candidate+".trashinfo")
				absPath, _ := filepath.Abs(targetPath)
				deletionDate := time.Now().Format("2006-01-02T15:04:05")
				infoContent := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n", encodeTrashPath(absPath), deletionDate)
				if f, err := os.OpenFile(infoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
					_, writeErr := f.WriteString(infoContent)
					closeErr := f.Close()
					if writeErr == nil && closeErr == nil && movePath(targetPath, dest) == nil {
						return dest, nil
					}
					_ = os.Remove(infoPath)
				}
			}
		}
	}

	slog.Warn("FreeDesktop trash failed; falling back to .gdrive-sync-trash", "path", targetPath)
	fallbackDir := filepath.Join(localDir, ".gdrive-sync-trash", time.Now().UTC().Format("20060102-150405"))
	if err := mkdirAllUnderRoot(localDir, filepath.Join(".gdrive-sync-trash", filepath.Base(fallbackDir))); err != nil {
		return "", err
	}
	info, statErr := os.Lstat(targetPath)
	isFile := statErr == nil && !info.IsDir()
	baseName := truncateTrashName(filepath.Base(targetPath), isFile, 200)
	candidate := baseName
	for counter := 1; counter <= maxTrashCollisionAttempts; counter++ {
		dest := filepath.Join(fallbackDir, candidate)
		_, lerr := os.Lstat(dest)
		if errors.Is(lerr, os.ErrNotExist) {
			if err := movePath(targetPath, dest); err != nil {
				return "", err
			}
			return dest, nil
		}
		if lerr != nil {
			return "", lerr
		}
		if isFile {
			stem, ext := splitStemExt(baseName)
			candidate = fmt.Sprintf("%s.%d%s", stem, counter, ext)
		} else {
			candidate = fmt.Sprintf("%s.%d", baseName, counter)
		}
	}
	dest := filepath.Join(fallbackDir, truncateTrashName(baseName, isFile, 160)+"-"+uuid.New().String())
	if err := movePath(targetPath, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// MakeConflictPath generates a unique non-colliding conflict copy path beside localPath.
func MakeConflictPath(localPath string) string {
	const maxConflictAttempts = 1000
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "linux"
	} else {
		host = strings.SplitN(host, ".", 2)[0]
	}
	host = truncateTrashName(host, false, 32)
	stamp := time.Now().UTC().Format("20060102-150405")
	suffix := fmt.Sprintf(".conflict-%s-%s", host, stamp)
	parent := filepath.Dir(localPath)
	baseName := filepath.Base(localPath)

	info, statErr := os.Lstat(localPath)
	if statErr == nil && info.IsDir() {
		maxStem := 240 - len(suffix)
		if maxStem < 16 {
			maxStem = 16
		}
		trimmedBase := truncateTrashName(baseName, false, maxStem)
		base := trimmedBase + suffix
		candidate := filepath.Join(parent, base)
		for idx := 1; idx <= maxConflictAttempts; idx++ {
			_, lerr := os.Lstat(candidate)
			if errors.Is(lerr, os.ErrNotExist) {
				return candidate
			}
			if lerr != nil {
				break
			}
			candidate = filepath.Join(parent, fmt.Sprintf("%s-%d", base, idx))
		}
		return filepath.Join(parent, truncateTrashName(baseName, false, 160)+"-conflict-"+uuid.New().String())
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
	candidate := filepath.Join(parent, base+ext)
	for idx := 1; idx <= maxConflictAttempts; idx++ {
		_, lerr := os.Lstat(candidate)
		if errors.Is(lerr, os.ErrNotExist) {
			return candidate
		}
		if lerr != nil {
			break
		}
		candidate = filepath.Join(parent, fmt.Sprintf("%s-%d%s", base, idx, ext))
	}
	return filepath.Join(parent, truncateTrashName(stem, false, 140)+"-conflict-"+uuid.New().String()+ext)
}

// SyncLock holds an exclusive flock on sync.lock.
type SyncLock struct {
	f *os.File
}

// AcquireSyncLock acquires an exclusive process lock so daemon and CLI syncs never overlap.
func AcquireSyncLock(lockPath string, blocking bool) (*SyncLock, error) {
	if lockPath == "" {
		lockPath = config.GetLockPath()
	}
	if _, err := config.EnsurePrivateDir(filepath.Dir(lockPath)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	flags := syscall.LOCK_EX
	if !blocking {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), flags); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, models.ErrSyncLocked
		}
		return nil, err
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	_ = f.Sync()
	return &SyncLock{f: f}, nil
}

// Release unlocks and closes the lock file.
func (l *SyncLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

func canonicalDirPath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
	}
}

// SyncPathFilter applies the same user rules and internal exclusions to scans and watches.
func SyncPathFilter(cfg config.SyncConfig, stateDBPath string) (*ignore.PathFilter, error) {
	filter, err := ignore.FromLocalDir(cfg.LocalDir, cfg.IgnorePatterns, cfg.IncludeFolders)
	if err != nil {
		return nil, err
	}
	filter.AddExcludedPrefix(".gdrive-sync-trash")
	excludeInternalAppDirs(filter, cfg.LocalDir, stateDBPath)
	return filter, nil
}

func excludeInternalAppDirs(pathFilter *ignore.PathFilter, localDir, stateDBPath string) {
	if pathFilter == nil || localDir == "" {
		return
	}
	canonRoot := canonicalDirPath(localDir)
	candidates := []string{
		config.GetStateDir(),
		config.GetSessionDir(),
		config.GetConfigDir(),
	}
	if stateDBPath != "" && stateDBPath != ":memory:" {
		candidates = append(candidates, filepath.Dir(stateDBPath))
	}
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		for _, resolved := range []string{canonicalDirPath(dir), dir} {
			abs, err := filepath.Abs(resolved)
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(canonRoot, abs)
			if err != nil {
				continue
			}
			if rel == "." {
				pathFilter.AddExcludedPrefix("session")
				pathFilter.AddExcludedPrefix("state.db")
				pathFilter.AddExcludedPrefix("state.db-wal")
				pathFilter.AddExcludedPrefix("state.db-shm")
				pathFilter.AddExcludedPrefix("sync.lock")
				pathFilter.AddExcludedPrefix("status.json")
				pathFilter.AddExcludedPrefix("config.toml")
				continue
			}
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			pathFilter.AddExcludedPrefix(filepath.ToSlash(rel))
		}
	}
}

func dirFSIdentity(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

// persistentDirFSIdentity returns a reboot-stable directory identity (statfs f_fsid + st_ino,
// safe on Btrfs anonymous devices across reboots) falling back to st_dev:st_ino.
func persistentDirFSIdentity(dirPath string, info os.FileInfo) string {
	if info == nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	var sfs unix.Statfs_t
	if err := unix.Statfs(dirPath, &sfs); err == nil {
		v0, v1 := uint32(sfs.Fsid.Val[0]), uint32(sfs.Fsid.Val[1])
		if v0 != 0 || v1 != 0 {
			return fmt.Sprintf("fsid:%08x%08x:%d", v0, v1, st.Ino)
		}
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func parseLegacyDevIno(id string) (uint64, uint64, bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	dev, err1 := strconv.ParseUint(parts[0], 10, 64)
	ino, err2 := strconv.ParseUint(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return dev, ino, true
}

func verifyBaselineContentMatch(localDir string, baseline map[string]state.SyncRecord) bool {
	hasTrackedFiles := false
	for _, rec := range baseline {
		if rec.ItemType != models.ItemTypeFolder {
			hasTrackedFiles = true
			break
		}
	}
	if hasTrackedFiles {
		for rel, rec := range baseline {
			if rec.ItemType == models.ItemTypeFolder || !isSafeRelPath(rel) {
				continue
			}
			p := filepath.Join(localDir, filepath.FromSlash(rel))
			fi, lerr := os.Lstat(p)
			if lerr != nil || !fi.Mode().IsRegular() {
				continue
			}
			if rec.LocalSize != nil && fi.Size() != *rec.LocalSize {
				continue
			}
			if rec.LocalSHA256 != nil && *rec.LocalSHA256 != "" {
				sha, shaErr := ComputeSHA256(p)
				if shaErr != nil || sha != *rec.LocalSHA256 {
					continue
				}
			}
			return true
		}
		return false
	}
	for rel := range baseline {
		if !isSafeRelPath(rel) {
			continue
		}
		if fi, lerr := os.Lstat(filepath.Join(localDir, filepath.FromSlash(rel))); lerr == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

func isLegacyAnonDevMigration(recordedDirID, curRuntimeID, localDir string, baseline map[string]state.SyncRecord) bool {
	recDev, recIno, okRec := parseLegacyDevIno(recordedDirID)
	curDev, curIno, okCur := parseLegacyDevIno(curRuntimeID)
	if !okRec || !okCur {
		return false
	}
	if unix.Major(recDev) != 0 || unix.Major(curDev) != 0 {
		return false
	}
	if recIno != curIno {
		return false
	}
	return verifyBaselineContentMatch(localDir, baseline)
}

var errRootIdentityChanged = fmt.Errorf("%w: local sync root identity changed", models.ErrGDriveSync)

func verifyRootIdentity(localDir, expectedDirID string) error {
	if expectedDirID == "" {
		return nil
	}
	info, err := os.Stat(localDir)
	if err != nil {
		return fmt.Errorf("%w: local sync root %q became inaccessible during sync: %v", errRootIdentityChanged, localDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: local sync root %q is no longer a directory", errRootIdentityChanged, localDir)
	}
	curID := dirFSIdentity(info)
	if curID == "" || curID != expectedDirID {
		return fmt.Errorf(
			"%w: local sync root %q filesystem identity changed mid-sync (%s -> %s); aborting to prevent cloud deletions",
			errRootIdentityChanged, localDir, expectedDirID, curID,
		)
	}
	return nil
}
