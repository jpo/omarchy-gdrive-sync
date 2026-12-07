package systemd

import (
	"strings"
	"testing"
)

func TestRenderUnitFileHardeningAndInjectionPrevention(t *testing.T) {
	unit := RenderUnitFile("/usr/local/bin/gdrive-sync daemon\nExecStartPost=/bin/evil")
	if strings.Contains(unit, "\nExecStartPost=") {
		t.Fatalf("newline injection was not neutralized:\n%s", unit)
	}
	for _, want := range []string{
		"Description=Google Drive Two-Way Sync Daemon",
		"UMask=0077",
		"NoNewPrivileges=yes",
		"RestrictSUIDSGID=yes",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit file missing %q:\n%s", want, unit)
		}
	}
}

func TestFormatSystemdBinary(t *testing.T) {
	if got := formatSystemdBinary("/home/user/bin/gdrive-sync"); got != "/home/user/bin/gdrive-sync" {
		t.Fatalf("unexpected simple path: %q", got)
	}
	if got := formatSystemdBinary(`/home/my user/100%/gdrive-sync`); got != `"/home/my user/100%%/gdrive-sync"` {
		t.Fatalf("unexpected escaped path: %q", got)
	}
}

func TestParseJournalJSONLines(t *testing.T) {
	raw := []byte(strings.Join([]string{
		`{"__REALTIME_TIMESTAMP":"1700000100000000","PRIORITY":"6","MESSAGE":"time=2026-12-06T12:00:00Z level=INFO msg=\"sync finished\" uploaded=1"}`,
		`{"__REALTIME_TIMESTAMP":"1700000200000000","PRIORITY":"6","MESSAGE":"time=2026-12-06T12:01:00Z level=ERROR msg=\"auth expired\""}`,
		`{"__REALTIME_TIMESTAMP":"1700000300000000","PRIORITY":"4","MESSAGE":[119,97,114,110]}`,
		`not-valid-json`,
	}, "\n"))

	entries := ParseJournalJSONLines(raw)
	if len(entries) != 3 {
		t.Fatalf("expected 3 parsed entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Level != "info" || entries[0].Timestamp != 1700000100 {
		t.Fatalf("unexpected entry[0]: %+v", entries[0])
	}
	if entries[1].Level != "error" {
		t.Fatalf("expected error level from slog prefix, got %+v", entries[1])
	}
	if entries[2].Level != "warn" || entries[2].Message != "warn" {
		t.Fatalf("unexpected byte-array message entry[2]: %+v", entries[2])
	}
}
