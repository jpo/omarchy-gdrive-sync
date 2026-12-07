package gdrive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/models"
)

var trustedGoogleHostSuffixes = []string{
	"googleapis.com",
	"google.com",
	"googleusercontent.com",
}

func isAllowedHostSuffix(host string, suffixes []string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || net.ParseIP(h) != nil {
		return false
	}
	for _, sfx := range suffixes {
		if h == sfx || strings.HasSuffix(h, "."+sfx) {
			return true
		}
	}
	return false
}

func isTrustedGoogleHost(host string) bool {
	return isAllowedHostSuffix(host, trustedGoogleHostSuffixes)
}

func validateGoogleEndpoint(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("refusing non-HTTPS request to host %q", u.Hostname())
	}
	if !isTrustedGoogleHost(u.Hostname()) {
		return fmt.Errorf("refusing request to untrusted host %q", u.Hostname())
	}
	return nil
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return io.ReadAll(r)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("HTTP response body exceeded %d byte safety limit", limit)
	}
	return data, nil
}

func sanitizeTransportError(err error, rawURL string) error {
	if err == nil {
		return nil
	}
	var uErr *url.Error
	if errors.As(err, &uErr) {
		host := ""
		if parsed, perr := url.Parse(rawURL); perr == nil {
			host = parsed.Hostname()
		}
		return &url.Error{Op: uErr.Op, URL: host, Err: uErr.Err}
	}
	return err
}

func defaultHTTPClient(allowTestEndpoints bool) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !allowTestEndpoints {
				if err := validateGoogleEndpoint(req.URL.String()); err != nil {
					return err
				}
			}
			if len(via) > 0 {
				prevHost := via[len(via)-1].URL.Hostname()
				if !strings.EqualFold(req.URL.Hostname(), prevHost) {
					req.Header.Del("Authorization")
					req.Header.Del("Cookie")
				}
			}
			return nil
		},
	}
}

// ClientOptions customizes the Google Drive API HTTP client (primarily for testing).
type ClientOptions struct {
	HTTPClient         *http.Client
	APIBaseURL         string
	AllowTestEndpoints bool
	MaxRetries         int
	RetrySleep         func(ctx context.Context, d time.Duration) error
}

// Client is an authenticated, host-pinned, retry-capable Google Drive API v3 HTTP client.
type Client struct {
	mu                 sync.Mutex
	session            *PersistedSession
	sessionDir         string
	clearGen           uint64
	cleared            bool
	apiBaseURL         string
	httpClient         *http.Client
	allowTestEndpoints bool
	maxRetries         int
	retrySleep         func(ctx context.Context, d time.Duration) error
}

func newClientFromSession(sess *PersistedSession, sessionDir string, opts ClientOptions) *Client {
	normDir := normalizedSessionDir(sessionDir)
	apiBase := strings.TrimRight(opts.APIBaseURL, "/")
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = defaultHTTPClient(opts.AllowTestEndpoints)
	}
	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 4
	}
	sleepFn := opts.RetrySleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	cp := *sess
	return &Client{
		session:            &cp,
		sessionDir:         normDir,
		clearGen:           getSessionClearGen(normDir),
		apiBaseURL:         apiBase,
		httpClient:         hc,
		allowTestEndpoints: opts.AllowTestEndpoints,
		maxRetries:         maxRetries,
		retrySleep:         sleepFn,
	}
}

// NewClient loads the cached OAuth session from sessionDir and returns a ready Client.
func NewClient(sessionDir string, opts ClientOptions) (*Client, error) {
	sess, err := LoadSession(sessionDir)
	if err != nil {
		return nil, err
	}
	return newClientFromSession(sess, sessionDir, opts), nil
}

// SessionSnapshot returns a copy of the client's current OAuth session metadata.
func (c *Client) SessionSnapshot() PersistedSession {
	c.mu.Lock()
	defer c.mu.Unlock()
	return *c.session
}

func (c *Client) getValidAccessToken(ctx context.Context, forceRefresh bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !forceRefresh && c.session.AccessToken != "" && time.Now().UTC().Add(2*time.Minute).Before(c.session.Expiry) {
		return c.session.AccessToken, nil
	}
	if c.session.RefreshToken == "" {
		return "", &models.AuthRequiredError{
			Msg: "OAuth access token expired and no refresh token is available; run 'gdrive-sync reauth'",
		}
	}

	tokenURI := c.session.TokenURI
	if tokenURI == "" {
		tokenURI = DefaultTokenURI
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {c.session.ClientID},
		"refresh_token": {c.session.RefreshToken},
	}
	if c.session.ClientSecret != "" {
		form.Set("client_secret", c.session.ClientSecret)
	}
	tok, err := postTokenForm(ctx, c.httpClient, tokenURI, form, c.allowTestEndpoints)
	if err != nil {
		return "", err
	}
	c.session.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		c.session.RefreshToken = tok.RefreshToken
	}
	if tok.TokenType != "" {
		c.session.TokenType = tok.TokenType
	}
	expiresIn := tok.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3300
	}
	c.session.Expiry = time.Now().UTC().Add(time.Duration(expiresIn) * time.Second)

	c.persistSessionLocked()
	return c.session.AccessToken, nil
}

func (c *Client) persistSessionLocked() {
	if c.cleared || getSessionClearGen(c.sessionDir) != c.clearGen {
		c.cleared = true
		return
	}
	if _, err := os.Stat(c.sessionDir); errors.Is(err, os.ErrNotExist) {
		c.cleared = true
		return
	}
	// Never overwrite a newer session generation written by an external login/reauth.
	if disk, err := LoadSession(c.sessionDir); err == nil {
		if disk.Generation != "" && c.session.Generation != "" && disk.Generation != c.session.Generation {
			c.cleared = true
			return
		}
	} else if errors.Is(err, os.ErrNotExist) {
		c.cleared = true
		return
	}
	_ = SaveSession(c.sessionDir, c.session)
}

type googleErrorEnvelope struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Domain  string `json:"domain"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

func parseRetryAfter(hdr http.Header) time.Duration {
	raw := strings.TrimSpace(hdr.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func parseAPIError(statusCode int, hdr http.Header, body []byte, isChangesEndpoint bool) error {
	var env googleErrorEnvelope
	_ = json.Unmarshal(body, &env)

	reasons := make([]string, 0, len(env.Error.Errors))
	for _, item := range env.Error.Errors {
		if item.Reason != "" {
			reasons = append(reasons, item.Reason)
		}
	}
	msg := strings.TrimSpace(env.Error.Message)
	if msg == "" {
		msg = fmt.Sprintf("Google Drive API returned HTTP %d", statusCode)
	}

	hasReason := func(targets ...string) bool {
		for _, r := range reasons {
			for _, t := range targets {
				if strings.EqualFold(r, t) {
					return true
				}
			}
		}
		return false
	}

	if statusCode == http.StatusUnauthorized || hasReason("authError", "invalidCredentials") {
		return &models.AuthRequiredError{Msg: msg}
	}
	if statusCode == http.StatusTooManyRequests ||
		(statusCode == http.StatusForbidden && hasReason("rateLimitExceeded", "userRateLimitExceeded", "sharingRateLimitExceeded", "dailyLimitExceeded")) {
		return &models.RateLimitError{
			Msg:        msg,
			RetryAfter: parseRetryAfter(hdr),
		}
	}
	if statusCode == http.StatusForbidden && hasReason("storageQuotaExceeded", "quotaExceeded", "teamDriveFileLimitExceeded") {
		return &models.QuotaExceededError{Msg: msg}
	}
	if isChangesEndpoint && (statusCode == http.StatusGone || (statusCode == http.StatusBadRequest && (hasReason("invalid") || strings.Contains(strings.ToLower(msg), "pagetoken") || strings.Contains(strings.ToLower(msg), "page token")))) {
		return fmt.Errorf("%w: %s", models.ErrChangeTokenExpired, msg)
	}
	return &apiStatusError{StatusCode: statusCode, Reasons: reasons, Msg: msg}
}

type apiStatusError struct {
	StatusCode int
	Reasons    []string
	Msg        string
}

func (e *apiStatusError) Error() string {
	if len(e.Reasons) > 0 {
		return fmt.Sprintf("HTTP %d (%s): %s", e.StatusCode, strings.Join(e.Reasons, ","), e.Msg)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Msg)
}

func isRetryableStatus(code int, err error) bool {
	if errors.Is(err, models.ErrRateLimited) {
		return true
	}
	return code == http.StatusInternalServerError ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

func backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > 60*time.Second {
			return 60 * time.Second
		}
		return retryAfter
	}
	base := time.Second << uint(attempt) // 1s, 2s, 4s, 8s
	if base > 30*time.Second {
		base = 30 * time.Second
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	jitter := time.Duration(binary.LittleEndian.Uint64(b[:]) % uint64(500*time.Millisecond))
	return base + jitter
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// doRaw performs an authenticated HTTP request with optional single-shot 401 refresh and
// bounded exponential backoff for retryable 429/5xx responses when bodyBytes is replayable.
func (c *Client) doRaw(
	ctx context.Context,
	method string,
	rawURL string,
	contentType string,
	bodyBytes []byte,
	extraHeaders map[string]string,
	isChangesEndpoint bool,
) (*http.Response, error) {
	if !c.allowTestEndpoints {
		if err := validateGoogleEndpoint(rawURL); err != nil {
			return nil, err
		}
	}

	refreshedOnce := false
	for attempt := 0; ; attempt++ {
		tok, err := c.getValidAccessToken(ctx, false)
		if err != nil {
			return nil, err
		}

		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, sanitizeTransportError(err, rawURL)
		}

		if resp.StatusCode == http.StatusUnauthorized && !refreshedOnce {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			refreshedOnce = true
			if _, rerr := c.getValidAccessToken(ctx, true); rerr != nil {
				return nil, rerr
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}

		errBody, _ := readBoundedBody(resp.Body, 256<<10)
		_ = resp.Body.Close()
		apiErr := parseAPIError(resp.StatusCode, resp.Header, errBody, isChangesEndpoint)

		if attempt < c.maxRetries && isRetryableStatus(resp.StatusCode, apiErr) {
			var retryAfter time.Duration
			var rle *models.RateLimitError
			if errors.As(apiErr, &rle) {
				retryAfter = rle.RetryAfter
			}
			delay := backoffDelay(attempt, retryAfter)
			if serr := c.retrySleep(ctx, delay); serr != nil {
				return nil, serr
			}
			continue
		}
		return nil, apiErr
	}
}

func (c *Client) doJSON(ctx context.Context, method, endpointPath string, params url.Values, reqBody any, out any, isChanges bool) error {
	fullURL := c.apiBaseURL + endpointPath
	if len(params) > 0 {
		fullURL += "?" + params.Encode()
	}
	var bodyBytes []byte
	contentType := ""
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyBytes = encoded
		contentType = "application/json; charset=utf-8"
	}
	resp, err := c.doRaw(ctx, method, fullURL, contentType, bodyBytes, map[string]string{"Accept": "application/json"}, isChanges)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil
	}
	raw, err := readBoundedBody(resp.Body, 32<<20)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}
