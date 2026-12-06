package notify

import (
	"testing"
	"time"
)

func TestSanitizeNotificationText(t *testing.T) {
	got := sanitizeNotificationText("<b>Alert & Warning</b>\x1b[31m\nnext", 100)
	if got != "&lt;b&gt;Alert &amp; Warning&lt;/b&gt; [31m next" {
		t.Fatalf("unexpected sanitized text: %q", got)
	}
	truncated := sanitizeNotificationText("abcdefghij", 5)
	if truncated != "abcde..." {
		t.Fatalf("unexpected truncated text: %q", truncated)
	}
}

func TestNotifierRateLimit(t *testing.T) {
	n := New("", time.Hour)
	if n.AppName != "gdrive-sync" {
		t.Fatalf("expected default AppName gdrive-sync, got %q", n.AppName)
	}
	// Pre-populate lastSent so Send returns false without invoking external binary.
	n.lastSent["k"] = time.Now()
	if n.Send("title", "body", UrgencyNormal, "k") {
		t.Fatal("expected rate-limited notification to return false")
	}
}
