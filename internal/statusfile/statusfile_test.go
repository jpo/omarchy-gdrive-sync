package statusfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

func TestWriteReadAndPermissions(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status.json")

	got, err := Read(p)
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil) for missing file, got (%+v, %v)", got, err)
	}

	in := LiveStatus{
		State:          "syncing",
		Phase:          "transfer",
		Progress:       "Syncing 1/3: plan.md",
		AccountEmail:   "alice@gmail.com",
		LocalDir:       "/home/alice/GoogleDrive",
		TrackedFiles:   42,
		TrackedFolders: 5,
		LastRun: &state.SyncRunInfo{
			StartedAt:  1000,
			FinishedAt: 1005,
			Status:     "ok",
			Uploaded:   2,
		},
	}
	if err := Write(p, in); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", fi.Mode().Perm())
	}

	got, err = Read(p)
	if err != nil || got == nil {
		t.Fatalf("Read failed: got=%+v err=%v", got, err)
	}
	if got.State != "syncing" || got.AccountEmail != "alice@gmail.com" || got.TrackedFiles != 42 {
		t.Fatalf("unexpected LiveStatus: %+v", got)
	}
	if got.PID != os.Getpid() || got.UpdatedAt <= 0 {
		t.Fatalf("expected default PID and UpdatedAt, got %+v", got)
	}
}

func TestNormalizeStaleSyncingPID(t *testing.T) {
	stale := &LiveStatus{
		State:    "syncing",
		Phase:    "transfer",
		Progress: "Syncing 1/2",
		PID:      99999999,
		LastRun:  &state.SyncRunInfo{Status: "auth_required"},
	}
	norm := Normalize(stale)
	if norm.State != "auth_required" || norm.Phase != "" || norm.Progress != "" {
		t.Fatalf("expected stale syncing to normalize to auth_required, got %+v", norm)
	}

	live := &LiveStatus{
		State: "syncing",
		PID:   os.Getpid(),
	}
	if Normalize(live).State != "syncing" {
		t.Fatalf("expected live PID to remain syncing")
	}
}
