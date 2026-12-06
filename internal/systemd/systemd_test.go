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
