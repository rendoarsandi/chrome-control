package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathContainmentAndSymlinks(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	sibling := filepath.Join(base, "allowed-sibling")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{allowed, sibling, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	insideFile := filepath.Join(allowed, "ok.txt")
	if err := os.WriteFile(insideFile, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid existing and non-existing paths inside allowed root.
	if res, err := ResolvePath(insideFile, []string{allowed}); err != nil || res.RelPath != "ok.txt" {
		t.Fatalf("expected inside file to resolve, got res=%+v err=%v", res, err)
	}
	if res, err := ResolvePath(filepath.Join(allowed, "sub", "new.txt"), []string{allowed}); err != nil || res.RelPath != filepath.Join("sub", "new.txt") {
		t.Fatalf("expected new path inside root to resolve, got res=%+v err=%v", res, err)
	}

	// Relative path rejected.
	if _, err := ResolvePath("relative/file.txt", []string{allowed}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("expected ErrInvalidPath, got %v", err)
	}

	// Empty allowed roots rejected.
	if _, err := ResolvePath(insideFile, nil); !errors.Is(err, ErrNoAllowedRoots) {
		t.Fatalf("expected ErrNoAllowedRoots, got %v", err)
	}

	// Root itself rejected by ResolvePath, accepted by ResolveDir.
	if _, err := ResolvePath(allowed, []string{allowed}); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("expected ErrNotRegularFile for root self, got %v", err)
	}
	if res, err := ResolveDir(allowed, []string{allowed}); err != nil || res.RelPath != "." {
		t.Fatalf("expected ResolveDir on root self to succeed, got res=%+v err=%v", res, err)
	}

	// Prefix collision and .. traversal rejected.
	if _, err := ResolvePath(filepath.Join(sibling, "file.txt"), []string{allowed}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for prefix-colliding sibling, got %v", err)
	}
	if _, err := ResolvePath(filepath.Join(allowed, "..", "outside", "secret.txt"), []string{allowed}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for traversal, got %v", err)
	}

	// Symlink to outside file rejected.
	escapeFileLink := filepath.Join(allowed, "escape-file")
	if err := os.Symlink(outsideFile, escapeFileLink); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolvePath(escapeFileLink, []string{allowed}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for escaping file symlink, got %v", err)
	}

	// Symlink to outside directory rejected.
	escapeDirLink := filepath.Join(allowed, "escape-dir")
	if err := os.Symlink(outside, escapeDirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolvePath(filepath.Join(escapeDirLink, "new.txt"), []string{allowed}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for escaping dir symlink, got %v", err)
	}

	// Dangling symlink pointing outside root rejected.
	danglingEscape := filepath.Join(allowed, "dangling-escape")
	if err := os.Symlink(filepath.Join(outside, "will-not-create.txt"), danglingEscape); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolvePath(danglingEscape, []string{allowed}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for dangling escaping symlink, got %v", err)
	}
}

func TestWriteReadCopyRemoveFile(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(allowed, "report.txt")

	// Write new file succeeds.
	if _, err := WriteFile(target, []string{allowed}, []byte("v1"), WriteOptions{Perm: 0o644}); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Default write refuses overwrite.
	if _, err := WriteFile(target, []string{allowed}, []byte("v2"), WriteOptions{Perm: 0o644}); !errors.Is(err, ErrFileExists) {
		t.Fatalf("expected ErrFileExists on overwrite=false, got %v", err)
	}

	// Explicit overwrite atomically replaces content.
	if _, err := WriteFile(target, []string{allowed}, []byte("v2-updated"), WriteOptions{Perm: 0o644, Overwrite: true}); err != nil {
		t.Fatalf("WriteFile overwrite=true failed: %v", err)
	}

	// ReadFile enforces maxBytes.
	if _, _, err := ReadFile(target, []string{allowed}, 4); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge, got %v", err)
	}
	got, _, err := ReadFile(target, []string{allowed}, 64)
	if err != nil || string(got) != "v2-updated" {
		t.Fatalf("ReadFile got %q err=%v", string(got), err)
	}

	// Internal symlink cannot be overwritten or removed.
	internalLink := filepath.Join(allowed, "link.txt")
	if err := os.Symlink(target, internalLink); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(internalLink, []string{allowed}, []byte("bad"), WriteOptions{Overwrite: true}); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("expected ErrNotRegularFile writing through symlink, got %v", err)
	}
	if _, err := RemoveFile(internalLink, []string{allowed}); !errors.Is(err, ErrNotRegularFile) {
		t.Fatalf("expected ErrNotRegularFile removing symlink, got %v", err)
	}

	// CopyFile copies safely and respects no-overwrite.
	srcDir := filepath.Join(base, "downloads")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcDir, "dl-1")
	if err := os.WriteFile(srcFile, []byte("downloaded-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	destFile := filepath.Join(allowed, "copied.txt")
	if _, err := CopyFile(srcDir, srcFile, destFile, []string{allowed}, WriteOptions{Perm: 0o644}); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}
	if _, err := CopyFile(srcDir, srcFile, destFile, []string{allowed}, WriteOptions{Perm: 0o644}); !errors.Is(err, ErrFileExists) {
		t.Fatalf("expected ErrFileExists on second CopyFile, got %v", err)
	}
	if _, err := CopyFile(srcDir, srcFile, filepath.Join(outside, "escape.txt"), []string{allowed}, WriteOptions{Perm: 0o644}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot on outside CopyFile, got %v", err)
	}

	// RemoveFile deletes regular file inside allowed root and refuses outside root.
	outsideVictim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(outsideVictim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveFile(outsideVictim, []string{allowed}); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot on outside RemoveFile, got %v", err)
	}
	if _, err := os.Stat(outsideVictim); err != nil {
		t.Fatalf("outside victim should still exist: %v", err)
	}
	if _, err := RemoveFile(target, []string{allowed}); err != nil {
		t.Fatalf("RemoveFile inside root failed: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected target to be deleted, stat err=%v", err)
	}
}
