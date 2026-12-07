package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/gdrive"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

// Compile-time check that gdrive.Adapter implements FD-pinned streaming downloads.
var _ FileDownloadBackend = (*gdrive.Adapter)(nil)

type swapParentDuringDownloadRemote struct {
	*fakeRemote
	onDownload func(relPath string)
}

func (r *swapParentDuringDownloadRemote) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string, maxBytes *int64) error {
	if r.onDownload != nil {
		r.onDownload(remote.RelPath)
	}
	return r.fakeRemote.DownloadFile(ctx, remote, destPath, maxBytes)
}

type streamingSwapRemote struct {
	*swapParentDuringDownloadRemote
}

func (r *streamingSwapRemote) DownloadToFile(_ context.Context, remote models.RemoteItem, dst *os.File, _ *int64) error {
	if r.onDownload != nil {
		r.onDownload(remote.RelPath)
	}
	r.mu.Lock()
	rf, ok := r.files[remote.RemoteID]
	r.mu.Unlock()
	if !ok {
		return os.ErrNotExist
	}
	if err := dst.Truncate(0); err != nil {
		return err
	}
	if _, err := dst.Seek(0, 0); err != nil {
		return err
	}
	if _, err := dst.Write(rf.content); err != nil {
		return err
	}
	return dst.Sync()
}

func TestDownloadAbortsWhenParentSwappedWithSymlinkDuringTransfer(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "DownloadFileFallback"
		if streaming {
			name = "DownloadToFileStreaming"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			localDir := filepath.Join(tmp, "GoogleDrive")
			outsideDir := filepath.Join(tmp, "outside")
			movedSub := filepath.Join(tmp, "moved-sub")
			dbPath := filepath.Join(tmp, "state.db")

			if err := os.MkdirAll(filepath.Join(localDir, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(outsideDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outsideDir, "payload.txt"), []byte("outside-victim"), 0o600); err != nil {
				t.Fatal(err)
			}

			fr := newFakeRemote("alice@gmail.com", "perm-1")
			fr.addFolder("sub-id", "", "sub")
			fr.addFile("file-1", "sub-id", "payload.txt", []byte("remote-payload"), 1)

			base := &swapParentDuringDownloadRemote{
				fakeRemote: fr,
				onDownload: func(rel string) {
					if rel == "sub/payload.txt" {
						_ = os.Rename(filepath.Join(localDir, "sub"), movedSub)
						_ = os.Symlink(outsideDir, filepath.Join(localDir, "sub"))
					}
				},
			}
			var backend RemoteDriveBackend = base
			if streaming {
				backend = &streamingSwapRemote{swapParentDuringDownloadRemote: base}
			}

			st, err := state.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			cfg := config.DefaultConfig()
			cfg.AccountEmail = "alice@gmail.com"
			cfg.LocalDir = localDir
			eng := New(cfg, st, backend)

			res, err := eng.RunSync(context.Background(), SyncOptions{})
			if err != nil {
				t.Fatalf("unexpected fatal sync error: %v", err)
			}
			if len(res.Downloaded) != 0 {
				t.Fatalf("expected no downloads recorded after parent swap, got %v", res.Downloaded)
			}
			if len(res.Errors) == 0 {
				t.Fatalf("expected error recording blocked download after parent symlink swap")
			}

			// Verify outsideDir was never touched and its victim file is intact.
			entries, err := os.ReadDir(outsideDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "payload.txt" {
				t.Fatalf("unexpected entries written into outsideDir: %v", entries)
			}
			got, err := os.ReadFile(filepath.Join(outsideDir, "payload.txt"))
			if err != nil || string(got) != "outside-victim" {
				t.Fatalf("outsideDir victim file was modified! got=%q err=%v", string(got), err)
			}

			// Verify no leftover temp file remained in the original moved directory.
			movedEntries, err := os.ReadDir(movedSub)
			if err != nil {
				t.Fatal(err)
			}
			if len(movedEntries) != 0 {
				t.Fatalf("expected temp file to be cleaned up from pinned dir, found %v", movedEntries)
			}
		})
	}
}

func TestConflictKeepBothAbortsWhenParentSwappedWithSymlinkDuringTransfer(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "GoogleDrive")
	outsideDir := filepath.Join(tmp, "outside")
	movedSub := filepath.Join(tmp, "moved-sub")
	dbPath := filepath.Join(tmp, "state.db")

	if err := os.MkdirAll(filepath.Join(localDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "sub", "doc.txt"), []byte("local-conflict-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "doc.txt"), []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	fr := newFakeRemote("alice@gmail.com", "perm-1")
	fr.addFolder("sub-id", "", "sub")
	fr.addFile("doc-id", "sub-id", "doc.txt", []byte("remote-conflict-content"), 1)

	backend := &streamingSwapRemote{
		swapParentDuringDownloadRemote: &swapParentDuringDownloadRemote{
			fakeRemote: fr,
			onDownload: func(rel string) {
				if rel == "sub/doc.txt" {
					_ = os.Rename(filepath.Join(localDir, "sub"), movedSub)
					_ = os.Symlink(outsideDir, filepath.Join(localDir, "sub"))
				}
			},
		},
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.AccountEmail = "alice@gmail.com"
	cfg.LocalDir = localDir
	cfg.ConflictPolicy = config.ConflictKeepBoth
	eng := New(cfg, st, backend)

	res, err := eng.RunSync(context.Background(), SyncOptions{})
	if err != nil {
		t.Fatalf("unexpected fatal sync error: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("expected no conflict publication after parent symlink swap, got %v", res.Conflicts)
	}
	if len(res.Errors) == 0 {
		t.Fatalf("expected error on conflict publication after parent symlink swap")
	}

	// Verify outsideDir/doc.txt was neither moved aside as a conflict copy nor overwritten.
	entries, err := os.ReadDir(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "doc.txt" {
		t.Fatalf("unexpected files created in outsideDir: %v", entries)
	}
	got, err := os.ReadFile(filepath.Join(outsideDir, "doc.txt"))
	if err != nil || string(got) != "outside-secret" {
		t.Fatalf("outsideDir/doc.txt was modified! got=%q err=%v", string(got), err)
	}
}

func TestDownloadAbortsWhenParentReplacedWithNewDirDuringTransfer(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "GoogleDrive")
	movedSub := filepath.Join(tmp, "moved-sub")
	dbPath := filepath.Join(tmp, "state.db")

	if err := os.MkdirAll(filepath.Join(localDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	fr := newFakeRemote("alice@gmail.com", "perm-1")
	fr.addFolder("sub-id", "", "sub")
	fr.addFile("f1", "sub-id", "file.txt", []byte("remote-data"), 1)

	backend := &streamingSwapRemote{
		swapParentDuringDownloadRemote: &swapParentDuringDownloadRemote{
			fakeRemote: fr,
			onDownload: func(rel string) {
				if rel == "sub/file.txt" {
					_ = os.Rename(filepath.Join(localDir, "sub"), movedSub)
					_ = os.MkdirAll(filepath.Join(localDir, "sub"), 0o755)
				}
			},
		},
	}

	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultConfig()
	cfg.AccountEmail = "alice@gmail.com"
	cfg.LocalDir = localDir
	eng := New(cfg, st, backend)

	res, err := eng.RunSync(context.Background(), SyncOptions{})
	if err != nil {
		t.Fatalf("unexpected fatal sync error: %v", err)
	}
	if len(res.Downloaded) != 0 || len(res.Errors) == 0 {
		t.Fatalf("expected download error when parent inode changed mid-transfer; downloaded=%v errors=%v", res.Downloaded, res.Errors)
	}
	if _, statErr := os.Stat(filepath.Join(localDir, "sub", "file.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("expected replacement dir not to receive file, statErr=%v", statErr)
	}
	movedEntries, err := os.ReadDir(movedSub)
	if err != nil {
		t.Fatal(err)
	}
	if len(movedEntries) != 0 {
		t.Fatalf("expected moved original dir to stay clean (temp unlinked), found %v", movedEntries)
	}
}

func TestCommitDownloadedFileAtStaysPinnedToVerifiedDirFDAfterPathSwap(t *testing.T) {
	tmp := t.TempDir()
	localDir := filepath.Join(tmp, "GoogleDrive")
	outsideDir := filepath.Join(tmp, "outside")
	movedSub := filepath.Join(tmp, "moved-sub")

	if err := os.MkdirAll(filepath.Join(localDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "sub", "note.txt"), []byte("original-local"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "note.txt"), []byte("outside-untouched"), 0o600); err != nil {
		t.Fatal(err)
	}

	rootInfo, err := os.Stat(localDir)
	if err != nil {
		t.Fatal(err)
	}
	expectedDirID := dirFSIdentity(rootInfo)

	// Pin parentFD to the verified localDir/sub inode before any path swap occurs.
	parentFD, _, err := openVerifiedDirFD(localDir, expectedDirID, "sub", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parentFD)

	// Stage a downloaded temp file inside parentFD.
	tmpFile, tmpName, err := createTempFileAt(parentFD, ".gdrive-sync-tmp-")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmpFile.Write([]byte("new-remote-content")); err != nil {
		t.Fatal(err)
	}

	// Simulate swapping localDir/sub with a symlink to outsideDir right before commitDownloadedFileAt.
	if err := os.Rename(filepath.Join(localDir, "sub"), movedSub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(localDir, "sub")); err != nil {
		t.Fatal(err)
	}

	// Commit with expectedLocal mismatch so conflict preservation + final rename both execute via parentFD.
	expectedLocal := &models.LocalItem{RelPath: "sub/note.txt", Size: 999, Mtime: 1}
	rec, err := commitDownloadedFileAt(parentFD, tmpFile, tmpName, "note.txt", "sub", "sub/note.txt", expectedLocal, "")
	if err != nil {
		t.Fatalf("commitDownloadedFileAt failed: %v", err)
	}
	if rec == nil || !strings.HasPrefix(rec.ConflictCopy, "sub/note.conflict-") {
		t.Fatalf("expected conflict record under sub/, got %+v", rec)
	}

	// outsideDir must be 100% untouched.
	outEntries, err := os.ReadDir(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(outEntries) != 1 || outEntries[0].Name() != "note.txt" {
		t.Fatalf("outsideDir was modified during FD-rooted commit: %v", outEntries)
	}
	gotOut, err := os.ReadFile(filepath.Join(outsideDir, "note.txt"))
	if err != nil || string(gotOut) != "outside-untouched" {
		t.Fatalf("outsideDir/note.txt was corrupted: got=%q err=%v", string(gotOut), err)
	}

	// The pinned inode (movedSub) received both the conflict copy and the new remote content.
	gotNew, err := os.ReadFile(filepath.Join(movedSub, "note.txt"))
	if err != nil || string(gotNew) != "new-remote-content" {
		t.Fatalf("expected pinned dir to receive new content, got=%q err=%v", string(gotNew), err)
	}
	conflictBase := filepath.Base(rec.ConflictCopy)
	gotOld, err := os.ReadFile(filepath.Join(movedSub, conflictBase))
	if err != nil || string(gotOld) != "original-local" {
		t.Fatalf("expected pinned dir to preserve conflict copy %q, got=%q err=%v", conflictBase, string(gotOld), err)
	}
}

func TestMoveToLocalTrashAtStaysPinnedToParentFDAfterPathSwap(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))

	localDir := filepath.Join(tmp, "GoogleDrive")
	outsideDir := filepath.Join(tmp, "outside")
	movedSub := filepath.Join(tmp, "moved-sub")

	if err := os.MkdirAll(filepath.Join(localDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "sub", "target.txt"), []byte("synced-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "target.txt"), []byte("outside-untouched"), 0o600); err != nil {
		t.Fatal(err)
	}

	rootInfo, err := os.Stat(localDir)
	if err != nil {
		t.Fatal(err)
	}
	expectedDirID := dirFSIdentity(rootInfo)

	parentFD, _, err := openVerifiedDirFD(localDir, expectedDirID, "sub", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(parentFD)

	// Swap localDir/sub with a symlink to outsideDir right before trashing via parentFD.
	if err := os.Rename(filepath.Join(localDir, "sub"), movedSub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(localDir, "sub")); err != nil {
		t.Fatal(err)
	}

	dest, err := moveToLocalTrashAt(parentFD, "target.txt", filepath.Join(localDir, "sub", "target.txt"), localDir, expectedDirID)
	if err != nil {
		t.Fatalf("moveToLocalTrashAt failed: %v", err)
	}

	// outsideDir/target.txt must remain completely untouched.
	gotOut, err := os.ReadFile(filepath.Join(outsideDir, "target.txt"))
	if err != nil || string(gotOut) != "outside-untouched" {
		t.Fatalf("outsideDir/target.txt was touched! got=%q err=%v", string(gotOut), err)
	}
	// The pinned file from movedSub should have been moved to Trash.
	if _, err := os.Stat(filepath.Join(movedSub, "target.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected pinned target.txt to be removed from movedSub, err=%v", err)
	}
	gotTrash, err := os.ReadFile(dest)
	if err != nil || string(gotTrash) != "synced-file" {
		t.Fatalf("expected trashed file content 'synced-file', got=%q err=%v", string(gotTrash), err)
	}
}
