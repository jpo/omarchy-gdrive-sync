package gdrive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/ignore"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

func TestGeneratePKCE(t *testing.T) {
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		t.Fatal(err)
	}
	if len(verifier) < 43 {
		t.Fatalf("verifier too short: %d", len(verifier))
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != want {
		t.Fatalf("PKCE challenge mismatch: got %q want %q", challenge, want)
	}
}

func TestPerformInteractiveLoginPKCE(t *testing.T) {
	var receivedVerifier string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if r.Form.Get("grant_type") != "authorization_code" {
				http.Error(w, "bad grant_type", 400)
				return
			}
			if r.Form.Get("code") != "test-auth-code" {
				http.Error(w, "bad code", 400)
				return
			}
			receivedVerifier = r.Form.Get("code_verifier")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-1",
				"refresh_token": "refresh-1",
				"expires_in":    3600,
				"token_type":    "Bearer",
				"scope":         DriveScope,
			})
		case "/drive/v3/about":
			if r.Header.Get("Authorization") != "Bearer access-1" {
				http.Error(w, "unauthorized", 401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"displayName":  "Alice",
					"emailAddress": "alice@example.com",
					"permissionId": "perm-42",
				},
				"storageQuota": map[string]any{
					"limit":        "16106127360",
					"usage":        "1024",
					"usageInDrive": "512",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sessDir := filepath.Join(t.TempDir(), "session")
	var capturedChallenge string
	sess, err := PerformInteractiveLogin(context.Background(), LoginOptions{
		Credentials: OAuthCredentials{
			ClientID:     "cid-1",
			ClientSecret: "csec-1",
			AuthURI:      srv.URL + "/auth",
			TokenURI:     srv.URL + "/token",
		},
		SessionDir:         sessDir,
		APIBaseURL:         srv.URL,
		AllowTestEndpoints: true,
		HTTPClient:         srv.Client(),
		Out:                &bytes.Buffer{},
		OpenBrowser: func(authURL string) error {
			u, err := url.Parse(authURL)
			if err != nil {
				return err
			}
			q := u.Query()
			capturedChallenge = q.Get("code_challenge")
			redirectURI := q.Get("redirect_uri")
			stateParam := q.Get("state")
			// Simulate browser callback asynchronously.
			go func() {
				cbURL := fmt.Sprintf("%s?code=test-auth-code&state=%s", redirectURI, url.QueryEscape(stateParam))
				resp, err := http.Get(cbURL)
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
		CallbackTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("PerformInteractiveLogin failed: %v", err)
	}
	if sess.AccountEmail != "alice@example.com" || sess.PermissionID != "perm-42" {
		t.Fatalf("unexpected account info in session: %+v", sess)
	}
	if sess.RefreshToken != "refresh-1" {
		t.Fatalf("unexpected refresh token: %q", sess.RefreshToken)
	}
	// Verify S256 PKCE verifier matched challenge.
	sum := sha256.Sum256([]byte(receivedVerifier))
	if got := base64.RawURLEncoding.EncodeToString(sum[:]); got != capturedChallenge {
		t.Fatalf("PKCE S256 mismatch: verifier hash %q != challenge %q", got, capturedChallenge)
	}
	// Verify session file persisted with 0600 permissions.
	info, err := os.Stat(SessionFilePath(sessDir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 on oauth.json, got %o", info.Mode().Perm())
	}
}

func TestTokenRefreshAndRetryBehavior(t *testing.T) {
	var refreshCalls atomic.Int32
	var apiCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			n := refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("fresh-token-%d", n),
				"expires_in":   3600,
				"token_type":   "Bearer",
			})
		case "/drive/v3/files/root":
			c := apiCalls.Add(1)
			if c == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    429,
						"message": "rate limit",
						"errors":  []map[string]any{{"reason": "rateLimitExceeded"}},
					},
				})
				return
			}
			if r.Header.Get("Authorization") != "Bearer fresh-token-1" {
				http.Error(w, "bad token", 401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-abc"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sessDir := filepath.Join(t.TempDir(), "session")
	initial := &PersistedSession{
		ClientID:     "cid",
		ClientSecret: "csec",
		AccessToken:  "expired-token",
		RefreshToken: "ref-tok",
		Expiry:       time.Now().Add(-time.Hour),
		TokenURI:     srv.URL + "/token",
		Generation:   "gen-1",
	}
	if err := SaveSession(sessDir, initial); err != nil {
		t.Fatal(err)
	}

	client, err := NewClient(sessDir, ClientOptions{
		HTTPClient:         srv.Client(),
		APIBaseURL:         srv.URL,
		AllowTestEndpoints: true,
		RetrySleep:         func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	adapter := NewAdapter(client, 2)

	// Run concurrent GetRootID calls; token refresh must only happen once.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := adapter.GetRootID(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if id != "root-abc" {
				errs <- fmt.Errorf("unexpected root id %q", id)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 token refresh, got %d", refreshCalls.Load())
	}
}

func TestChangesAPIDeltasAndErrorClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/changes":
			tok := r.URL.Query().Get("pageToken")
			switch tok {
			case "tok-1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "tok-2",
					"changes": []map[string]any{
						{
							"fileId": "f1",
							"file": map[string]any{
								"id":       "f1",
								"name":     "hello.txt",
								"mimeType": "text/plain",
								"parents":  []string{"root-1"},
								"size":     "5",
								"version":  "2",
							},
						},
					},
				})
			case "tok-2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"newStartPageToken": "tok-3",
					"changes": []map[string]any{
						{"fileId": "f2", "removed": true},
						{
							"fileId": "f3",
							"file": map[string]any{
								"id":      "f3",
								"trashed": true,
							},
						},
					},
				})
			case "expired":
				w.WriteHeader(http.StatusGone)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"code": 410, "message": "pageToken expired"},
				})
			}
		case "/drive/v3/files/quota-fail":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    403,
					"message": "Drive storage full",
					"errors":  []map[string]any{{"reason": "storageQuotaExceeded"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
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
		MaxRetries:         1,
		RetrySleep:         func(context.Context, time.Duration) error { return nil },
	})
	adapter := NewAdapter(client, 2)

	upserts, deletes, nextTok, err := adapter.FetchChanges(context.Background(), "tok-1")
	if err != nil {
		t.Fatalf("FetchChanges failed: %v", err)
	}
	if nextTok != "tok-3" {
		t.Fatalf("expected nextTok=tok-3, got %q", nextTok)
	}
	if len(upserts) != 1 || upserts[0].RemoteID != "f1" {
		t.Fatalf("unexpected upserts: %+v", upserts)
	}
	if len(deletes) != 2 {
		t.Fatalf("expected 2 deletes (removed + trashed), got %v", deletes)
	}

	_, _, _, err = adapter.FetchChanges(context.Background(), "expired")
	if !errors.Is(err, models.ErrChangeTokenExpired) {
		t.Fatalf("expected ErrChangeTokenExpired, got %v", err)
	}

	_, err = adapter.GetFileMetadata(context.Background(), "quota-fail")
	if !errors.Is(err, models.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
}

func TestResumableUploadChunkingAndOptimisticConcurrency(t *testing.T) {
	var received bytes.Buffer
	var chunkCount int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/drive/v3/files/existing-1" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "existing-1",
				"version": "9",
				"trashed": false,
			})
		case r.URL.Path == "/upload/drive/v3/files" && r.URL.Query().Get("uploadType") == "multipart":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "small-1",
				"name":     "small.txt",
				"mimeType": "text/plain",
				"parents":  []string{"root-1"},
				"size":     "3",
				"version":  "1",
			})
		case r.URL.Path == "/upload/drive/v3/files" && r.URL.Query().Get("uploadType") == "resumable":
			w.Header().Set("Location", srv.URL+"/upload-session/abc")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/upload-session/abc" && r.Method == http.MethodPut:
			chunkCount++
			chunk, _ := io.ReadAll(r.Body)
			received.Write(chunk)
			if chunkCount < 3 {
				w.WriteHeader(http.StatusPermanentRedirect) // 308
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "uploaded-1",
				"name":     "big.bin",
				"mimeType": "application/octet-stream",
				"parents":  []string{"root-1"},
				"size":     fmt.Sprintf("%d", received.Len()),
				"version":  "1",
			})
		default:
			http.NotFound(w, r)
		}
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
	adapter := NewAdapter(client, 2)
	adapter.MultipartThreshold = 5 // <=5 uses multipart, >5 uses resumable
	adapter.ResumableChunkSize = 4 // 10 bytes -> 4 + 4 + 2 = 3 chunks

	tmpDir := t.TempDir()
	smallFile := filepath.Join(tmpDir, "small.txt")
	if err := os.WriteFile(smallFile, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	smallItem, err := adapter.UploadFile(context.Background(), "small.txt", smallFile, "root-1", nil)
	if err != nil {
		t.Fatalf("multipart UploadFile failed: %v", err)
	}
	if smallItem.RemoteID != "small-1" {
		t.Fatalf("unexpected multipart item: %+v", smallItem)
	}

	localFile := filepath.Join(tmpDir, "big.bin")
	payload := []byte("0123456789")
	if err := os.WriteFile(localFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	item, err := adapter.UploadFile(context.Background(), "big.bin", localFile, "root-1", nil)
	if err != nil {
		t.Fatalf("resumable UploadFile failed: %v", err)
	}
	if chunkCount != 3 || !bytes.Equal(received.Bytes(), payload) {
		t.Fatalf("unexpected chunking: count=%d payload=%q", chunkCount, received.String())
	}
	if item.RemoteID != "uploaded-1" || item.Size != 10 {
		t.Fatalf("unexpected uploaded RemoteItem: %+v", item)
	}

	// Optimistic concurrency check: stale version 5 vs live version 9 must return ErrRemoteChanged.
	_, err = adapter.UploadFile(context.Background(), "big.bin", localFile, "root-1", &models.RemoteItem{
		RemoteID: "existing-1",
		Version:  5,
	})
	if !errors.Is(err, models.ErrRemoteChanged) {
		t.Fatalf("expected ErrRemoteChanged, got %v", err)
	}
}

func TestBuildRemoteTreeDuplicatesWorkspaceAndUnsafeNames(t *testing.T) {
	trackedID := "dup-1"
	baseline := map[string]state.SyncRecord{
		"dup.txt": {RelPath: "dup.txt", ItemType: models.ItemTypeFile, RemoteID: &trackedID},
	}
	nodes := map[string]state.CachedRemoteNode{
		"dup-1":    {RemoteID: "dup-1", ParentID: "root", Name: "dup.txt", MimeType: "text/plain", Size: 10},
		"dup-2":    {RemoteID: "dup-2", ParentID: "root", Name: "dup.txt", MimeType: "text/plain", Size: 20},
		"col-1":    {RemoteID: "col-1", ParentID: "root", Name: "untracked.txt", MimeType: "text/plain"},
		"col-2":    {RemoteID: "col-2", ParentID: "root", Name: "untracked.txt", MimeType: "text/plain"},
		"bad-1":    {RemoteID: "bad-1", ParentID: "root", Name: "evil/path.txt", MimeType: "text/plain"},
		"sc-1":     {RemoteID: "sc-1", ParentID: "root", Name: "my-shortcut", MimeType: MimeTypeShortcut},
		"doc-1":    {RemoteID: "doc-1", ParentID: "root", Name: "Plan", MimeType: MimeTypeDoc, WebViewLink: "https://docs.google.com/document/d/doc-1/edit"},
		"form-1":   {RemoteID: "form-1", ParentID: "root", Name: "Survey", MimeType: MimeTypeForm, WebViewLink: "https://docs.google.com/forms/d/form-1/edit"},
	}
	filter := ignore.New(nil, nil)

	// Mode: skip
	items, skipped := BuildRemoteTree("root", nodes, filter, config.WorkspaceSkip, baseline)
	if items["dup.txt"].RemoteID != "dup-1" {
		t.Fatalf("expected tracked duplicate dup-1 to win, got %+v", items["dup.txt"])
	}
	if _, ok := items["untracked.txt"]; ok {
		t.Fatal("untracked duplicate sibling should have been skipped")
	}
	if _, ok := items["Plan.gdoc.desktop"]; ok {
		t.Fatal("workspace doc should be skipped in skip mode")
	}
	if len(skipped) < 3 {
		t.Fatalf("expected skipped notes for bad name, tracked dup, and untracked dup, got %+v", skipped)
	}

	// Mode: link
	itemsLink, _ := BuildRemoteTree("root", nodes, filter, config.WorkspaceLink, baseline)
	linkItem, ok := itemsLink["Plan.gdoc.desktop"]
	if !ok || linkItem.ItemType != models.ItemTypeWorkspaceLink {
		t.Fatalf("expected Plan.gdoc.desktop workspace_link, got %+v", itemsLink)
	}

	// Mode: export
	itemsExport, skippedExport := BuildRemoteTree("root", nodes, filter, config.WorkspaceExport, baseline)
	expItem, ok := itemsExport["Plan.docx"]
	if !ok || expItem.ItemType != models.ItemTypeWorkspaceExport || expItem.ExportMimeType == "" {
		t.Fatalf("expected Plan.docx workspace_export, got %+v", itemsExport)
	}
	if _, ok := itemsExport["Survey"]; ok {
		t.Fatal("Google Forms cannot be exported and should be skipped")
	}
	foundFormSkip := false
	for _, s := range skippedExport {
		if s.RelPath == "Survey" {
			foundFormSkip = true
		}
	}
	if !foundFormSkip {
		t.Fatalf("expected skip note for non-exportable Survey form, got %+v", skippedExport)
	}
}

func TestDeleteFolderNotEmptyGuard(t *testing.T) {
	var patched bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
			if strings.Contains(r.URL.Query().Get("q"), "nonempty-dir") {
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{{"id": "child-1"}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{}})
		case r.Method == http.MethodPatch && r.URL.Path == "/drive/v3/files/empty-dir":
			patched = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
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

	err := adapter.Delete(context.Background(), models.RemoteItem{
		RelPath:  "Dir",
		ItemType: models.ItemTypeFolder,
		RemoteID: "nonempty-dir",
	}, true)
	if !errors.Is(err, models.ErrRemoteFolderNotEmpty) {
		t.Fatalf("expected ErrRemoteFolderNotEmpty, got %v", err)
	}

	if err := adapter.Delete(context.Background(), models.RemoteItem{
		RelPath:  "Empty",
		ItemType: models.ItemTypeFolder,
		RemoteID: "empty-dir",
	}, true); err != nil {
		t.Fatalf("expected empty dir trash to succeed, got %v", err)
	}
	if !patched {
		t.Fatal("expected PATCH trashed=true for empty-dir")
	}
}

func TestOAuthStateMismatchRevokeAndIncludeFoldersScan(t *testing.T) {
	var revokedToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/revoke":
			_ = r.ParseForm()
			revokedToken = r.Form.Get("token")
			w.WriteHeader(http.StatusOK)
		case "/drive/v3/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "tok-init"})
		case "/drive/v3/files/root":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id"})
		case "/drive/v3/files":
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "'root-id' in parents") && strings.Contains(q, "name = 'Work'"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{{
						"id":       "work-id",
						"name":     "Work",
						"mimeType": MimeTypeFolder,
						"parents":  []string{"root-id"},
					}},
				})
			case strings.Contains(q, "'work-id' in parents"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"files": []map[string]any{{
						"id":       "doc-id",
						"name":     "report.pdf",
						"mimeType": "application/pdf",
						"parents":  []string{"work-id"},
						"size":     "123",
					}},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. CSRF state mismatch in interactive loopback login must fail.
	_, err := PerformInteractiveLogin(context.Background(), LoginOptions{
		Credentials: OAuthCredentials{
			ClientID: "cid",
			AuthURI:  srv.URL + "/auth",
			TokenURI: srv.URL + "/token",
		},
		SessionDir:         t.TempDir(),
		APIBaseURL:         srv.URL,
		AllowTestEndpoints: true,
		HTTPClient:         srv.Client(),
		Out:                &bytes.Buffer{},
		OpenBrowser: func(authURL string) error {
			u, _ := url.Parse(authURL)
			redir := u.Query().Get("redirect_uri")
			go func() {
				resp, gerr := http.Get(redir + "?code=abc&state=wrong-state")
				if gerr == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
		CallbackTimeout: 3 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "state mismatch") {
		t.Fatalf("expected CSRF state mismatch error, got %v", err)
	}

	// 2. Token revocation sends token to revoke endpoint.
	if err := RevokeToken(context.Background(), srv.Client(), srv.URL+"/revoke", "refresh-xyz", true); err != nil {
		t.Fatalf("RevokeToken failed: %v", err)
	}
	if revokedToken != "refresh-xyz" {
		t.Fatalf("expected revoked token refresh-xyz, got %q", revokedToken)
	}

	// 3. Targeted include_folders scan returns only Work and its descendants.
	client := newClientFromSession(&PersistedSession{
		ClientID:    "cid",
		AccessToken: "tok",
		Expiry:      time.Now().Add(time.Hour),
	}, t.TempDir(), ClientOptions{
		HTTPClient:         srv.Client(),
		APIBaseURL:         srv.URL,
		AllowTestEndpoints: true,
	})
	adapter := NewAdapter(client, 2)
	rootID, nodes, tok, err := adapter.FetchFullTreeNodes(context.Background(), []string{"Work"}, nil)
	if err != nil {
		t.Fatalf("FetchFullTreeNodes(includeFolders) failed: %v", err)
	}
	if rootID != "root-id" || tok != "tok-init" || len(nodes) != 2 {
		t.Fatalf("unexpected targeted scan result: root=%q tok=%q nodes=%+v", rootID, tok, nodes)
	}
}
