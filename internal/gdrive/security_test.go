package gdrive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/models"
)

func TestHostAllowlistAndHTTPSPinning(t *testing.T) {
	allowed := []string{
		"https://www.googleapis.com/drive/v3/files",
		"https://oauth2.googleapis.com/token",
		"https://accounts.google.com/o/oauth2/v2/auth",
		"https://doc-0k-2s-docs.googleusercontent.com/docs/securesc/abc",
	}
	for _, u := range allowed {
		if err := validateGoogleEndpoint(u); err != nil {
			t.Fatalf("expected %q to be allowed, got %v", u, err)
		}
	}

	rejected := []string{
		"http://www.googleapis.com/drive/v3/files",
		"https://evil.example.com/drive/v3/files",
		"https://googleapis.com.evil.com/token",
		"https://127.0.0.1/drive/v3/files",
		"https://169.254.169.254/latest/meta-data",
	}
	for _, u := range rejected {
		if err := validateGoogleEndpoint(u); err == nil {
			t.Fatalf("expected %q to be rejected", u)
		}
	}
}

func TestRedirectStripsAuthorizationCrossHostAndRejectsUntrustedHost(t *testing.T) {
	hc := defaultHTTPClient(false)
	prevReq, _ := http.NewRequest(http.MethodGet, "https://www.googleapis.com/drive/v3/files/1?alt=media", nil)
	prevReq.Header.Set("Authorization", "Bearer secret-token")

	// Cross-host redirect to trusted googleusercontent.com must strip Authorization.
	trustedNext, _ := http.NewRequest(http.MethodGet, "https://doc-1.googleusercontent.com/dl", nil)
	trustedNext.Header.Set("Authorization", "Bearer secret-token")
	if err := hc.CheckRedirect(trustedNext, []*http.Request{prevReq}); err != nil {
		t.Fatalf("expected trusted redirect to succeed, got %v", err)
	}
	if trustedNext.Header.Get("Authorization") != "" {
		t.Fatal("Authorization header was not stripped on cross-host redirect")
	}

	// Redirect to untrusted host must be rejected.
	evilNext, _ := http.NewRequest(http.MethodGet, "https://attacker.example.com/steal", nil)
	if err := hc.CheckRedirect(evilNext, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected redirect to untrusted host to be rejected")
	}
}

func TestDownloadHardByteLimitEnforcement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("A", 1024)))
	}))
	defer srv.Close()

	client := newClientFromSession(&PersistedSession{
		ClientID:    "cid",
		AccessToken: "tok",
		Expiry:      time.Now().Add(time.Hour),
	}, t.TempDir(), ClientOptions{
		HTTPClient:         srv.Client(),
		APIBaseURL:         srv.URL,
		AllowTestEndpoints: true,
	})
	adapter := NewAdapter(client, 1)

	dest := filepath.Join(t.TempDir(), "oversized.bin")
	limit := int64(512)
	err := adapter.DownloadFile(context.Background(), models.RemoteItem{
		RelPath:  "oversized.bin",
		ItemType: models.ItemTypeFile,
		RemoteID: "big-1",
	}, dest, &limit)
	if err == nil || !strings.Contains(err.Error(), "max_file_size_mb") {
		t.Fatalf("expected download byte limit error, got %v", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatal("oversized partial download must not leave target file behind")
	}
}

func TestDesktopLinkSecurityValidation(t *testing.T) {
	valid, err := RenderDesktopLink("Quarterly\nExec=evil", "https://docs.google.com/document/d/abc/edit")
	if err != nil {
		t.Fatalf("expected valid desktop link, got %v", err)
	}
	if strings.Contains(string(valid), "\nExec=") {
		t.Fatalf("newline injection not sanitized in desktop file:\n%s", string(valid))
	}

	for _, badURL := range []string{
		"http://docs.google.com/document/d/abc",
		"javascript:alert(1)",
		"https://evil.example.com/phish",
		"https://docs.google.com/doc\nExec=evil",
	} {
		if _, err := RenderDesktopLink("Doc", badURL); err == nil {
			t.Fatalf("expected unsafe URL %q to be rejected", badURL)
		}
	}
}

func TestLoadOAuthCredentialsFromFile(t *testing.T) {
	tmp := t.TempDir()
	validPath := filepath.Join(tmp, "credentials.json")
	raw := `{"installed":{"client_id":"123.apps.googleusercontent.com","client_secret":"sec-abc","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token"}}`
	if err := os.WriteFile(validPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := LoadOAuthCredentialsFromFile(validPath)
	if err != nil {
		t.Fatalf("LoadOAuthCredentialsFromFile failed: %v", err)
	}
	if creds.ClientID != "123.apps.googleusercontent.com" || creds.ClientSecret != "sec-abc" {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	badPath := filepath.Join(tmp, "bad.json")
	_ = os.WriteFile(badPath, []byte(`{"installed":{}}`), 0o600)
	if _, err := LoadOAuthCredentialsFromFile(badPath); err == nil {
		t.Fatal("expected error for missing client_id")
	}
}

func TestReadSecretFrom1PasswordValidation(t *testing.T) {
	if _, err := ReadSecretFrom1Password(context.Background(), "not-an-op-ref"); err == nil {
		t.Fatal("expected non-op:// reference to be rejected")
	}
	if _, err := ReadSecretFrom1Password(context.Background(), "op://vault/item/sec\nret"); err == nil {
		t.Fatal("expected control character in op:// reference to be rejected")
	}
}

func TestAdapterDownloadToFileStreamsDirectlyIntoFD(t *testing.T) {
	payload := []byte("hello pinned descriptor")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drive/v3/files/file-pinned" && r.URL.Query().Get("alt") == "media" {
			_, _ = w.Write(payload)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := newClientFromSession(&PersistedSession{
		ClientID:    "cid",
		AccessToken: "tok",
		Expiry:      time.Now().Add(time.Hour),
	}, t.TempDir(), ClientOptions{
		HTTPClient:         srv.Client(),
		APIBaseURL:         srv.URL,
		AllowTestEndpoints: true,
	})
	adapter := NewAdapter(client, 1)

	f, err := os.CreateTemp(t.TempDir(), "staged-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	err = adapter.DownloadToFile(context.Background(), models.RemoteItem{
		RelPath:  "pinned.txt",
		ItemType: models.ItemTypeFile,
		RemoteID: "file-pinned",
		Size:     int64(len(payload)),
	}, f, nil)
	if err != nil {
		t.Fatalf("DownloadToFile failed: %v", err)
	}
	got, err := os.ReadFile(f.Name())
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected DownloadToFile content: got=%q err=%v", string(got), err)
	}
}

func TestFindAndImportOAuthCredentialsSecurity(t *testing.T) {
	tmp := t.TempDir()
	downloads := filepath.Join(tmp, "Downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatal(err)
	}

	validJSON := `{"installed":{"client_id":"123.apps.googleusercontent.com","client_secret":"sec-abc","auth_uri":"https://accounts.google.com/o/oauth2/auth","token_uri":"https://oauth2.googleapis.com/token"}}`
	evilJSON := `{"installed":{"client_id":"123.apps.googleusercontent.com","client_secret":"sec-abc","auth_uri":"https://evil.example.com/auth","token_uri":"https://oauth2.googleapis.com/token"}}`

	validFile := filepath.Join(downloads, "client_secret_123.apps.googleusercontent.com.json")
	evilFile := filepath.Join(downloads, "client_secret_evil.json")
	unrelatedFile := filepath.Join(downloads, "notes.json")
	outsideFile := filepath.Join(tmp, "outside.json")
	symlinkFile := filepath.Join(downloads, "client_secret_sym.json")

	_ = os.WriteFile(validFile, []byte(validJSON), 0o644)
	_ = os.WriteFile(evilFile, []byte(evilJSON), 0o644)
	_ = os.WriteFile(unrelatedFile, []byte(`{"hello":"world"}`), 0o644)
	_ = os.WriteFile(outsideFile, []byte(validJSON), 0o600)
	_ = os.Symlink(outsideFile, symlinkFile)

	found := FindDownloadedOAuthCredentials(downloads)
	if len(found) != 1 || found[0] != validFile {
		t.Fatalf("expected only valid non-symlink credentials JSON, got %v", found)
	}

	dest := filepath.Join(tmp, "cfg", "credentials.json")
	// Symlink source must be rejected by ImportOAuthCredentials.
	if _, _, err := ImportOAuthCredentials(symlinkFile, dest, false); err == nil {
		t.Fatal("expected symlink source to be rejected")
	}
	// Untrusted auth_uri must be rejected by ImportOAuthCredentials.
	if _, _, err := ImportOAuthCredentials(evilFile, dest, false); err == nil {
		t.Fatal("expected untrusted auth_uri to be rejected")
	}

	saved, creds, err := ImportOAuthCredentials(validFile, dest, true)
	if err != nil {
		t.Fatalf("ImportOAuthCredentials failed: %v", err)
	}
	if saved != dest || creds.ClientID != "123.apps.googleusercontent.com" {
		t.Fatalf("unexpected import result: saved=%q creds=%+v", saved, creds)
	}
	fi, err := os.Stat(dest)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on imported credentials, got %v err=%v", fi.Mode().Perm(), err)
	}
	if _, err := os.Stat(validFile); !os.IsNotExist(err) {
		t.Fatalf("expected source file in Downloads to be removed when removeSource=true")
	}
}
