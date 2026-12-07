package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/gdrive"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

type fakeRemoteFile struct {
	node    state.CachedRemoteNode
	content []byte
}

type fakeRemote struct {
	mu                 sync.Mutex
	acct               models.AccountInfo
	rootID             string
	files              map[string]*fakeRemoteFile // remoteID -> file
	nextID             int
	changeToken        string
	pendingUpserts     []state.CachedRemoteNode
	pendingDeletes     []string
	expireNextChanges  bool
	fullScanCalls      int
	changesCalls       int
	downloadCalls      int
	uploadCalls        int
	trashedIDs         []string
	hardDeletedIDs     []string
}

func newFakeRemote(email, permID string) *fakeRemote {
	return &fakeRemote{
		acct: models.AccountInfo{
			Email:        email,
			PermissionID: permID,
			DisplayName:  "Test User",
		},
		rootID:      "root-0",
		files:       make(map[string]*fakeRemoteFile),
		changeToken: "tok-1",
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (f *fakeRemote) addFolder(id, parentID, name string) state.CachedRemoteNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	if parentID == "" {
		parentID = f.rootID
	}
	n := state.CachedRemoteNode{
		RemoteID:  id,
		ParentID:  parentID,
		Name:      name,
		MimeType:  gdrive.MimeTypeFolder,
		Version:   1,
		CanEdit:   true,
		CanTrash:  true,
		CanDelete: true,
	}
	f.files[id] = &fakeRemoteFile{node: n}
	return n
}

func (f *fakeRemote) addFile(id, parentID, name string, data []byte, version int64) state.CachedRemoteNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	if parentID == "" {
		parentID = f.rootID
	}
	n := state.CachedRemoteNode{
		RemoteID:  id,
		ParentID:  parentID,
		Name:      name,
		MimeType:  "text/plain",
		Version:   version,
		Size:      int64(len(data)),
		Mtime:     float64(time.Now().Unix()),
		SHA256:    sha256Hex(data),
		CanEdit:   true,
		CanTrash:  true,
		CanDelete: true,
	}
	f.files[id] = &fakeRemoteFile{node: n, content: append([]byte(nil), data...)}
	return n
}

func (f *fakeRemote) addWorkspaceDoc(id, parentID, name string, exported []byte, version int64) state.CachedRemoteNode {
	f.mu.Lock()
	defer f.mu.Unlock()
	if parentID == "" {
		parentID = f.rootID
	}
	n := state.CachedRemoteNode{
		RemoteID:    id,
		ParentID:    parentID,
		Name:        name,
		MimeType:    gdrive.MimeTypeDoc,
		Version:     version,
		Mtime:       float64(time.Now().Unix()),
		WebViewLink: "https://docs.google.com/document/d/" + id + "/edit",
		CanEdit:     true,
		CanTrash:    true,
		CanDelete:   true,
	}
	f.files[id] = &fakeRemoteFile{node: n, content: append([]byte(nil), exported...)}
	return n
}

func (f *fakeRemote) About(context.Context) (models.AccountInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acct, nil
}

func (f *fakeRemote) GetRootID(context.Context) (string, error) {
	return f.rootID, nil
}

func (f *fakeRemote) FetchFullTreeNodes(_ context.Context, _ []string, _ func(int, int, string)) (string, []state.CachedRemoteNode, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fullScanCalls++
	nodes := make([]state.CachedRemoteNode, 0, len(f.files))
	for _, rf := range f.files {
		nodes = append(nodes, rf.node)
	}
	return f.rootID, nodes, f.changeToken, nil
}

func (f *fakeRemote) FetchChanges(_ context.Context, _ string) ([]state.CachedRemoteNode, []string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changesCalls++
	if f.expireNextChanges {
		f.expireNextChanges = false
		return nil, nil, "", models.ErrChangeTokenExpired
	}
	up := append([]state.CachedRemoteNode(nil), f.pendingUpserts...)
	del := append([]string(nil), f.pendingDeletes...)
	f.pendingUpserts = nil
	f.pendingDeletes = nil
	f.changeToken = fmt.Sprintf("tok-%d", f.changesCalls+1)
	return up, del, f.changeToken, nil
}

func (f *fakeRemote) DownloadFile(_ context.Context, remote models.RemoteItem, destPath string, maxBytes *int64) error {
	f.mu.Lock()
	f.downloadCalls++
	rf := f.files[remote.RemoteID]
	f.mu.Unlock()

	if remote.ItemType == models.ItemTypeWorkspaceLink {
		data, err := gdrive.RenderDesktopLink(strings.TrimSuffix(path.Base(remote.RelPath), ".desktop"), remote.WebViewLink)
		if err != nil {
			return err
		}
		return os.WriteFile(destPath, data, 0o644)
	}
	if rf == nil {
		return fmt.Errorf("remote file %q not found", remote.RemoteID)
	}
	if maxBytes != nil && int64(len(rf.content)) > *maxBytes {
		return fmt.Errorf("download exceeded max_file_size_mb")
	}
	return os.WriteFile(destPath, rf.content, 0o644)
}

func (f *fakeRemote) UploadFile(_ context.Context, relPath, localPath, parentID string, existing *models.RemoteItem) (models.RemoteItem, error) {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return models.RemoteItem{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadCalls++
	id := ""
	ver := int64(1)
	if existing != nil && existing.RemoteID != "" {
		id = existing.RemoteID
		if prev, ok := f.files[id]; ok {
			ver = prev.node.Version + 1
			if parentID == "" {
				parentID = prev.node.ParentID
			}
		}
	} else {
		f.nextID++
		id = fmt.Sprintf("up-%d", f.nextID)
	}
	if parentID == "" {
		parentID = f.rootID
	}
	n := state.CachedRemoteNode{
		RemoteID:  id,
		ParentID:  parentID,
		Name:      path.Base(relPath),
		MimeType:  "text/plain",
		Version:   ver,
		Size:      int64(len(data)),
		Mtime:     float64(time.Now().Unix()),
		SHA256:    sha256Hex(data),
		CanEdit:   true,
		CanTrash:  true,
		CanDelete: true,
	}
	f.files[id] = &fakeRemoteFile{node: n, content: data}
	return models.RemoteItem{
		RelPath:  relPath,
		ItemType: models.ItemTypeFile,
		RemoteID: id,
		ParentID: parentID,
		MimeType: n.MimeType,
		Version:  ver,
		Size:     n.Size,
		Mtime:    n.Mtime,
		SHA256:   n.SHA256,
	}, nil
}

func (f *fakeRemote) Mkdir(_ context.Context, relPath, parentID string) (models.RemoteItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	id := fmt.Sprintf("dir-%d", f.nextID)
	if parentID == "" {
		parentID = f.rootID
	}
	n := state.CachedRemoteNode{
		RemoteID: id,
		ParentID: parentID,
		Name:     path.Base(relPath),
		MimeType: gdrive.MimeTypeFolder,
		Version:  1,
	}
	f.files[id] = &fakeRemoteFile{node: n}
	return models.RemoteItem{
		RelPath:  relPath,
		ItemType: models.ItemTypeFolder,
		RemoteID: id,
		ParentID: parentID,
		MimeType: gdrive.MimeTypeFolder,
		Version:  1,
	}, nil
}

func (f *fakeRemote) Delete(_ context.Context, remote models.RemoteItem, useTrash bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if useTrash {
		f.trashedIDs = append(f.trashedIDs, remote.RemoteID)
	} else {
		f.hardDeletedIDs = append(f.hardDeletedIDs, remote.RemoteID)
	}
	delete(f.files, remote.RemoteID)
	return nil
}

func setupEngineTest(t *testing.T, wsPolicy config.WorkspacePolicy) (*Engine, *fakeRemote, string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg-data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "xdg-state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-config"))

	localDir := filepath.Join(base, "GoogleDrive")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.DefaultConfig()
	cfg.AccountEmail = "user@example.com"
	cfg.LocalDir = localDir
	cfg.WorkspaceFiles = wsPolicy
	cfg.Normalize()

	rem := newFakeRemote("user@example.com", "perm-1")
	return New(cfg, st, rem), rem, localDir
}

func TestTwoWaySyncIncrementalChangesAndDeduplication(t *testing.T) {
	eng, rem, localDir := setupEngineTest(t, config.WorkspaceSkip)

	// Remote has Docs/remote.txt and shared.txt (identical to local).
	rem.addFolder("d-docs", "", "Docs")
	rem.addFile("f-rem", "d-docs", "remote.txt", []byte("from drive"), 1)
	rem.addFile("f-same", "", "shared.txt", []byte("identical"), 1)

	// Local has shared.txt (identical) and LocalDir/hello.txt (new).
	if err := os.WriteFile(filepath.Join(localDir, "shared.txt"), []byte("identical"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localDir, "LocalDir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "LocalDir", "hello.txt"), []byte("from linux"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := eng.RunSync(context.Background(), SyncOptions{})
	if err != nil {
		t.Fatalf("first RunSync failed: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected sync errors: %+v", res.Errors)
	}
	if len(res.Downloaded) != 1 || res.Downloaded[0] != "Docs/remote.txt" {
		t.Fatalf("expected Docs/remote.txt downloaded (and shared.txt deduplicated!), got %v", res.Downloaded)
	}
	if len(res.Uploaded) != 1 || res.Uploaded[0] != "LocalDir/hello.txt" {
		t.Fatalf("expected LocalDir/hello.txt uploaded, got %v", res.Uploaded)
	}
	if rem.fullScanCalls != 1 || rem.changesCalls != 0 {
		t.Fatalf("expected 1 full scan and 0 changes calls, got full=%d changes=%d", rem.fullScanCalls, rem.changesCalls)
	}

	// Simulate an incremental remote edit via Changes API.
	updatedNode := rem.addFile("f-rem", "d-docs", "remote.txt", []byte("from drive v2"), 2)
	rem.pendingUpserts = append(rem.pendingUpserts, updatedNode)

	res2, err := eng.RunSync(context.Background(), SyncOptions{})
	if err != nil {
		t.Fatalf("second RunSync failed: %v", err)
	}
	if rem.fullScanCalls != 1 || rem.changesCalls != 1 {
		t.Fatalf("expected incremental Changes API path (full=1, changes=1), got full=%d changes=%d", rem.fullScanCalls, rem.changesCalls)
	}
	if len(res2.Downloaded) != 1 || res2.Downloaded[0] != "Docs/remote.txt" {
		t.Fatalf("expected Docs/remote.txt updated via Changes API, got %v", res2.Downloaded)
	}
	got, _ := os.ReadFile(filepath.Join(localDir, "Docs", "remote.txt"))
	if string(got) != "from drive v2" {
		t.Fatalf("unexpected local content: %q", string(got))
	}

	// Verify expired change token triggers automatic full-scan fallback.
	rem.expireNextChanges = true
	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err != nil {
		t.Fatalf("expired token fallback RunSync failed: %v", err)
	}
	if rem.fullScanCalls != 2 {
		t.Fatalf("expected fallback to full scan (full=2), got %d", rem.fullScanCalls)
	}
}

func TestConflictKeepBothPreservesBothVersions(t *testing.T) {
	eng, rem, localDir := setupEngineTest(t, config.WorkspaceSkip)
	rem.addFile("f1", "", "note.txt", []byte("v1"), 1)

	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Modify both locally and remotely.
	if err := os.WriteFile(filepath.Join(localDir, "note.txt"), []byte("local edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	n := rem.addFile("f1", "", "note.txt", []byte("remote edit"), 2)
	rem.pendingUpserts = append(rem.pendingUpserts, n)

	res, err := eng.RunSync(context.Background(), SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %+v", res.Conflicts)
	}
	orig, _ := os.ReadFile(filepath.Join(localDir, "note.txt"))
	if string(orig) != "remote edit" {
		t.Fatalf("expected remote edit at original path, got %q", string(orig))
	}
	copyData, _ := os.ReadFile(filepath.Join(localDir, filepath.FromSlash(res.Conflicts[0].ConflictCopy)))
	if string(copyData) != "local edit" {
		t.Fatalf("expected local edit preserved in conflict copy, got %q", string(copyData))
	}
}

func TestWorkspaceLinkAndExportModes(t *testing.T) {
	t.Run("link", func(t *testing.T) {
		eng, rem, localDir := setupEngineTest(t, config.WorkspaceLink)
		rem.addWorkspaceDoc("doc-1", "", "Roadmap", nil, 1)

		res, err := eng.RunSync(context.Background(), SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Downloaded) != 1 || res.Downloaded[0] != "Roadmap.gdoc.desktop" {
			t.Fatalf("expected Roadmap.gdoc.desktop materialized, got %+v", res)
		}
		raw, err := os.ReadFile(filepath.Join(localDir, "Roadmap.gdoc.desktop"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte("URL=https://docs.google.com/document/d/doc-1/edit")) {
			t.Fatalf("unexpected desktop link content:\n%s", string(raw))
		}
	})

	t.Run("export_readonly_conflict_safety", func(t *testing.T) {
		eng, rem, localDir := setupEngineTest(t, config.WorkspaceExport)
		rem.addWorkspaceDoc("doc-2", "", "Spec", []byte("DOCX-V1"), 1)

		res, err := eng.RunSync(context.Background(), SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Downloaded) != 1 || res.Downloaded[0] != "Spec.docx" {
			t.Fatalf("expected Spec.docx exported, got %+v", res)
		}
		// User edits the read-only local export -> must preserve local copy as conflict and re-export, NOT upload!
		if err := os.WriteFile(filepath.Join(localDir, "Spec.docx"), []byte("LOCAL-EDIT"), 0o644); err != nil {
			t.Fatal(err)
		}
		res2, err := eng.RunSync(context.Background(), SyncOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rem.uploadCalls != 0 {
			t.Fatalf("must never upload over a native Google Workspace document (uploadCalls=%d)", rem.uploadCalls)
		}
		if len(res2.Conflicts) != 1 {
			t.Fatalf("expected 1 conflict preserving local edit, got %+v", res2.Conflicts)
		}
	})
}

func TestMissingAndReplacedLocalRootAndAccountGuards(t *testing.T) {
	eng, rem, localDir := setupEngineTest(t, config.WorkspaceSkip)
	rem.addFile("f1", "", "important.txt", []byte("keep me"), 1)

	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// 1. Missing local_dir must fail loudly and NEVER delete remote files.
	// Move it aside (instead of RemoveAll) so its inode remains allocated and cannot be
	// immediately reused by ext4 when we create a replacement directory in step 2.
	movedAside := localDir + ".orig"
	if err := os.Rename(localDir, movedAside); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err == nil {
		t.Fatal("expected error when local_dir disappears with populated baseline")
	}
	if len(rem.trashedIDs) != 0 || len(rem.hardDeletedIDs) != 0 {
		t.Fatal("missing local_dir must never trigger remote deletions")
	}

	// 2. Replaced empty local_dir has a new inode -> must fail unless --rebind-root is passed.
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err == nil {
		t.Fatal("expected filesystem identity mismatch error for replaced local_dir")
	}
	if _, err := eng.RunSync(context.Background(), SyncOptions{RebindRoot: true}); err != nil {
		t.Fatalf("expected --rebind-root to succeed, got %v", err)
	}

	// 3. Switching authenticated Google account must be rejected.
	rem.acct.PermissionID = "different-perm-999"
	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err == nil {
		t.Fatal("expected error when authenticated Google account ID differs from state.db binding")
	}
}

func TestSymlinkConfinementAndLocking(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := checkNoSymlinkComponents(dir, "escape/file.txt"); err == nil {
		t.Fatal("expected symlink component to be rejected")
	}
	if err := mkdirAllUnderRoot(dir, "escape/sub"); err == nil {
		t.Fatal("expected mkdirAllUnderRoot to refuse symlink traversal")
	}
	if _, err := safeResolveLocalPath(dir, "../outside.txt"); err == nil {
		t.Fatal("expected path traversal to be rejected")
	}

	lockPath := filepath.Join(t.TempDir(), "sync.lock")
	l1, err := AcquireSyncLock(lockPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Release()
	if _, err := AcquireSyncLock(lockPath, false); !errors.Is(err, models.ErrSyncLocked) {
		t.Fatalf("expected ErrSyncLocked on contention, got %v", err)
	}
}

func TestDeletePoliciesAndLocalTrashFallback(t *testing.T) {
	eng, rem, localDir := setupEngineTest(t, config.WorkspaceSkip)
	rem.addFile("f1", "", "gone-remotely.txt", []byte("bye"), 1)
	rem.addFile("f2", "", "gone-locally.txt", []byte("bye2"), 1)

	if _, err := eng.RunSync(context.Background(), SyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Delete f1 remotely (via Changes API) and delete f2 locally.
	delete(rem.files, "f1")
	rem.pendingDeletes = append(rem.pendingDeletes, "f1")
	if err := os.Remove(filepath.Join(localDir, "gone-locally.txt")); err != nil {
		t.Fatal(err)
	}

	// Force FreeDesktop trash to fail (point XDG_DATA_HOME to a regular file) so .gdrive-sync-trash fallback is exercised!
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", blocker)

	res, err := eng.RunSync(context.Background(), SyncOptions{})
	if err != nil {
		t.Fatalf("RunSync with deletions failed: %v", err)
	}
	if len(res.DeletedLocal) != 1 || res.DeletedLocal[0] != "gone-remotely.txt" {
		t.Fatalf("expected gone-remotely.txt deleted locally, got %v", res.DeletedLocal)
	}
	if len(res.DeletedRemote) != 1 || res.DeletedRemote[0] != "gone-locally.txt" {
		t.Fatalf("expected gone-locally.txt trashed remotely, got %v", res.DeletedRemote)
	}
	if len(rem.trashedIDs) != 1 || rem.trashedIDs[0] != "f2" {
		t.Fatalf("expected f2 moved to Google Drive Trash, got trashed=%v hard=%v", rem.trashedIDs, rem.hardDeletedIDs)
	}

	// Verify local fallback trash preserved gone-remotely.txt inside .gdrive-sync-trash/.
	var foundInFallback bool
	_ = filepath.Walk(filepath.Join(localDir, ".gdrive-sync-trash"), func(p string, info os.FileInfo, werr error) error {
		if werr == nil && !info.IsDir() && info.Name() == "gone-remotely.txt" {
			foundInFallback = true
		}
		return nil
	})
	if !foundInFallback {
		t.Fatal("expected gone-remotely.txt to be recovered in .gdrive-sync-trash/")
	}
}
