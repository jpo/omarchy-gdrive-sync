package ignore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathFilterGlobAndInclude(t *testing.T) {
	f := New(
		[]string{".DS_Store", "*.swp", ".git/**", "docs/private-*/**", "build/*.o"},
		[]string{"docs", "projects/alpha"},
	)
	f.AddExcludedPrefix(".gdrive-sync-trash")

	if !f.ShouldSync("docs", true) {
		t.Fatal("docs dir should be synced")
	}
	if !f.ShouldSync("projects", true) {
		t.Fatal("ancestor dir of included folder should be traversable")
	}
	if f.ShouldSync("projects/beta/file.txt", false) {
		t.Fatal("projects/beta should be excluded by include_folders")
	}
	if f.ShouldSync("docs/.DS_Store", false) {
		t.Fatal(".DS_Store should be ignored")
	}
	if f.ShouldSync("docs/note.swp", false) {
		t.Fatal("*.swp should be ignored")
	}
	if f.ShouldSync("docs/.git/config", false) {
		t.Fatal(".git/** should be ignored")
	}
	if f.ShouldSync("docs/private-1/secret.txt", false) {
		t.Fatal("docs/private-*/** should be ignored")
	}
	if f.ShouldSync("docs/.gdrive-sync-tmp-1234", false) {
		t.Fatal("temp files must always be ignored")
	}
	if f.ShouldSync(".gdrive-sync-trash/a", false) {
		t.Fatal("excluded prefix must be ignored")
	}
	if !f.ShouldSync("docs/report.pdf", false) {
		t.Fatal("docs/report.pdf should be synced")
	}
}

func TestFromLocalDirLoadsGDriveIgnore(t *testing.T) {
	dir := t.TempDir()
	content := "# comment\n*.tmp\nsecrets/**\n"
	if err := os.WriteFile(filepath.Join(dir, ".gdriveignore"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := FromLocalDir(dir, []string{".DS_Store"}, nil)
	if err != nil {
		t.Fatalf("FromLocalDir failed: %v", err)
	}
	if !f.IsIgnored("a/b.tmp") {
		t.Fatal("expected *.tmp to be ignored")
	}
	if !f.IsIgnored("secrets/key.pem") {
		t.Fatal("expected secrets/** to be ignored")
	}
	if f.IsIgnored("notes.md") {
		t.Fatal("notes.md should not be ignored")
	}

	sig1 := f.Signature()
	f2 := New([]string{".DS_Store", "*.tmp"}, nil)
	if sig1 == f2.Signature() {
		t.Fatal("expected different signatures for different rules")
	}
}

func TestFromLocalDirRejectsNonRegularGDriveIgnore(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".gdriveignore"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := FromLocalDir(dir, nil, nil); err == nil {
		t.Fatal("expected error when .gdriveignore is a directory")
	}
}

func TestFromLocalDirRejectsSymlinkGDriveIgnore(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "sync")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(tmp, "outside.ignore")
	if err := os.WriteFile(outside, []byte("*.tmp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".gdriveignore")); err != nil {
		t.Fatal(err)
	}
	if _, err := FromLocalDir(dir, nil, nil); err == nil {
		t.Fatal("expected error when .gdriveignore is a symlink")
	}
}
