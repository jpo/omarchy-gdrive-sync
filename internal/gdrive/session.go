package gdrive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
)

const (
	DefaultAuthURI   = "https://accounts.google.com/o/oauth2/v2/auth"
	DefaultTokenURI  = "https://oauth2.googleapis.com/token"
	DefaultRevokeURI = "https://oauth2.googleapis.com/revoke"
	DefaultAPIBase   = "https://www.googleapis.com"
	DriveScope       = "https://www.googleapis.com/auth/drive"
)

// OAuthCredentials holds Google Cloud Desktop OAuth 2.0 client credentials.
type OAuthCredentials struct {
	ClientID     string
	ClientSecret string
	AuthURI      string
	TokenURI     string
	RevokeURI    string
}

func (c OAuthCredentials) withDefaults() OAuthCredentials {
	if c.AuthURI == "" {
		c.AuthURI = DefaultAuthURI
	}
	if c.TokenURI == "" {
		c.TokenURI = DefaultTokenURI
	}
	if c.RevokeURI == "" {
		c.RevokeURI = DefaultRevokeURI
	}
	return c
}

// PersistedSession stores OAuth tokens and client metadata at rest (0600 inside 0700 dir)
// so background sync and daemon refreshes run unattended without prompting 1Password.
type PersistedSession struct {
	AccountEmail string    `json:"account_email,omitempty"`
	PermissionID string    `json:"permission_id,omitempty"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret,omitempty"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type,omitempty"`
	Expiry       time.Time `json:"expiry"`
	Scope        string    `json:"scope,omitempty"`
	TokenURI     string    `json:"token_uri,omitempty"`
	RevokeURI    string    `json:"revoke_uri,omitempty"`
	Generation   string    `json:"generation,omitempty"`
}

var (
	sessionGenMu  sync.Mutex
	sessionDirGen = map[string]uint64{}
)

func normalizedSessionDir(sessionDir string) string {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	if abs, err := filepath.Abs(sessionDir); err == nil {
		return abs
	}
	return filepath.Clean(sessionDir)
}

func getSessionClearGen(dir string) uint64 {
	sessionGenMu.Lock()
	defer sessionGenMu.Unlock()
	return sessionDirGen[dir]
}

func bumpSessionClearGen(dir string) {
	sessionGenMu.Lock()
	defer sessionGenMu.Unlock()
	sessionDirGen[dir]++
}

// SessionFilePath returns the path to the persisted OAuth session JSON file.
func SessionFilePath(sessionDir string) string {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	return filepath.Join(sessionDir, "oauth.json")
}

// HasCachedSession returns true if a non-empty OAuth session file exists in sessionDir.
func HasCachedSession(sessionDir string) bool {
	p := SessionFilePath(sessionDir)
	info, err := os.Stat(p)
	return err == nil && !info.IsDir() && info.Size() > 0
}

// LoadSession reads the persisted OAuth session from sessionDir.
func LoadSession(sessionDir string) (*PersistedSession, error) {
	p := SessionFilePath(sessionDir)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &models.AuthRequiredError{
				Msg: "no cached Google Drive OAuth session found; run 'gdrive-sync login'",
				Err: err,
			}
		}
		return nil, err
	}
	var sess PersistedSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, &models.AuthRequiredError{
			Msg: "cached OAuth session is corrupt; run 'gdrive-sync login'",
			Err: err,
		}
	}
	if sess.ClientID == "" || (sess.RefreshToken == "" && sess.AccessToken == "") {
		return nil, &models.AuthRequiredError{
			Msg: "cached OAuth session is incomplete; run 'gdrive-sync login'",
		}
	}
	return &sess, nil
}

// SaveSession atomically writes sess to sessionDir/oauth.json with 0600 permissions inside a 0700 directory.
func SaveSession(sessionDir string, sess *PersistedSession) error {
	if sess == nil {
		return errors.New("session is nil")
	}
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	if _, err := config.EnsurePrivateDir(sessionDir); err != nil {
		return err
	}
	if sess.Generation == "" {
		sess.Generation = uuid.New().String()
	}
	raw, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return err
	}
	target := SessionFilePath(sessionDir)
	tmp, err := os.CreateTemp(sessionDir, ".oauth.json.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(target, 0o600)
	return nil
}

// ClearSessionCache removes cached OAuth session files and invalidates any in-flight clients for sessionDir.
func ClearSessionCache(sessionDir string) error {
	if sessionDir == "" {
		sessionDir = config.GetSessionDir()
	}
	bumpSessionClearGen(normalizedSessionDir(sessionDir))
	if _, err := os.Stat(sessionDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return os.RemoveAll(sessionDir)
}

type googleCredentialsJSON struct {
	Installed *googleClientBlock `json:"installed"`
	Web       *googleClientBlock `json:"web"`
}

type googleClientBlock struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AuthURI      string `json:"auth_uri"`
	TokenURI     string `json:"token_uri"`
}

// LoadOAuthCredentialsFromFile parses a Google Cloud OAuth 2.0 Desktop client JSON file.
func LoadOAuthCredentialsFromFile(path string) (OAuthCredentials, error) {
	expanded := config.ExpandPath(strings.TrimSpace(path))
	if expanded == "" {
		return OAuthCredentials{}, errors.New("credentials_file path is empty")
	}
	raw, err := os.ReadFile(expanded)
	if err != nil {
		return OAuthCredentials{}, fmt.Errorf("failed to read credentials file %s: %w", expanded, err)
	}
	var parsed googleCredentialsJSON
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return OAuthCredentials{}, fmt.Errorf("failed to parse Google OAuth credentials JSON %s: %w", expanded, err)
	}
	block := parsed.Installed
	if block == nil {
		block = parsed.Web
	}
	if block == nil || strings.TrimSpace(block.ClientID) == "" {
		return OAuthCredentials{}, fmt.Errorf("credentials file %s does not contain an 'installed' Desktop OAuth client_id", expanded)
	}
	return OAuthCredentials{
		ClientID:     strings.TrimSpace(block.ClientID),
		ClientSecret: strings.TrimSpace(block.ClientSecret),
		AuthURI:      strings.TrimSpace(block.AuthURI),
		TokenURI:     strings.TrimSpace(block.TokenURI),
	}.withDefaults(), nil
}

// DefaultCredentialsPath returns ~/.config/gdrive-sync/credentials.json.
func DefaultCredentialsPath() string {
	return filepath.Join(config.GetConfigDir(), "credentials.json")
}

func readRegularSmallFileNoFollow(p string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d byte safety limit", p, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d byte safety limit", p, maxBytes)
	}
	return data, nil
}

func parseAndValidateOAuthCredentialsJSON(raw []byte, label string) (OAuthCredentials, error) {
	var parsed googleCredentialsJSON
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return OAuthCredentials{}, fmt.Errorf("failed to parse Google OAuth credentials JSON %s: %w", label, err)
	}
	block := parsed.Installed
	if block == nil {
		block = parsed.Web
	}
	if block == nil || strings.TrimSpace(block.ClientID) == "" {
		return OAuthCredentials{}, fmt.Errorf("credentials file %s does not contain an 'installed' Desktop OAuth client_id", label)
	}
	creds := OAuthCredentials{
		ClientID:     strings.TrimSpace(block.ClientID),
		ClientSecret: strings.TrimSpace(block.ClientSecret),
		AuthURI:      strings.TrimSpace(block.AuthURI),
		TokenURI:     strings.TrimSpace(block.TokenURI),
	}.withDefaults()
	if err := validateGoogleEndpoint(creds.AuthURI); err != nil {
		return OAuthCredentials{}, fmt.Errorf("credentials file %s has untrusted auth_uri: %w", label, err)
	}
	if err := validateGoogleEndpoint(creds.TokenURI); err != nil {
		return OAuthCredentials{}, fmt.Errorf("credentials file %s has untrusted token_uri: %w", label, err)
	}
	return creds, nil
}

// FindDownloadedOAuthCredentials scans downloadsDir (default ~/Downloads) for valid Google Cloud
// Desktop OAuth JSON files, returning regular non-symlink matches ordered newest first.
func FindDownloadedOAuthCredentials(downloadsDir string) []string {
	if downloadsDir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil
		}
		downloadsDir = filepath.Join(home, "Downloads")
	}
	entries, err := os.ReadDir(downloadsDir)
	if err != nil {
		return nil
	}
	type candidate struct {
		path  string
		mtime time.Time
	}
	var found []candidate
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		name := entry.Name()
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".json") {
			continue
		}
		if !strings.HasPrefix(lower, "client_secret") && !strings.Contains(lower, "credentials") && !strings.Contains(lower, "googleusercontent") {
			continue
		}
		full := filepath.Join(downloadsDir, name)
		raw, err := readRegularSmallFileNoFollow(full, 64<<10)
		if err != nil {
			continue
		}
		if _, err := parseAndValidateOAuthCredentialsJSON(raw, full); err != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		found = append(found, candidate{path: full, mtime: info.ModTime()})
	}
	sort.Slice(found, func(i, j int) bool {
		return found[i].mtime.After(found[j].mtime)
	})
	out := make([]string, 0, len(found))
	for _, c := range found {
		out = append(out, c.path)
	}
	return out
}

// ImportOAuthCredentials validates srcPath as a Google OAuth credentials JSON (without following
// symlinks), atomically writes it to destPath (default ~/.config/gdrive-sync/credentials.json)
// with 0600 permissions inside a 0700 directory, and optionally removes srcPath when different.
func ImportOAuthCredentials(srcPath, destPath string, removeSource bool) (string, OAuthCredentials, error) {
	src := config.ExpandPath(strings.TrimSpace(srcPath))
	if src == "" {
		return "", OAuthCredentials{}, errors.New("source credentials path is empty")
	}
	if destPath == "" {
		destPath = DefaultCredentialsPath()
	} else {
		destPath = config.ExpandPath(strings.TrimSpace(destPath))
	}

	raw, err := readRegularSmallFileNoFollow(src, 64<<10)
	if err != nil {
		return "", OAuthCredentials{}, fmt.Errorf("cannot read credentials file %s: %w", src, err)
	}
	creds, err := parseAndValidateOAuthCredentialsJSON(raw, src)
	if err != nil {
		return "", OAuthCredentials{}, err
	}

	srcAbs, _ := filepath.Abs(src)
	destAbs, _ := filepath.Abs(destPath)
	if srcAbs == destAbs {
		_ = os.Chmod(destPath, 0o600)
		return destPath, creds, nil
	}

	dir := filepath.Dir(destPath)
	if err := config.EnsureDirForPrivateFile(dir, config.GetConfigDir()); err != nil {
		return "", OAuthCredentials{}, err
	}
	tmp, err := os.CreateTemp(dir, ".credentials.json.tmp-*")
	if err != nil {
		return "", OAuthCredentials{}, err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", OAuthCredentials{}, err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", OAuthCredentials{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", OAuthCredentials{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", OAuthCredentials{}, err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", OAuthCredentials{}, err
	}
	_ = os.Chmod(destPath, 0o600)
	if removeSource {
		_ = os.Remove(src)
	}
	return destPath, creds, nil
}
