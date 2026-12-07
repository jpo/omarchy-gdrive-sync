package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jpo/omarchy-gdrive-sync/internal/config"
	"github.com/jpo/omarchy-gdrive-sync/internal/ignore"
	"github.com/jpo/omarchy-gdrive-sync/internal/models"
	"github.com/jpo/omarchy-gdrive-sync/internal/state"
)

const (
	// MultipartUploadThreshold is the size cutoff between single-request multipart upload and
	// chunked resumable upload (5 MiB, Google Drive's recommended threshold).
	MultipartUploadThreshold = 5 * 1024 * 1024

	// DefaultResumableChunkSize is a multiple of 256 KiB used for resumable uploads (8 MiB).
	DefaultResumableChunkSize = 8 * 1024 * 1024

	fileFields = "id,name,mimeType,parents,size,md5Checksum,sha256Checksum,modifiedTime,version,trashed,webViewLink,capabilities(canEdit,canTrash,canDelete)"
)

// flexInt64 unmarshals JSON numbers encoded either as strings (Google Drive API v3 style) or integers.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

type driveCapabilities struct {
	CanEdit   bool `json:"canEdit"`
	CanTrash  bool `json:"canTrash"`
	CanDelete bool `json:"canDelete"`
}

type driveFile struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	MimeType       string            `json:"mimeType"`
	Parents        []string          `json:"parents"`
	Size           flexInt64         `json:"size"`
	MD5Checksum    string            `json:"md5Checksum"`
	SHA256Checksum string            `json:"sha256Checksum"`
	ModifiedTime   string            `json:"modifiedTime"`
	Version        flexInt64         `json:"version"`
	Trashed        bool              `json:"trashed"`
	WebViewLink    string            `json:"webViewLink"`
	Capabilities   driveCapabilities `json:"capabilities"`
}

func (f driveFile) toCachedNode() state.CachedRemoteNode {
	parentID := ""
	if len(f.Parents) > 0 {
		parentID = f.Parents[0]
	}
	var mtime float64
	if f.ModifiedTime != "" {
		if t, err := time.Parse(time.RFC3339Nano, f.ModifiedTime); err == nil {
			mtime = float64(t.UnixNano()) / 1e9
		}
	}
	return state.CachedRemoteNode{
		RemoteID:    f.ID,
		ParentID:    parentID,
		Name:        f.Name,
		MimeType:    f.MimeType,
		Version:     int64(f.Version),
		Size:        int64(f.Size),
		Mtime:       mtime,
		SHA256:      strings.ToLower(strings.TrimSpace(f.SHA256Checksum)),
		MD5:         strings.ToLower(strings.TrimSpace(f.MD5Checksum)),
		WebViewLink: f.WebViewLink,
		CanEdit:     f.Capabilities.CanEdit,
		CanTrash:    f.Capabilities.CanTrash,
		CanDelete:   f.Capabilities.CanDelete,
	}
}

// Adapter exposes high-level Google Drive v3 operations over Client.
type Adapter struct {
	Client             *Client
	ScanWorkers        int
	MultipartThreshold int64
	ResumableChunkSize int64

	rootMu sync.Mutex
	rootID string
}

// NewAdapter constructs a Google Drive Adapter wrapping client.
func NewAdapter(client *Client, scanWorkers int) *Adapter {
	if scanWorkers < 1 {
		scanWorkers = 4
	}
	return &Adapter{
		Client:             client,
		ScanWorkers:        scanWorkers,
		MultipartThreshold: MultipartUploadThreshold,
		ResumableChunkSize: DefaultResumableChunkSize,
	}
}

// Connect loads the cached OAuth session and returns a ready Google Drive Adapter.
func Connect(_ context.Context, cfg config.SyncConfig, sessionDir string) (*Adapter, error) {
	client, err := NewClient(sessionDir, ClientOptions{})
	if err != nil {
		return nil, err
	}
	return NewAdapter(client, cfg.ScanWorkers), nil
}

type aboutResponse struct {
	User struct {
		DisplayName  string `json:"displayName"`
		EmailAddress string `json:"emailAddress"`
		PermissionID string `json:"permissionId"`
	} `json:"user"`
	StorageQuota struct {
		Limit             flexInt64 `json:"limit"`
		Usage             flexInt64 `json:"usage"`
		UsageInDrive      flexInt64 `json:"usageInDrive"`
		UsageInDriveTrash flexInt64 `json:"usageInDriveTrash"`
	} `json:"storageQuota"`
}

// About returns the authenticated user's profile and Drive storage quota.
func (a *Adapter) About(ctx context.Context) (models.AccountInfo, error) {
	params := url.Values{
		"fields": {"user(displayName,emailAddress,permissionId),storageQuota(limit,usage,usageInDrive,usageInDriveTrash)"},
	}
	var resp aboutResponse
	if err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/about", params, nil, &resp, false); err != nil {
		return models.AccountInfo{}, err
	}
	return models.AccountInfo{
		Email:        strings.TrimSpace(resp.User.EmailAddress),
		PermissionID: strings.TrimSpace(resp.User.PermissionID),
		DisplayName:  strings.TrimSpace(resp.User.DisplayName),
		Quota: models.StorageQuota{
			Limit:             int64(resp.StorageQuota.Limit),
			Usage:             int64(resp.StorageQuota.Usage),
			UsageInDrive:      int64(resp.StorageQuota.UsageInDrive),
			UsageInDriveTrash: int64(resp.StorageQuota.UsageInDriveTrash),
		},
	}, nil
}

// GetRootID returns the canonical folder ID of the user's "My Drive" root folder.
func (a *Adapter) GetRootID(ctx context.Context) (string, error) {
	a.rootMu.Lock()
	if a.rootID != "" {
		id := a.rootID
		a.rootMu.Unlock()
		return id, nil
	}
	a.rootMu.Unlock()

	params := url.Values{"fields": {"id"}}
	var f driveFile
	if err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/files/root", params, nil, &f, false); err != nil {
		return "", err
	}
	if f.ID == "" {
		return "", errors.New("Google Drive returned empty root folder id")
	}
	a.rootMu.Lock()
	a.rootID = f.ID
	a.rootMu.Unlock()
	return f.ID, nil
}

// GetStartPageToken returns the current Changes API cursor token for My Drive.
func (a *Adapter) GetStartPageToken(ctx context.Context) (string, error) {
	var resp struct {
		StartPageToken string `json:"startPageToken"`
	}
	if err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/changes/startPageToken", nil, nil, &resp, true); err != nil {
		return "", err
	}
	if resp.StartPageToken == "" {
		return "", errors.New("Google Drive returned empty startPageToken")
	}
	return resp.StartPageToken, nil
}

type fileListResponse struct {
	NextPageToken string      `json:"nextPageToken"`
	Files         []driveFile `json:"files"`
}

func (a *Adapter) listFilesQuery(ctx context.Context, query string, onPage func(count int)) ([]driveFile, error) {
	var all []driveFile
	pageToken := ""
	for {
		params := url.Values{
			"spaces":   {"drive"},
			"q":        {query},
			"pageSize": {"1000"},
			"fields":   {"nextPageToken,files(" + fileFields + ")"},
		}
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		var resp fileListResponse
		if err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/files", params, nil, &resp, false); err != nil {
			return nil, err
		}
		all = append(all, resp.Files...)
		if onPage != nil {
			onPage(len(all))
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return all, nil
}

func escapeDriveQueryLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

func (a *Adapter) listChildrenByParentID(ctx context.Context, parentID string) ([]driveFile, error) {
	q := fmt.Sprintf("'%s' in parents and trashed = false", escapeDriveQueryLiteral(parentID))
	return a.listFilesQuery(ctx, q, nil)
}

// FetchFullTreeNodes captures a Changes API startPageToken before scanning My Drive and returns
// all non-trashed nodes reachable from My Drive root (or scoped to include_folders when configured).
func (a *Adapter) FetchFullTreeNodes(
	ctx context.Context,
	includeFolders []string,
	onProgress func(foldersScanned, itemsFound int, currentPath string),
) (rootID string, nodes []state.CachedRemoteNode, startToken string, err error) {
	startToken, err = a.GetStartPageToken(ctx)
	if err != nil {
		return "", nil, "", err
	}
	rootID, err = a.GetRootID(ctx)
	if err != nil {
		return "", nil, "", err
	}

	if len(includeFolders) > 0 {
		nodes, err = a.scanIncludeSubtrees(ctx, rootID, includeFolders, onProgress)
		if err != nil {
			return "", nil, "", err
		}
		return rootID, nodes, startToken, nil
	}

	files, err := a.listFilesQuery(ctx, "trashed = false", func(count int) {
		if onProgress != nil {
			onProgress(0, count, "/")
		}
	})
	if err != nil {
		return "", nil, "", err
	}
	byID := make(map[string]state.CachedRemoteNode, len(files))
	children := make(map[string][]string)
	for _, f := range files {
		if f.Trashed || f.ID == "" {
			continue
		}
		node := f.toCachedNode()
		byID[node.RemoteID] = node
		if node.ParentID != "" {
			children[node.ParentID] = append(children[node.ParentID], node.RemoteID)
		}
	}

	// Keep only nodes reachable from rootID (excludes "Shared with me" orphans outside My Drive).
	visited := make(map[string]struct{}, len(byID))
	queue := []string{rootID}
	visited[rootID] = struct{}{}
	nodes = make([]state.CachedRemoteNode, 0, len(byID))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, cid := range children[cur] {
			if _, seen := visited[cid]; seen {
				continue
			}
			visited[cid] = struct{}{}
			node := byID[cid]
			nodes = append(nodes, node)
			if IsFolderMime(node.MimeType) {
				queue = append(queue, cid)
			}
		}
	}
	return rootID, nodes, startToken, nil
}

func (a *Adapter) scanIncludeSubtrees(
	ctx context.Context,
	rootID string,
	includeFolders []string,
	onProgress func(foldersScanned, itemsFound int, currentPath string),
) ([]state.CachedRemoteNode, error) {
	var (
		mu       sync.Mutex
		foundMap = make(map[string]state.CachedRemoteNode)
		folders  int
	)
	type scanJob struct {
		id      string
		relPath string
	}

	// Resolve each include_folders path from rootID, recording every ancestor folder along the way.
	var seeds []scanJob
	seedSeen := make(map[string]struct{})
	for _, inc := range includeFolders {
		inc = strings.Trim(strings.TrimSpace(inc), "/")
		if inc == "" {
			continue
		}
		parts := strings.Split(inc, "/")
		curParent := rootID
		curPath := ""
		resolved := true
		for _, seg := range parts {
			if curPath == "" {
				curPath = seg
			} else {
				curPath += "/" + seg
			}
			q := fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false",
				escapeDriveQueryLiteral(curParent), escapeDriveQueryLiteral(seg))
			matches, err := a.listFilesQuery(ctx, q, nil)
			if err != nil {
				return nil, err
			}
			var match *driveFile
			for i := range matches {
				if IsFolderMime(matches[i].MimeType) {
					match = &matches[i]
					break
				}
			}
			if match == nil {
				resolved = false
				break
			}
			node := match.toCachedNode()
			foundMap[node.RemoteID] = node
			curParent = match.ID
		}
		if resolved {
			if _, ok := seedSeen[curParent]; !ok {
				seedSeen[curParent] = struct{}{}
				seeds = append(seeds, scanJob{id: curParent, relPath: curPath})
			}
		}
	}

	// BFS across subtrees using bounded concurrency.
	frontier := seeds
	visited := make(map[string]struct{})
	for _, s := range seeds {
		visited[s.id] = struct{}{}
	}
	workers := a.ScanWorkers
	if workers < 1 {
		workers = 4
	}
	for len(frontier) > 0 {
		var nextFrontier []scanJob
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		var firstErr error
		var errOnce sync.Once

		for _, job := range frontier {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(j scanJob) {
				defer wg.Done()
				defer func() { <-sem }()
				kids, err := a.listChildrenByParentID(ctx, j.id)
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				mu.Lock()
				folders++
				for _, f := range kids {
					if f.Trashed || f.ID == "" {
						continue
					}
					node := f.toCachedNode()
					node.ParentID = j.id
					foundMap[node.RemoteID] = node
					if IsFolderMime(node.MimeType) {
						if _, seen := visited[node.RemoteID]; !seen {
							visited[node.RemoteID] = struct{}{}
							nextFrontier = append(nextFrontier, scanJob{
								id:      node.RemoteID,
								relPath: j.relPath + "/" + node.Name,
							})
						}
					}
				}
				fCount := folders
				iCount := len(foundMap)
				mu.Unlock()
				if onProgress != nil {
					onProgress(fCount, iCount, j.relPath)
				}
			}(job)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
		frontier = nextFrontier
	}

	out := make([]state.CachedRemoteNode, 0, len(foundMap))
	for _, n := range foundMap {
		out = append(out, n)
	}
	return out, nil
}

type changesListResponse struct {
	NextPageToken     string `json:"nextPageToken"`
	NewStartPageToken string `json:"newStartPageToken"`
	Changes           []struct {
		FileID  string     `json:"fileId"`
		Removed bool       `json:"removed"`
		File    *driveFile `json:"file"`
	} `json:"changes"`
}

// FetchChanges retrieves incremental changes since pageToken using Drive API v3 changes.list.
func (a *Adapter) FetchChanges(ctx context.Context, pageToken string) (upserts []state.CachedRemoteNode, deleteIDs []string, newStartPageToken string, err error) {
	if strings.TrimSpace(pageToken) == "" {
		return nil, nil, "", models.ErrChangeTokenExpired
	}
	cur := pageToken
	upsertByID := make(map[string]state.CachedRemoteNode)
	deletedSet := make(map[string]struct{})

	for {
		params := url.Values{
			"pageToken":      {cur},
			"spaces":         {"drive"},
			"includeRemoved": {"true"},
			"pageSize":       {"1000"},
			"fields":         {"nextPageToken,newStartPageToken,changes(fileId,removed,file(" + fileFields + "))"},
		}
		var resp changesListResponse
		if err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/changes", params, nil, &resp, true); err != nil {
			return nil, nil, "", err
		}
		for _, ch := range resp.Changes {
			id := ch.FileID
			if id == "" && ch.File != nil {
				id = ch.File.ID
			}
			if id == "" {
				continue
			}
			if ch.Removed || ch.File == nil || ch.File.Trashed {
				delete(upsertByID, id)
				deletedSet[id] = struct{}{}
				continue
			}
			delete(deletedSet, id)
			upsertByID[id] = ch.File.toCachedNode()
		}
		if resp.NewStartPageToken != "" {
			newStartPageToken = resp.NewStartPageToken
		}
		if resp.NextPageToken == "" {
			break
		}
		cur = resp.NextPageToken
	}

	if newStartPageToken == "" {
		newStartPageToken = pageToken
	}
	upserts = make([]state.CachedRemoteNode, 0, len(upsertByID))
	for _, n := range upsertByID {
		upserts = append(upserts, n)
	}
	deleteIDs = make([]string, 0, len(deletedSet))
	for id := range deletedSet {
		deleteIDs = append(deleteIDs, id)
	}
	return upserts, deleteIDs, newStartPageToken, nil
}

func isSafeDriveSegment(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// BuildRemoteTree converts a cached Drive node map into a filtered rel_path -> RemoteItem map,
// deterministically handling duplicate sibling names, unsafe names, shortcuts, and workspace_files policy.
func BuildRemoteTree(
	rootID string,
	nodes map[string]state.CachedRemoteNode,
	pathFilter *ignore.PathFilter,
	workspacePolicy config.WorkspacePolicy,
	baseline map[string]state.SyncRecord,
) (map[string]models.RemoteItem, []models.ItemNote) {
	if workspacePolicy == "" {
		workspacePolicy = config.WorkspaceSkip
	}
	children := make(map[string][]state.CachedRemoteNode)
	for _, n := range nodes {
		if n.ParentID != "" {
			children[n.ParentID] = append(children[n.ParentID], n)
		}
	}
	for pid := range children {
		sort.Slice(children[pid], func(i, j int) bool {
			if children[pid][i].Name != children[pid][j].Name {
				return children[pid][i].Name < children[pid][j].Name
			}
			return children[pid][i].RemoteID < children[pid][j].RemoteID
		})
	}

	items := make(map[string]models.RemoteItem)
	var skipped []models.ItemNote
	visitedFolders := map[string]struct{}{rootID: {}}

	type resolvedEntry struct {
		node           state.CachedRemoteNode
		localName      string
		itemType       models.ItemType
		exportMimeType string
	}

	var walk func(parentID, parentRel string)
	walk = func(parentID, parentRel string) {
		rawKids := children[parentID]
		if len(rawKids) == 0 {
			return
		}

		// Map each Drive child to its candidate local filename and ItemType.
		byLocalName := make(map[string][]resolvedEntry, len(rawKids))
		var orderedNames []string

		for _, n := range rawKids {
			if !isSafeDriveSegment(n.Name) {
				badRel := n.Name
				if parentRel != "" {
					badRel = parentRel + "/" + n.Name
				}
				skipped = append(skipped, models.ItemNote{
					RelPath: badRel,
					Message: "remote Drive filename contains unsafe path separator or control characters; skipping",
				})
				continue
			}

			if IsShortcutMime(n.MimeType) {
				continue
			}

			var entry resolvedEntry
			entry.node = n
			if IsFolderMime(n.MimeType) {
				entry.localName = n.Name
				entry.itemType = models.ItemTypeFolder
			} else if IsWorkspaceMime(n.MimeType) {
				switch workspacePolicy {
				case config.WorkspaceSkip:
					continue
				case config.WorkspaceLink:
					if n.WebViewLink == "" {
						continue
					}
					entry.localName = WorkspaceLinkFilename(n.Name, n.MimeType)
					entry.itemType = models.ItemTypeWorkspaceLink
				case config.WorkspaceExport:
					fname, expMime, ok := WorkspaceExportFilename(n.Name, n.MimeType)
					if !ok {
						rel := n.Name
						if parentRel != "" {
							rel = parentRel + "/" + n.Name
						}
						skipped = append(skipped, models.ItemNote{
							RelPath: rel,
							Message: fmt.Sprintf("Google Workspace type %q cannot be exported; skipping", ShortTypeLabel(n.MimeType)),
						})
						continue
					}
					entry.localName = fname
					entry.itemType = models.ItemTypeWorkspaceExport
					entry.exportMimeType = expMime
				default:
					continue
				}
			} else {
				entry.localName = n.Name
				entry.itemType = models.ItemTypeFile
			}

			if _, seen := byLocalName[entry.localName]; !seen {
				orderedNames = append(orderedNames, entry.localName)
			}
			byLocalName[entry.localName] = append(byLocalName[entry.localName], entry)
		}

		sort.Strings(orderedNames)
		for _, localName := range orderedNames {
			relPath := localName
			if parentRel != "" {
				relPath = parentRel + "/" + localName
			}
			group := byLocalName[localName]
			var chosen *resolvedEntry
			if len(group) == 1 {
				chosen = &group[0]
			} else {
				// Duplicate sibling names in Drive folder! Prefer a baseline-tracked RemoteID if unique.
				var trackedID string
				if baseRec, ok := baseline[relPath]; ok && baseRec.RemoteID != nil {
					trackedID = *baseRec.RemoteID
				}
				if trackedID != "" {
					for i := range group {
						if group[i].node.RemoteID == trackedID {
							chosen = &group[i]
							break
						}
					}
				}
				if chosen == nil {
					skipped = append(skipped, models.ItemNote{
						RelPath: relPath,
						Message: fmt.Sprintf("duplicate sibling name in Google Drive (%d items with same name); skipping to avoid overwriting", len(group)),
					})
					continue
				}
				skipped = append(skipped, models.ItemNote{
					RelPath: relPath,
					Message: fmt.Sprintf("keeping tracked Drive item %s and skipping %d duplicate sibling(s) with the same name", chosen.node.RemoteID, len(group)-1),
				})
			}

			isDir := chosen.itemType == models.ItemTypeFolder
			if pathFilter != nil && !pathFilter.ShouldSync(relPath, isDir) {
				continue
			}

			n := chosen.node
			items[relPath] = models.RemoteItem{
				RelPath:        relPath,
				ItemType:       chosen.itemType,
				RemoteID:       n.RemoteID,
				ParentID:       parentID,
				MimeType:       n.MimeType,
				ExportMimeType: chosen.exportMimeType,
				Version:        n.Version,
				Size:           n.Size,
				Mtime:          n.Mtime,
				SHA256:         n.SHA256,
				MD5:            n.MD5,
				WebViewLink:    n.WebViewLink,
				CanEdit:        n.CanEdit,
				CanTrash:       n.CanTrash,
				CanDelete:      n.CanDelete,
			}

			if isDir {
				if _, seen := visitedFolders[n.RemoteID]; !seen {
					visitedFolders[n.RemoteID] = struct{}{}
					walk(n.RemoteID, relPath)
				}
			}
		}
	}

	walk(rootID, "")
	return items, skipped
}

// ListDir lists direct children of relPath in My Drive (for CLI `ls` and `du`).
func (a *Adapter) ListDir(ctx context.Context, relPath string) ([]models.RemoteItem, error) {
	rootID, err := a.GetRootID(ctx)
	if err != nil {
		return nil, err
	}
	trimmed := strings.Trim(strings.TrimSpace(relPath), "/")
	targetID := rootID
	if trimmed != "" {
		for _, seg := range strings.Split(trimmed, "/") {
			q := fmt.Sprintf("'%s' in parents and name = '%s' and mimeType = '%s' and trashed = false",
				escapeDriveQueryLiteral(targetID), escapeDriveQueryLiteral(seg), MimeTypeFolder)
			matches, err := a.listFilesQuery(ctx, q, nil)
			if err != nil {
				return nil, err
			}
			if len(matches) == 0 {
				return nil, fmt.Errorf("remote folder %q not found in My Drive", trimmed)
			}
			targetID = matches[0].ID
		}
	}

	kids, err := a.listChildrenByParentID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	out := make([]models.RemoteItem, 0, len(kids))
	for _, f := range kids {
		node := f.toCachedNode()
		rel := node.Name
		if trimmed != "" {
			rel = trimmed + "/" + node.Name
		}
		itemType := models.ItemTypeFile
		if IsFolderMime(node.MimeType) {
			itemType = models.ItemTypeFolder
		}
		out = append(out, models.RemoteItem{
			RelPath:     rel,
			ItemType:    itemType,
			RemoteID:    node.RemoteID,
			ParentID:    targetID,
			MimeType:    node.MimeType,
			Version:     node.Version,
			Size:        node.Size,
			Mtime:       node.Mtime,
			SHA256:      node.SHA256,
			MD5:         node.MD5,
			WebViewLink: node.WebViewLink,
			CanEdit:     node.CanEdit,
			CanTrash:    node.CanTrash,
			CanDelete:   node.CanDelete,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].ItemType == models.ItemTypeFolder) != (out[j].ItemType == models.ItemTypeFolder) {
			return out[i].ItemType == models.ItemTypeFolder
		}
		return strings.ToLower(path.Base(out[i].RelPath)) < strings.ToLower(path.Base(out[j].RelPath))
	})
	return out, nil
}

// DownloadToFile streams a binary file, exported Workspace document, or rendered .desktop link
// directly into an already-opened staging file descriptor while enforcing maxBytes and verifying
// response completeness.
func (a *Adapter) DownloadToFile(ctx context.Context, remote models.RemoteItem, dst *os.File, maxBytes *int64) error {
	if dst == nil {
		return errors.New("destination file is nil")
	}
	if err := dst.Truncate(0); err != nil {
		return err
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return err
	}

	if remote.ItemType == models.ItemTypeWorkspaceLink {
		data, err := RenderDesktopLink(strings.TrimSuffix(path.Base(remote.RelPath), ".desktop"), remote.WebViewLink)
		if err != nil {
			return err
		}
		if _, err := dst.Write(data); err != nil {
			_ = dst.Truncate(0)
			return err
		}
		return dst.Sync()
	}

	var reqURL string
	if remote.ItemType == models.ItemTypeWorkspaceExport {
		if remote.ExportMimeType == "" {
			return fmt.Errorf("missing export MIME type for workspace item %q", remote.RelPath)
		}
		params := url.Values{"mimeType": {remote.ExportMimeType}}
		reqURL = fmt.Sprintf("%s/drive/v3/files/%s/export?%s",
			a.Client.apiBaseURL, url.PathEscape(remote.RemoteID), params.Encode())
	} else {
		reqURL = fmt.Sprintf("%s/drive/v3/files/%s?alt=media",
			a.Client.apiBaseURL, url.PathEscape(remote.RemoteID))
	}

	resp, err := a.Client.doRaw(ctx, http.MethodGet, reqURL, "", nil, nil, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var reader io.Reader = resp.Body
	var limit int64
	if maxBytes != nil && *maxBytes > 0 {
		limit = *maxBytes
		reader = io.LimitReader(resp.Body, limit+1)
	}
	n, err := io.Copy(dst, reader)
	if err != nil {
		_ = dst.Truncate(0)
		return err
	}
	if limit > 0 && n > limit {
		_ = dst.Truncate(0)
		return fmt.Errorf("download exceeded max_file_size_mb limit (%d bytes)", limit)
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		_ = dst.Truncate(0)
		return fmt.Errorf("short download (%d of %d Content-Length bytes): %w", n, resp.ContentLength, io.ErrUnexpectedEOF)
	}
	if remote.ItemType == models.ItemTypeFile && remote.Size > 0 && n != remote.Size {
		_ = dst.Truncate(0)
		return fmt.Errorf("short download (%d of %d expected remote bytes): %w", n, remote.Size, io.ErrUnexpectedEOF)
	}
	return dst.Sync()
}

// DownloadFile downloads a binary file, exports a Workspace document, or renders a .desktop link
// atomically to destPath while enforcing maxBytes on response streams.
func (a *Adapter) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string, maxBytes *int64) error {
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".gdrive-sync-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := a.DownloadToFile(ctx, remote, tmp, maxBytes); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if remote.Mtime > 0 {
		sec := int64(remote.Mtime)
		nsec := int64((remote.Mtime - float64(sec)) * 1e9)
		_ = os.Chtimes(tmpPath, time.Unix(sec, nsec), time.Unix(sec, nsec))
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// GetFileMetadata fetches fresh metadata for a single remote file by ID.
func (a *Adapter) GetFileMetadata(ctx context.Context, fileID string) (driveFile, error) {
	params := url.Values{"fields": {fileFields}}
	var f driveFile
	err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/files/"+url.PathEscape(fileID), params, nil, &f, false)
	return f, err
}

func openRegularFileNoFollow(filePath string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("path %q is not a regular file", filePath)
	}
	return f, fi, nil
}

// UploadFile creates or updates a binary file in Google Drive. Uses multipart upload for files
// <= MultipartThreshold and resumable chunked upload for larger files.
func (a *Adapter) UploadFile(ctx context.Context, relPath, localPath, parentID string, existing *models.RemoteItem) (models.RemoteItem, error) {
	if existing != nil && existing.RemoteID != "" && existing.Version > 0 {
		cur, err := a.GetFileMetadata(ctx, existing.RemoteID)
		if err != nil {
			return models.RemoteItem{}, err
		}
		if cur.Trashed || int64(cur.Version) != existing.Version {
			return models.RemoteItem{}, fmt.Errorf("%w: remote file %q changed (version %d -> %d, trashed=%v)",
				models.ErrRemoteChanged, relPath, existing.Version, cur.Version, cur.Trashed)
		}
	}

	f, fi, err := openRegularFileNoFollow(localPath)
	if err != nil {
		return models.RemoteItem{}, err
	}
	defer f.Close()

	size := fi.Size()
	mtimeRFC := fi.ModTime().UTC().Format(time.RFC3339Nano)
	mimeType := mime.TypeByExtension(path.Ext(relPath))
	if mimeType == "" {
		mimeType = mime.TypeByExtension(filepath.Ext(localPath))
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	meta := map[string]any{
		"modifiedTime": mtimeRFC,
	}
	if existing == nil || existing.RemoteID == "" {
		if parentID == "" {
			var rerr error
			parentID, rerr = a.GetRootID(ctx)
			if rerr != nil {
				return models.RemoteItem{}, rerr
			}
		}
		meta["name"] = path.Base(relPath)
		meta["parents"] = []string{parentID}
	}

	threshold := a.MultipartThreshold
	if threshold <= 0 {
		threshold = MultipartUploadThreshold
	}

	var uploaded driveFile
	if size <= threshold {
		uploaded, err = a.uploadMultipart(ctx, meta, mimeType, f, existing)
	} else {
		uploaded, err = a.uploadResumable(ctx, meta, mimeType, f, size, existing)
	}
	if err != nil {
		return models.RemoteItem{}, err
	}

	node := uploaded.toCachedNode()
	return models.RemoteItem{
		RelPath:     relPath,
		ItemType:    models.ItemTypeFile,
		RemoteID:    node.RemoteID,
		ParentID:    node.ParentID,
		MimeType:    node.MimeType,
		Version:     node.Version,
		Size:        node.Size,
		Mtime:       node.Mtime,
		SHA256:      node.SHA256,
		MD5:         node.MD5,
		WebViewLink: node.WebViewLink,
		CanEdit:     node.CanEdit,
		CanTrash:    node.CanTrash,
		CanDelete:   node.CanDelete,
	}, nil
}

func (a *Adapter) uploadMultipart(ctx context.Context, meta map[string]any, mimeType string, f *os.File, existing *models.RemoteItem) (driveFile, error) {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return driveFile{}, err
	}
	content, err := io.ReadAll(f)
	if err != nil {
		return driveFile{}, err
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaHeader := make(textproto.MIMEHeader)
	metaHeader.Set("Content-Type", "application/json; charset=UTF-8")
	part1, err := mw.CreatePart(metaHeader)
	if err != nil {
		return driveFile{}, err
	}
	if _, err := part1.Write(metaJSON); err != nil {
		return driveFile{}, err
	}

	mediaHeader := make(textproto.MIMEHeader)
	mediaHeader.Set("Content-Type", mimeType)
	part2, err := mw.CreatePart(mediaHeader)
	if err != nil {
		return driveFile{}, err
	}
	if _, err := part2.Write(content); err != nil {
		return driveFile{}, err
	}
	if err := mw.Close(); err != nil {
		return driveFile{}, err
	}

	method := http.MethodPost
	endpoint := "/upload/drive/v3/files"
	if existing != nil && existing.RemoteID != "" {
		method = http.MethodPatch
		endpoint = "/upload/drive/v3/files/" + url.PathEscape(existing.RemoteID)
	}
	params := url.Values{
		"uploadType": {"multipart"},
		"fields":     {fileFields},
	}
	reqURL := a.Client.apiBaseURL + endpoint + "?" + params.Encode()
	resp, err := a.Client.doRaw(ctx, method, reqURL, "multipart/related; boundary="+mw.Boundary(), body.Bytes(), map[string]string{"Accept": "application/json"}, false)
	if err != nil {
		return driveFile{}, err
	}
	defer resp.Body.Close()

	raw, err := readBoundedBody(resp.Body, 4<<20)
	if err != nil {
		return driveFile{}, err
	}
	var out driveFile
	if err := json.Unmarshal(raw, &out); err != nil {
		return driveFile{}, err
	}
	return out, nil
}

func (a *Adapter) uploadResumable(ctx context.Context, meta map[string]any, mimeType string, f *os.File, totalSize int64, existing *models.RemoteItem) (driveFile, error) {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return driveFile{}, err
	}
	method := http.MethodPost
	endpoint := "/upload/drive/v3/files"
	if existing != nil && existing.RemoteID != "" {
		method = http.MethodPatch
		endpoint = "/upload/drive/v3/files/" + url.PathEscape(existing.RemoteID)
	}
	params := url.Values{
		"uploadType": {"resumable"},
		"fields":     {fileFields},
	}
	initURL := a.Client.apiBaseURL + endpoint + "?" + params.Encode()
	initHeaders := map[string]string{
		"X-Upload-Content-Type":   mimeType,
		"X-Upload-Content-Length": strconv.FormatInt(totalSize, 10),
	}
	initResp, err := a.Client.doRaw(ctx, method, initURL, "application/json; charset=UTF-8", metaJSON, initHeaders, false)
	if err != nil {
		return driveFile{}, err
	}
	sessionURI := initResp.Header.Get("Location")
	_, _ = io.Copy(io.Discard, io.LimitReader(initResp.Body, 64<<10))
	_ = initResp.Body.Close()
	if sessionURI == "" {
		return driveFile{}, errors.New("resumable upload initiation did not return a Location header")
	}
	if !a.Client.allowTestEndpoints {
		if err := validateGoogleEndpoint(sessionURI); err != nil {
			return driveFile{}, fmt.Errorf("unsafe resumable upload Location: %w", err)
		}
	}

	chunkSize := a.ResumableChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultResumableChunkSize
	}
	buf := make([]byte, chunkSize)
	var offset int64
	for offset < totalSize {
		toRead := chunkSize
		if remaining := totalSize - offset; remaining < toRead {
			toRead = remaining
		}
		n, err := io.ReadFull(f, buf[:toRead])
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return driveFile{}, err
		}
		chunk := buf[:n]
		end := offset + int64(n) - 1
		contentRange := fmt.Sprintf("bytes %d-%d/%d", offset, end, totalSize)

		var out driveFile
		done, err := a.uploadResumableChunk(ctx, sessionURI, mimeType, contentRange, chunk, &out)
		if err != nil {
			return driveFile{}, err
		}
		offset += int64(n)
		if done {
			return out, nil
		}
	}
	return driveFile{}, errors.New("resumable upload ended without final Drive metadata response")
}

func (a *Adapter) uploadResumableChunk(
	ctx context.Context,
	sessionURI string,
	mimeType string,
	contentRange string,
	chunk []byte,
	out *driveFile,
) (bool, error) {
	for attempt := 0; ; attempt++ {
		tok, err := a.Client.getValidAccessToken(ctx, false)
		if err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(chunk))
		if err != nil {
			return false, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", mimeType)
		req.Header.Set("Content-Range", contentRange)

		resp, err := a.Client.httpClient.Do(req)
		if err != nil {
			return false, sanitizeTransportError(err, sessionURI)
		}
		if resp.StatusCode == http.StatusPermanentRedirect { // 308 Resume Incomplete
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			return false, nil
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			raw, rerr := readBoundedBody(resp.Body, 4<<20)
			_ = resp.Body.Close()
			if rerr != nil {
				return false, rerr
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return false, err
			}
			return true, nil
		}

		errBody, _ := readBoundedBody(resp.Body, 256<<10)
		_ = resp.Body.Close()
		apiErr := parseAPIError(resp.StatusCode, resp.Header, errBody, false)
		if attempt < a.Client.maxRetries && isRetryableStatus(resp.StatusCode, apiErr) {
			var retryAfter time.Duration
			var rle *models.RateLimitError
			if errors.As(apiErr, &rle) {
				retryAfter = rle.RetryAfter
			}
			if serr := a.Client.retrySleep(ctx, backoffDelay(attempt, retryAfter)); serr != nil {
				return false, serr
			}
			continue
		}
		return false, apiErr
	}
}

// Mkdir creates a new folder named name under parentID in My Drive.
func (a *Adapter) Mkdir(ctx context.Context, relPath, parentID string) (models.RemoteItem, error) {
	if parentID == "" {
		var err error
		parentID, err = a.GetRootID(ctx)
		if err != nil {
			return models.RemoteItem{}, err
		}
	}
	payload := map[string]any{
		"name":     path.Base(relPath),
		"mimeType": MimeTypeFolder,
		"parents":  []string{parentID},
	}
	params := url.Values{"fields": {fileFields}}
	var created driveFile
	if err := a.Client.doJSON(ctx, http.MethodPost, "/drive/v3/files", params, payload, &created, false); err != nil {
		return models.RemoteItem{}, err
	}
	node := created.toCachedNode()
	return models.RemoteItem{
		RelPath:     relPath,
		ItemType:    models.ItemTypeFolder,
		RemoteID:    node.RemoteID,
		ParentID:    node.ParentID,
		MimeType:    node.MimeType,
		Version:     node.Version,
		Mtime:       node.Mtime,
		WebViewLink: node.WebViewLink,
		CanEdit:     node.CanEdit,
		CanTrash:    node.CanTrash,
		CanDelete:   node.CanDelete,
	}, nil
}

// Delete trashes or permanently deletes a remote item. For folders, refuses to delete if
// non-trashed children remain remotely (returning ErrRemoteFolderNotEmpty).
func (a *Adapter) Delete(ctx context.Context, remote models.RemoteItem, useTrash bool) error {
	if remote.RemoteID == "" {
		return errors.New("cannot delete remote item with empty RemoteID")
	}
	if remote.ItemType == models.ItemTypeFolder {
		q := fmt.Sprintf("'%s' in parents and trashed = false", escapeDriveQueryLiteral(remote.RemoteID))
		params := url.Values{
			"spaces":   {"drive"},
			"q":        {q},
			"pageSize": {"1"},
			"fields":   {"files(id)"},
		}
		var resp fileListResponse
		if err := a.Client.doJSON(ctx, http.MethodGet, "/drive/v3/files", params, nil, &resp, false); err != nil {
			return err
		}
		if len(resp.Files) > 0 {
			return fmt.Errorf("%w: %s", models.ErrRemoteFolderNotEmpty, remote.RelPath)
		}
	}

	if useTrash {
		payload := map[string]any{"trashed": true}
		return a.Client.doJSON(ctx, http.MethodPatch, "/drive/v3/files/"+url.PathEscape(remote.RemoteID), nil, payload, nil, false)
	}
	return a.Client.doJSON(ctx, http.MethodDelete, "/drive/v3/files/"+url.PathEscape(remote.RemoteID), nil, nil, nil, false)
}
