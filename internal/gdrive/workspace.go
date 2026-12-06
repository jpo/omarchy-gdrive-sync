package gdrive

import (
	"fmt"
	"net/url"
	"strings"
)

const (
	MimeTypeFolder   = "application/vnd.google-apps.folder"
	MimeTypeShortcut = "application/vnd.google-apps.shortcut"
	MimeTypeDoc      = "application/vnd.google-apps.document"
	MimeTypeSheet    = "application/vnd.google-apps.spreadsheet"
	MimeTypeSlide    = "application/vnd.google-apps.presentation"
	MimeTypeDrawing  = "application/vnd.google-apps.drawing"
	MimeTypeScript   = "application/vnd.google-apps.script"
	MimeTypeForm     = "application/vnd.google-apps.form"
	MimeTypeSite     = "application/vnd.google-apps.site"
	MimeTypeMap      = "application/vnd.google-apps.map"
	MimeTypeJam      = "application/vnd.google-apps.jam"

	workspacePrefix = "application/vnd.google-apps."
)

// IsFolderMime reports whether mimeType represents a Google Drive folder.
func IsFolderMime(mimeType string) bool {
	return mimeType == MimeTypeFolder
}

// IsShortcutMime reports whether mimeType represents a Google Drive shortcut.
func IsShortcutMime(mimeType string) bool {
	return mimeType == MimeTypeShortcut
}

// IsWorkspaceMime reports whether mimeType represents a native Google Workspace document
// (Docs, Sheets, Slides, Forms, etc., excluding folders and shortcuts).
func IsWorkspaceMime(mimeType string) bool {
	return strings.HasPrefix(mimeType, workspacePrefix) &&
		mimeType != MimeTypeFolder &&
		mimeType != MimeTypeShortcut
}

// ShortTypeLabel returns a compact CLI label for a Drive MIME type.
func ShortTypeLabel(mimeType string) string {
	switch mimeType {
	case MimeTypeFolder:
		return "folder"
	case MimeTypeShortcut:
		return "shortcut"
	case MimeTypeDoc:
		return "gdoc"
	case MimeTypeSheet:
		return "gsheet"
	case MimeTypeSlide:
		return "gslide"
	case MimeTypeDrawing:
		return "gdraw"
	case MimeTypeForm:
		return "gform"
	case MimeTypeScript:
		return "gscript"
	case MimeTypeSite:
		return "gsite"
	case MimeTypeMap:
		return "gmap"
	case MimeTypeJam:
		return "gjam"
	default:
		if strings.HasPrefix(mimeType, workspacePrefix) {
			return "gapp"
		}
		return "file"
	}
}

// ExportTarget returns the default read-only export MIME type and file extension
// for a Google Workspace MIME type, or ok=false if the type cannot be exported.
func ExportTarget(mimeType string) (exportMime string, ext string, ok bool) {
	switch mimeType {
	case MimeTypeDoc:
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".docx", true
	case MimeTypeSheet:
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".xlsx", true
	case MimeTypeSlide:
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation", ".pptx", true
	case MimeTypeDrawing:
		return "image/svg+xml", ".svg", true
	case MimeTypeScript:
		return "application/vnd.google-apps.script+json", ".json", true
	default:
		return "", "", false
	}
}

// WorkspaceLinkFilename returns the local .desktop filename for a Google Workspace doc.
func WorkspaceLinkFilename(name, mimeType string) string {
	label := ShortTypeLabel(mimeType)
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".desktop") {
		return name
	}
	suffix := "." + label + ".desktop"
	if strings.HasSuffix(lower, "."+label) {
		return name + ".desktop"
	}
	return name + suffix
}

// WorkspaceExportFilename returns the local exported filename and export MIME type for a
// Google Workspace doc, or ok=false if the type is not exportable.
func WorkspaceExportFilename(name, mimeType string) (filename string, exportMime string, ok bool) {
	exportMime, ext, ok := ExportTarget(mimeType)
	if !ok {
		return "", "", false
	}
	if strings.HasSuffix(strings.ToLower(name), ext) {
		return name, exportMime, true
	}
	return name + ext, exportMime, true
}

func sanitizeDesktopValue(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// ValidateWorkspaceURL ensures a Google Workspace link target is a safe HTTPS URL on a Google domain.
func ValidateWorkspaceURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("invalid workspace URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("refusing non-HTTPS workspace URL scheme %q", u.Scheme)
	}
	if !isAllowedHostSuffix(u.Hostname(), []string{"google.com"}) {
		return "", fmt.Errorf("refusing workspace URL on non-Google host %q", u.Hostname())
	}
	s := u.String()
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("workspace URL contains control characters")
		}
	}
	return s, nil
}

// RenderDesktopLink builds a safe FreeDesktop Type=Link .desktop file opening the Google Doc in a browser.
func RenderDesktopLink(name, webViewLink string) ([]byte, error) {
	safeURL, err := ValidateWorkspaceURL(webViewLink)
	if err != nil {
		return nil, err
	}
	safeName := sanitizeDesktopValue(name)
	if safeName == "" {
		safeName = "Google Drive Document"
	}
	content := fmt.Sprintf("[Desktop Entry]\nType=Link\nName=%s\nURL=%s\nIcon=text-html\n", safeName, safeURL)
	return []byte(content), nil
}
