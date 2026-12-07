package planner

import (
	"testing"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

func sPtr(s string) *string    { return &s }
func i64Ptr(v int64) *int64    { return &v }
func f64Ptr(v float64) *float64 { return &v }

func TestPlanSyncSHA256Deduplication(t *testing.T) {
	local := map[string]models.LocalItem{
		"a.txt": {RelPath: "a.txt", ItemType: models.ItemTypeFile, Size: 5, Mtime: 100},
	}
	remote := map[string]models.RemoteItem{
		"a.txt": {RelPath: "a.txt", ItemType: models.ItemTypeFile, RemoteID: "r1", Size: 5, Mtime: 200, SHA256: "abc123"},
	}

	actions := PlanSync(nil, local, remote, Options{
		HashFn: func(*models.LocalItem) (string, error) { return "abc123", nil },
	})
	if len(actions) != 1 || actions[0].Kind != models.ActionRecordOnly {
		t.Fatalf("expected ActionRecordOnly via SHA-256 match, got %+v", actions)
	}
}

func TestPlanSyncBothModifiedConflictAndZeroLossDeleteVsModify(t *testing.T) {
	base := map[string]state.SyncRecord{
		"conflict.txt": {
			RelPath:       "conflict.txt",
			ItemType:      models.ItemTypeFile,
			RemoteID:      sPtr("r1"),
			RemoteVersion: i64Ptr(1),
			RemoteSize:    i64Ptr(10),
			LocalSize:     i64Ptr(10),
			LocalMtime:    f64Ptr(100),
			LocalSHA256:   sPtr("old"),
		},
		"del_local_mod_remote.txt": {
			RelPath:       "del_local_mod_remote.txt",
			ItemType:      models.ItemTypeFile,
			RemoteID:      sPtr("r2"),
			RemoteVersion: i64Ptr(1),
			RemoteSize:    i64Ptr(10),
		},
		"del_remote_mod_local.txt": {
			RelPath:     "del_remote_mod_local.txt",
			ItemType:    models.ItemTypeFile,
			RemoteID:    sPtr("r3"),
			LocalSize:   i64Ptr(10),
			LocalMtime:  f64Ptr(100),
			LocalSHA256: sPtr("orig"),
		},
	}
	local := map[string]models.LocalItem{
		"conflict.txt":             {RelPath: "conflict.txt", ItemType: models.ItemTypeFile, Size: 12, Mtime: 200},
		"del_remote_mod_local.txt": {RelPath: "del_remote_mod_local.txt", ItemType: models.ItemTypeFile, Size: 15, Mtime: 200},
	}
	remote := map[string]models.RemoteItem{
		"conflict.txt":             {RelPath: "conflict.txt", ItemType: models.ItemTypeFile, RemoteID: "r1", Version: 2, Size: 14, SHA256: "remnew"},
		"del_local_mod_remote.txt": {RelPath: "del_local_mod_remote.txt", ItemType: models.ItemTypeFile, RemoteID: "r2", Version: 2, Size: 11},
	}

	actions := PlanSync(base, local, remote, Options{
		ConflictPolicy: config.ConflictKeepBoth,
		DeletePolicy:   config.DeleteTrash,
		HashFn:         func(*models.LocalItem) (string, error) { return "locnew", nil },
	})

	byPath := map[string]models.SyncAction{}
	for _, a := range actions {
		byPath[a.RelPath] = a
	}
	if byPath["conflict.txt"].Kind != models.ActionConflictKeepBoth {
		t.Fatalf("expected conflict keep-both, got %+v", byPath["conflict.txt"])
	}
	if byPath["del_local_mod_remote.txt"].Kind != models.ActionDownload {
		t.Fatalf("expected download to preserve remote edit, got %+v", byPath["del_local_mod_remote.txt"])
	}
	if byPath["del_remote_mod_local.txt"].Kind != models.ActionUpload {
		t.Fatalf("expected upload to preserve local edit, got %+v", byPath["del_remote_mod_local.txt"])
	}
}

func TestPlanSyncWorkspaceReadOnlySafety(t *testing.T) {
	base := map[string]state.SyncRecord{
		"Plan.docx": {
			RelPath:        "Plan.docx",
			ItemType:       models.ItemTypeWorkspaceExport,
			RemoteID:       sPtr("doc1"),
			RemoteVersion:  i64Ptr(3),
			RemoteMimeType: sPtr("application/vnd.google-apps.document"),
			LocalSize:      i64Ptr(100),
			LocalMtime:     f64Ptr(1000),
			LocalSHA256:    sPtr("sha-v3"),
		},
		"Notes.gdoc.desktop": {
			RelPath:        "Notes.gdoc.desktop",
			ItemType:       models.ItemTypeWorkspaceLink,
			RemoteID:       sPtr("doc2"),
			RemoteVersion:  i64Ptr(1),
			RemoteMimeType: sPtr("application/vnd.google-apps.document"),
			LocalSize:      i64Ptr(80),
			LocalMtime:     f64Ptr(1000),
			LocalSHA256:    sPtr("sha-link"),
		},
	}
	// Plan.docx edited locally; Notes.gdoc.desktop deleted locally.
	local := map[string]models.LocalItem{
		"Plan.docx": {RelPath: "Plan.docx", ItemType: models.ItemTypeFile, Size: 120, Mtime: 2000},
	}
	remote := map[string]models.RemoteItem{
		"Plan.docx": {
			RelPath:        "Plan.docx",
			ItemType:       models.ItemTypeWorkspaceExport,
			RemoteID:       "doc1",
			Version:        3,
			MimeType:       "application/vnd.google-apps.document",
			ExportMimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		},
		"Notes.gdoc.desktop": {
			RelPath:     "Notes.gdoc.desktop",
			ItemType:    models.ItemTypeWorkspaceLink,
			RemoteID:    "doc2",
			Version:     1,
			MimeType:    "application/vnd.google-apps.document",
			WebViewLink: "https://docs.google.com/document/d/doc2/edit",
		},
	}

	actions := PlanSync(base, local, remote, Options{
		ConflictPolicy: config.ConflictKeepBoth,
		DeletePolicy:   config.DeleteTrash,
		HashFn:         func(*models.LocalItem) (string, error) { return "edited", nil },
	})
	byPath := map[string]models.SyncAction{}
	for _, a := range actions {
		byPath[a.RelPath] = a
	}
	if byPath["Plan.docx"].Kind != models.ActionConflictKeepBoth {
		t.Fatalf("local edit to workspace export must conflict keep-both, not upload; got %+v", byPath["Plan.docx"])
	}
	if byPath["Notes.gdoc.desktop"].Kind != models.ActionDownload {
		t.Fatalf("deleting local workspace link must restore, NEVER delete remote Google Doc; got %+v", byPath["Notes.gdoc.desktop"])
	}
}

func TestPlanSyncSuppressUnsafeFolderDelete(t *testing.T) {
	base := map[string]state.SyncRecord{
		"dir":       {RelPath: "dir", ItemType: models.ItemTypeFolder, RemoteID: sPtr("d1")},
		"dir/a.txt": {RelPath: "dir/a.txt", ItemType: models.ItemTypeFile, RemoteID: sPtr("f1"), RemoteVersion: i64Ptr(1)},
	}
	// User deleted dir locally, but dir/a.txt was modified remotely -> dir must NOT be deleted remotely!
	remote := map[string]models.RemoteItem{
		"dir":       {RelPath: "dir", ItemType: models.ItemTypeFolder, RemoteID: "d1"},
		"dir/a.txt": {RelPath: "dir/a.txt", ItemType: models.ItemTypeFile, RemoteID: "f1", Version: 2},
	}
	actions := PlanSync(base, nil, remote, Options{DeletePolicy: config.DeleteTrash})
	for _, a := range actions {
		if a.RelPath == "dir" && a.Kind == models.ActionDeleteRemote {
			t.Fatalf("unsafe remote folder delete was not suppressed: %+v", actions)
		}
	}
}
