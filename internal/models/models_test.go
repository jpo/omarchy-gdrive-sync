package models

import (
	"errors"
	"testing"
	"time"
)

func TestItemTypeHelpers(t *testing.T) {
	if !ItemTypeWorkspaceLink.IsWorkspace() || !ItemTypeWorkspaceExport.IsWorkspace() {
		t.Fatal("workspace types should report IsWorkspace() == true")
	}
	if ItemTypeFile.IsWorkspace() || ItemTypeFolder.IsWorkspace() {
		t.Fatal("file and folder should report IsWorkspace() == false")
	}
	if !ItemTypeFile.IsFileLike() || !ItemTypeWorkspaceLink.IsFileLike() || !ItemTypeWorkspaceExport.IsFileLike() {
		t.Fatal("file and workspace types should report IsFileLike() == true")
	}
	if ItemTypeFolder.IsFileLike() {
		t.Fatal("folder should report IsFileLike() == false")
	}
}

func TestErrorUnwrapping(t *testing.T) {
	authErr := &AuthRequiredError{Msg: "expired"}
	if !errors.Is(authErr, ErrAuthRequired) || !errors.Is(authErr, ErrGDriveSync) {
		t.Fatal("AuthRequiredError must unwrap to ErrAuthRequired and ErrGDriveSync")
	}
	rateErr := &RateLimitError{Msg: "slow down", RetryAfter: 5 * time.Second}
	if !errors.Is(rateErr, ErrRateLimited) || !errors.Is(rateErr, ErrGDriveSync) {
		t.Fatal("RateLimitError must unwrap to ErrRateLimited and ErrGDriveSync")
	}
	quotaErr := &QuotaExceededError{Msg: "full"}
	if !errors.Is(quotaErr, ErrQuotaExceeded) || !errors.Is(quotaErr, ErrGDriveSync) {
		t.Fatal("QuotaExceededError must unwrap to ErrQuotaExceeded and ErrGDriveSync")
	}
}

func TestSyncResultHasChangesAndMerge(t *testing.T) {
	var total SyncResult
	if total.HasChanges() {
		t.Fatal("empty SyncResult should not report HasChanges")
	}
	sub := &SyncResult{
		Uploaded: []string{"a.txt"},
		Skipped:  []ItemNote{{RelPath: "b.txt", Message: "skip"}},
	}
	total.Merge(sub)
	if !total.HasChanges() || len(total.Uploaded) != 1 || len(total.Skipped) != 1 {
		t.Fatalf("unexpected merged result: %+v", total)
	}
}
