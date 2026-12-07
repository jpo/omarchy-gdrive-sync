package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/engine"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/notify"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

type stubBackend struct{}

func (stubBackend) About(context.Context) (models.AccountInfo, error) {
	return models.AccountInfo{Email: "u@example.com", PermissionID: "p1"}, nil
}
func (stubBackend) GetRootID(context.Context) (string, error) { return "root", nil }
func (stubBackend) FetchFullTreeNodes(context.Context, []string, func(int, int, string)) (string, []state.CachedRemoteNode, string, error) {
	return "root", nil, "tok-1", nil
}
func (stubBackend) FetchChanges(context.Context, string) ([]state.CachedRemoteNode, []string, string, error) {
	return nil, nil, "tok-2", nil
}
func (stubBackend) DownloadFile(context.Context, models.RemoteItem, string, *int64) error { return nil }
func (stubBackend) UploadFile(context.Context, string, string, string, *models.RemoteItem) (models.RemoteItem, error) {
	return models.RemoteItem{}, nil
}
func (stubBackend) Mkdir(context.Context, string, string) (models.RemoteItem, error) {
	return models.RemoteItem{}, nil
}
func (stubBackend) Delete(context.Context, models.RemoteItem, bool) error { return nil }

func TestDaemonTransientNetworkBackoffAndAuthRecording(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "drive")
	cfg.PollIntervalSeconds = 120
	cfg.NotifyOnAuthRequired = false
	cfg.NotifyOnError = false
	cfg.Normalize()

	var mode atomic.Int32 // 0 = net error, 1 = auth error, 2 = ok
	d := New(cfg, Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		Notifier:    notify.New("gdrive-sync-test", time.Hour),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			switch mode.Load() {
			case 0:
				return nil, &net.DNSError{Err: "temporary failure", IsTemporary: true}
			case 1:
				return nil, &models.AuthRequiredError{Msg: "invalid_grant"}
			default:
				return stubBackend{}, nil
			}
		},
	})

	ok, backoff1 := d.RunOnce(context.Background())
	if ok || backoff1 != 10*time.Second {
		t.Fatalf("expected attempt 1 transient backoff 10s, got ok=%v backoff=%v", ok, backoff1)
	}
	ok, backoff2 := d.RunOnce(context.Background())
	if ok || backoff2 != 20*time.Second {
		t.Fatalf("expected attempt 2 transient backoff 20s, got ok=%v backoff=%v", ok, backoff2)
	}

	mode.Store(1)
	ok, backoffAuth := d.RunOnce(context.Background())
	if ok || backoffAuth < 900*time.Second {
		t.Fatalf("expected auth backoff >= 900s, got ok=%v backoff=%v", ok, backoffAuth)
	}
	st, err := state.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	lastRun, _ := st.GetLastRun()
	_ = st.Close()
	if lastRun == nil || lastRun.Status != "auth_required" {
		t.Fatalf("expected auth_required run recorded, got %+v", lastRun)
	}

	mode.Store(2)
	ok, nextInt := d.RunOnce(context.Background())
	if !ok || nextInt != 120*time.Second {
		t.Fatalf("expected ok with 120s poll interval, got ok=%v next=%v", ok, nextInt)
	}
}

func TestDaemonRefusesMissingRootWithPopulatedState(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "state.db")
	st, err := state.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(state.SyncRecord{RelPath: "a.txt", ItemType: models.ItemTypeFile}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "missing-drive")
	d := New(cfg, Options{
		StateDBPath: dbPath,
		LockPath:    filepath.Join(tmp, "sync.lock"),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			return stubBackend{}, nil
		},
	})
	if err := d.RunForever(context.Background(), false); err == nil {
		t.Fatal("expected RunForever to fail closed when local_dir is missing and state.db has tracked items")
	}
	if _, err := os.Stat(cfg.LocalDir); !os.IsNotExist(err) {
		t.Fatal("daemon must not recreate missing local_dir")
	}
}

func TestDaemonImmediateSyncAndCleanStop(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.LocalDir = filepath.Join(tmp, "drive")
	cfg.PollIntervalSeconds = 300
	cfg.DebounceSeconds = 1
	cfg.Normalize()

	var syncCalls atomic.Int32
	d := New(cfg, Options{
		StateDBPath: filepath.Join(tmp, "state.db"),
		LockPath:    filepath.Join(tmp, "sync.lock"),
		RemoteFactory: func(context.Context, config.SyncConfig) (engine.RemoteDriveBackend, error) {
			syncCalls.Add(1)
			return stubBackend{}, nil
		},
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- d.RunForever(context.Background(), false)
	}()

	// Wait for initial sync, trigger SIGUSR1-equivalent immediate sync, then stop.
	deadline := time.Now().Add(5 * time.Second)
	for syncCalls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syncCalls.Load() < 1 {
		t.Fatal("daemon did not run initial sync")
	}
	d.RequestImmediateSync()
	for syncCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syncCalls.Load() < 2 {
		t.Fatal("daemon did not honor RequestImmediateSync")
	}
	d.RequestStop()
	if err := <-errCh; err != nil {
		t.Fatalf("RunForever returned error on clean stop: %v", err)
	}
}
