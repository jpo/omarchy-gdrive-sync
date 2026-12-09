package systemd

import (
	"os"
	"path/filepath"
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

func TestResolveExecStartWithConfig(t *testing.T) {
	cmd := ResolveExecStartWithConfig("/tmp/my configs/100%.toml")
	if !strings.Contains(cmd, " daemon --config ") {
		t.Fatalf("expected daemon --config in %q", cmd)
	}
	if !strings.HasSuffix(cmd, `"/tmp/my configs/100%%.toml"`) {
		t.Fatalf("expected properly quoted and escaped config path in %q", cmd)
	}
}

func TestResolveExecStartFromUnit(t *testing.T) {
	newBin := "/home/user/.local/bin/gdrive-sync"

	cases := []struct {
		name   string
		unit   string
		want   string
		wantOK bool
	}{
		{
			name:   "preserves custom config path",
			unit:   "[Unit]\nDescription=test\n\n[Service]\nExecStart=/usr/bin/gdrive-sync daemon --config /custom/config.toml\n",
			want:   newBin + " daemon --config /custom/config.toml",
			wantOK: true,
		},
		{
			name:   "preserves quoted binary and escaped custom config path",
			unit:   "[Service]\nExecStart=\"/opt/my app/100%%/gdrive-sync\" daemon --config \"/tmp/my configs/100%%.toml\"\n",
			want:   newBin + ` daemon --config "/tmp/my configs/100%%.toml"`,
			wantOK: true,
		},
		{
			name:   "preserves equals syntax and extra flags",
			unit:   "[Service]\nExecStart=/usr/bin/gdrive-sync daemon -v --config='/custom/my config.toml'\n",
			want:   newBin + " daemon -v --config='/custom/my config.toml'",
			wantOK: true,
		},
		{
			name: "respects comments, sections, and ExecStart reset",
			unit: strings.Join([]string{
				"[Unit]",
				"ExecStart=/wrong/section daemon --config /nope.toml",
				"[Service]",
				"# ExecStart=/old/bin daemon --config /commented.toml",
				"ExecStart=/old/bin daemon --config /first.toml",
				"ExecStart=",
				"ExecStart=/usr/bin/gdrive-sync daemon --config /active.toml",
				"[Install]",
				"WantedBy=default.target",
			}, "\n"),
			want:   newBin + " daemon --config /active.toml",
			wantOK: true,
		},
		{
			name:   "handles line continuations",
			unit:   "[Service]\nExecStart=/usr/bin/gdrive-sync \\\n  daemon --config /multiline/config.toml\n",
			want:   newBin + " daemon --config /multiline/config.toml",
			wantOK: true,
		},
		{
			name:   "rejects non-daemon command",
			unit:   "[Service]\nExecStart=/usr/bin/gdrive-sync sync --config /custom.toml\n",
			wantOK: false,
		},
		{
			name:   "rejects unterminated quote",
			unit:   "[Service]\nExecStart=\"/usr/bin/gdrive-sync daemon --config /custom.toml\n",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := resolveExecStartFromUnit(tc.unit, newBin)
			if ok != tc.wantOK {
				t.Fatalf("resolveExecStartFromUnit ok=%v, want %v (got=%q)", ok, tc.wantOK, got)
			}
			if ok && got != tc.want {
				t.Fatalf("resolveExecStartFromUnit = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveExecStartPreservingExisting(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	// Without an existing unit, falls back to ResolveExecStart().
	if got, want := ResolveExecStartPreservingExisting(), ResolveExecStart(); got != want {
		t.Fatalf("without existing unit: got %q, want %q", got, want)
	}

	unitPath := GetUnitPath()
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := RenderUnitFile(`/old/bin/gdrive-sync daemon --config "/tmp/my configs/100%%.toml"`)
	if err := os.WriteFile(unitPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ResolveExecStartPreservingExisting()
	wantSuffix := ` daemon --config "/tmp/my configs/100%%.toml"`
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected preserved custom config suffix %q, got %q", wantSuffix, got)
	}
	if strings.HasPrefix(got, "/old/bin/gdrive-sync") {
		t.Fatalf("expected old binary path to be replaced, got %q", got)
	}
}
