package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jpo/omarchy-gdrive-sync/internal/models"
)

func strPtr(s string) *string    { return &s }
func i64Ptr(v int64) *int64      { return &v }
func f64Ptr(v float64) *float64  { return &v }

func TestStoreCRUDAndPermissions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions on state.db, got %o", perm)
	}

	if err := st.AddPendingRestores([]string{"docs/a.txt", "docs/b.txt"}); err != nil {
		t.Fatal(err)
	}
	pr, err := st.GetPendingRestores()
	if err != nil || len(pr) != 2 {
		t.Fatalf("expected 2 pending restores, got %v (err=%v)", pr, err)
	}

	rec := SyncRecord{
		RelPath:        "docs/a.txt",
		ItemType:       models.ItemTypeFile,
		RemoteID:       strPtr("id-1"),
		RemoteVersion:  i64Ptr(3),
		RemoteMimeType: strPtr("text/plain"),
		RemoteSHA256:   strPtr("deadbeef"),
		RemoteMtime:    f64Ptr(1700000000),
		RemoteSize:     i64Ptr(42),
		LocalMtime:     f64Ptr(1700000000),
		LocalSize:      i64Ptr(42),
		LocalSHA256:    strPtr("deadbeef"),
	}
	if err := st.Upsert(rec); err != nil {
		t.Fatalf("Upsert failed: %v", err)
	}
	if err := st.Upsert(SyncRecord{RelPath: "docs", ItemType: models.ItemTypeFolder, RemoteID: strPtr("folder-1")}); err != nil {
		t.Fatal(err)
	}

	// Upsert must atomically clear pending_restore for docs/a.txt.
	pr, err = st.GetPendingRestores()
	if err != nil || len(pr) != 1 {
		t.Fatalf("expected 1 pending restore remaining, got %v", pr)
	}

	files, folders, err := st.CountItems()
	if err != nil || files != 1 || folders != 1 {
		t.Fatalf("expected 1 file and 1 folder, got files=%d folders=%d err=%v", files, folders, err)
	}

	all, err := st.GetAll()
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 items, got %d (err=%v)", len(all), err)
	}
	got := all["docs/a.txt"]
	if got.RemoteVersion == nil || *got.RemoteVersion != 3 || got.RemoteSHA256 == nil || *got.RemoteSHA256 != "deadbeef" {
		t.Fatalf("unexpected record round-trip: %+v", got)
	}

	if err := st.Delete("docs/a.txt"); err != nil {
		t.Fatal(err)
	}
	files, folders, err = st.CountItems()
	if err != nil || files != 0 || folders != 1 {
		t.Fatalf("expected 0 files, 1 folder after delete, got %d/%d", files, folders)
	}
}

func TestStoreRemoteCacheAndChanges(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	nodes := []CachedRemoteNode{
		{RemoteID: "dir1", ParentID: "root-id", Name: "Docs", MimeType: "application/vnd.google-apps.folder", Version: 1, CanEdit: true, CanTrash: true, CanDelete: true},
		{RemoteID: "file1", ParentID: "dir1", Name: "a.txt", MimeType: "text/plain", Version: 2, Size: 10, SHA256: "aaa", CanEdit: true, CanTrash: true},
	}
	if err := st.ReplaceRemoteCache(nodes, "root-id", "tok-100", "sig-1", true); err != nil {
		t.Fatalf("ReplaceRemoteCache failed: %v", err)
	}

	tok, ok, err := st.GetMeta("change_page_token")
	if err != nil || !ok || tok != "tok-100" {
		t.Fatalf("unexpected token: %q ok=%v err=%v", tok, ok, err)
	}
	lastFull, err := st.GetLastFullScanTime()
	if err != nil || lastFull == nil {
		t.Fatalf("expected last_full_scan_at to be set")
	}

	// Apply delta: add file2, remove file1, advance token.
	if err := st.ApplyRemoteCacheChanges(
		[]CachedRemoteNode{{RemoteID: "file2", ParentID: "dir1", Name: "b.txt", MimeType: "text/plain", Version: 1, Size: 20}},
		[]string{"file1"},
		"tok-101",
	); err != nil {
		t.Fatalf("ApplyRemoteCacheChanges failed: %v", err)
	}

	cache, err := st.GetAllRemoteCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(cache) != 2 {
		t.Fatalf("expected 2 cached nodes, got %d", len(cache))
	}
	if _, exists := cache["file1"]; exists {
		t.Fatal("file1 should have been deleted")
	}
	if cache["file2"].Name != "b.txt" {
		t.Fatalf("unexpected file2: %+v", cache["file2"])
	}
	tok, _, _ = st.GetMeta("change_page_token")
	if tok != "tok-101" {
		t.Fatalf("expected tok-101, got %q", tok)
	}

	if err := st.ClearRemoteCache(); err != nil {
		t.Fatal(err)
	}
	cache, _ = st.GetAllRemoteCache()
	if len(cache) != 0 {
		t.Fatalf("expected empty cache after clear, got %d", len(cache))
	}
	if _, ok, _ := st.GetMeta("change_page_token"); ok {
		t.Fatal("expected change_page_token cleared")
	}
}

func TestStoreRunsRetention(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for i := 0; i < 105; i++ {
		if err := st.RecordRun(SyncRunInfo{
			StartedAt:  float64(i),
			FinishedAt: float64(i + 1),
			Status:     "ok",
			Uploaded:   i,
		}); err != nil {
			t.Fatal(err)
		}
	}
	last, err := st.GetLastRun()
	if err != nil || last == nil || last.Uploaded != 104 {
		t.Fatalf("unexpected last run: %+v err=%v", last, err)
	}
	runs, err := st.ListRecentRuns(5)
	if err != nil || len(runs) != 5 || runs[0].Uploaded != 104 || runs[4].Uploaded != 100 {
		t.Fatalf("unexpected recent runs: %+v err=%v", runs, err)
	}
}

func TestStoreEventsAndRecentFiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.RecordEvents([]SyncEvent{
		{OccurredAt: 100, Action: "uploaded", RelPath: "Docs/a.md"},
		{OccurredAt: 200, Action: "downloaded", RelPath: "Docs/b.pdf"},
		{OccurredAt: 150, Action: "conflict", RelPath: "Docs/c.txt", Detail: "Docs/c.conflict.txt"},
	}); err != nil {
		t.Fatalf("RecordEvents failed: %v", err)
	}

	events, err := st.ListRecentEvents(10)
	if err != nil || len(events) != 3 {
		t.Fatalf("expected 3 events, got %+v err=%v", events, err)
	}
	if events[0].RelPath != "Docs/b.pdf" || events[1].RelPath != "Docs/c.txt" || events[2].RelPath != "Docs/a.md" {
		t.Fatalf("events not ordered newest-first: %+v", events)
	}

	_ = st.Upsert(SyncRecord{RelPath: "Docs", ItemType: models.ItemTypeFolder, LastSyncedAt: 300})
	_ = st.Upsert(SyncRecord{RelPath: "Docs/a.md", ItemType: models.ItemTypeFile, LocalSize: i64Ptr(10), LastSyncedAt: 100})
	_ = st.Upsert(SyncRecord{RelPath: "Docs/spec.gdoc.desktop", ItemType: models.ItemTypeWorkspaceLink, LocalSize: i64Ptr(120), LastSyncedAt: 250})

	files, err := st.ListRecentFiles(10)
	if err != nil || len(files) != 2 {
		t.Fatalf("expected 2 non-folder recent files, got %+v err=%v", files, err)
	}
	if files[0].RelPath != "Docs/spec.gdoc.desktop" || files[1].RelPath != "Docs/a.md" {
		t.Fatalf("unexpected recent files order: %+v", files)
	}
}
