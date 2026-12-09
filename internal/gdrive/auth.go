package gdrive

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jpo/omarchy-gdrive-sync/internal/models"
)

// GeneratePKCE produces a RFC 7636 code_verifier and S256 code_challenge.
func GeneratePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// GenerateState produces a cryptographically random OAuth CSRF state nonce.
func GenerateState() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// BuildAuthURL constructs the Google OAuth 2.0 authorization URL with PKCE S256 and offline refresh access.
func BuildAuthURL(creds OAuthCredentials, redirectURI, state, codeChallenge, loginHint string) string {
	creds = creds.withDefaults()
	u, err := url.Parse(creds.AuthURI)
	if err != nil {
		u, _ = url.Parse(DefaultAuthURI)
	}
	q := u.Query()
	q.Set("client_id", creds.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", DriveScope)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	if strings.TrimSpace(loginHint) != "" {
		q.Set("login_hint", strings.TrimSpace(loginHint))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// LoginOptions configures interactive loopback OAuth 2.0 PKCE login.
type LoginOptions struct {
	Credentials        OAuthCredentials
	LoginHint          string
	NoBrowser          bool
	SessionDir         string
	APIBaseURL         string
	Out                io.Writer
	OpenBrowser        func(url string) error
	HTTPClient         *http.Client
	AllowTestEndpoints bool
	CallbackTimeout    time.Duration
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func defaultOpenBrowser(targetURL string) error {
	bin, err := exec.LookPath("xdg-open")
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, targetURL)
	return cmd.Start()
}

// OpenGoogleConsoleURL opens a validated HTTPS Google Cloud Console URL in the user's browser.
func OpenGoogleConsoleURL(targetURL string) error {
	if err := validateGoogleEndpoint(targetURL); err != nil {
		return err
	}
	return defaultOpenBrowser(targetURL)
}

// PerformInteractiveLogin executes the Desktop OAuth 2.0 PKCE loopback flow, exchanges the code
// for tokens, verifies Google Drive access via about.get, and atomically persists the 0600 session.
func PerformInteractiveLogin(ctx context.Context, opts LoginOptions) (*PersistedSession, error) {
	creds := opts.Credentials.withDefaults()
	if strings.TrimSpace(creds.ClientID) == "" {
		return nil, errors.New("OAuth client_id is empty")
	}
	if !opts.AllowTestEndpoints {
		if err := validateGoogleEndpoint(creds.AuthURI); err != nil {
			return nil, fmt.Errorf("invalid auth_uri: %w", err)
		}
		if err := validateGoogleEndpoint(creds.TokenURI); err != nil {
			return nil, fmt.Errorf("invalid token_uri: %w", err)
		}
	}

	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		return nil, err
	}
	stateNonce, err := GenerateState()
	if err != nil {
		return nil, err
	}

	// Bind strictly to IPv4 loopback on an ephemeral port.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to start loopback OAuth listener: %w", err)
	}
	defer ln.Close()

	redirectURI := fmt.Sprintf("http://%s/callback", ln.Addr().String())
	authURL := BuildAuthURL(creds, redirectURI, stateNonce, challenge, opts.LoginHint)

	type callbackResult struct {
		code string
		err  error
	}
	resultCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gotState := q.Get("state")
		if len(gotState) != len(stateNonce) || subtle.ConstantTimeCompare([]byte(gotState), []byte(stateNonce)) != 1 {
			http.Error(w, "Invalid OAuth state parameter.", http.StatusBadRequest)
			select {
			case resultCh <- callbackResult{err: errors.New("OAuth callback state mismatch")}:
			default:
			}
			return
		}
		if errCode := q.Get("error"); errCode != "" {
			desc := q.Get("error_description")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "<html><body><h2>Authentication failed</h2><p>You may close this tab and check your terminal.</p></body></html>")
			select {
			case resultCh <- callbackResult{err: fmt.Errorf("Google OAuth error: %s (%s)", errCode, desc)}:
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "Missing authorization code.", http.StatusBadRequest)
			select {
			case resultCh <- callbackResult{err: errors.New("OAuth callback missing code")}:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h2>gdrive-sync authenticated</h2><p>You can close this browser tab and return to your terminal.</p></body></html>")
		select {
		case resultCh <- callbackResult{code: code}:
		default:
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	fmt.Fprintf(out, "Open this URL in your browser to authorize gdrive-sync:\n  %s\n", authURL)
	if !opts.NoBrowser {
		opener := opts.OpenBrowser
		if opener == nil {
			opener = defaultOpenBrowser
		}
		if err := opener(authURL); err == nil {
			fmt.Fprintln(out, "Opened browser; waiting for Google OAuth callback...")
		} else {
			fmt.Fprintln(out, "Could not launch browser automatically; open the URL above manually.")
		}
	} else {
		fmt.Fprintln(out, "Waiting for Google OAuth callback...")
	}

	timeout := opts.CallbackTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var code string
	select {
	case <-waitCtx.Done():
		return nil, fmt.Errorf("timed out waiting for OAuth callback: %w", waitCtx.Err())
	case cb := <-resultCh:
		if cb.err != nil {
			return nil, cb.err
		}
		code = cb.code
	}

	tok, err := exchangeAuthCode(ctx, opts.HTTPClient, creds, code, verifier, redirectURI, opts.AllowTestEndpoints)
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken == "" {
		// Preserve an existing refresh token for the same client if Google omitted it.
		if prev, err := LoadSession(opts.SessionDir); err == nil && prev.ClientID == creds.ClientID && prev.RefreshToken != "" {
			tok.RefreshToken = prev.RefreshToken
		}
	}
	if tok.RefreshToken == "" {
		return nil, errors.New("Google did not return a refresh_token; revoke prior access at https://myaccount.google.com/permissions and re-run 'gdrive-sync login'")
	}

	expiry := time.Now().UTC().Add(time.Duration(tok.ExpiresIn) * time.Second)
	if tok.ExpiresIn <= 0 {
		expiry = time.Now().UTC().Add(55 * time.Minute)
	}
	sess := &PersistedSession{
		ClientID:     creds.ClientID,
		ClientSecret: creds.ClientSecret,
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		TokenType:    tok.TokenType,
		Expiry:       expiry,
		Scope:        tok.Scope,
		TokenURI:     creds.TokenURI,
		RevokeURI:    creds.RevokeURI,
		Generation:   uuid.New().String(),
	}

	// Verify Drive access and learn canonical Google account email & permissionId before persisting.
	client := newClientFromSession(sess, opts.SessionDir, ClientOptions{
		HTTPClient:         opts.HTTPClient,
		APIBaseURL:         opts.APIBaseURL,
		AllowTestEndpoints: opts.AllowTestEndpoints,
	})
	adapter := NewAdapter(client, 1)
	acct, err := adapter.About(ctx)
	if err != nil {
		return nil, fmt.Errorf("OAuth succeeded, but Google Drive API check failed: %w", err)
	}
	sess.AccountEmail = strings.TrimSpace(acct.Email)
	sess.PermissionID = strings.TrimSpace(acct.PermissionID)

	if err := SaveSession(opts.SessionDir, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

func exchangeAuthCode(
	ctx context.Context,
	httpClient *http.Client,
	creds OAuthCredentials,
	code, verifier, redirectURI string,
	allowTestEndpoints bool,
) (*tokenResponse, error) {
	if !allowTestEndpoints {
		if err := validateGoogleEndpoint(creds.TokenURI); err != nil {
			return nil, err
		}
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {creds.ClientID},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
	if creds.ClientSecret != "" {
		form.Set("client_secret", creds.ClientSecret)
	}
	return postTokenForm(ctx, httpClient, creds.TokenURI, form, allowTestEndpoints)
}

func postTokenForm(
	ctx context.Context,
	httpClient *http.Client,
	tokenURI string,
	form url.Values,
	allowTestEndpoints bool,
) (*tokenResponse, error) {
	if !allowTestEndpoints {
		if err := validateGoogleEndpoint(tokenURI); err != nil {
			return nil, err
		}
	}
	if httpClient == nil {
		httpClient = defaultHTTPClient(allowTestEndpoints)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, sanitizeTransportError(err, tokenURI)
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, 1<<20)
	if err != nil {
		return nil, err
	}
	var tr tokenResponse
	_ = json.Unmarshal(body, &tr)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if tr.Error == "invalid_grant" || tr.Error == "unauthorized_client" || resp.StatusCode == http.StatusUnauthorized {
			msg := fmt.Sprintf("Google OAuth rejected token request (%s)", tr.Error)
			if tr.ErrorDescription != "" {
				msg += ": " + tr.ErrorDescription
			}
			return nil, &models.AuthRequiredError{Msg: msg}
		}
		if tr.Error != "" {
			return nil, fmt.Errorf("OAuth token endpoint returned HTTP %d (%s: %s)", resp.StatusCode, tr.Error, tr.ErrorDescription)
		}
		return nil, fmt.Errorf("OAuth token endpoint returned HTTP %d", resp.StatusCode)
	}
	if tr.AccessToken == "" {
		return nil, errors.New("OAuth token endpoint returned empty access_token")
	}
	return &tr, nil
}

// RevokeToken revokes an OAuth token via Google's revocation endpoint.
func RevokeToken(ctx context.Context, httpClient *http.Client, revokeURI, token string, allowTestEndpoints bool) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	if revokeURI == "" {
		revokeURI = DefaultRevokeURI
	}
	if !allowTestEndpoints {
		if err := validateGoogleEndpoint(revokeURI); err != nil {
			return err
		}
	}
	if httpClient == nil {
		httpClient = defaultHTTPClient(allowTestEndpoints)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	form := url.Values{"token": {token}}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, revokeURI, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return sanitizeTransportError(err, revokeURI)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	// HTTP 400 invalid_token means it is already revoked/expired.
	if resp.StatusCode == http.StatusBadRequest {
		return nil
	}
	return fmt.Errorf("token revocation returned HTTP %d", resp.StatusCode)
}
