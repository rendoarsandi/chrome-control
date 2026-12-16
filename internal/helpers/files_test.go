package helpers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rendoarsandi/chrome-control/internal/errs"
)

func TestLoadHelperFilesContainment(t *testing.T) {
	base := t.TempDir()
	allowedDir := filepath.Join(base, "helpers")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	allowedFile := filepath.Join(allowedDir, "ok.js")
	if err := os.WriteFile(allowedFile, []byte("var ok = 1;"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret.js")
	if err := os.WriteFile(outsideFile, []byte("var secret = 'TOP_SECRET';"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(allowedDir, "escape.js")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}

	// Empty policy rejects any requested helper file.
	if _, err := LoadHelperFiles([]string{outsideFile}, LoadPolicy{}); err == nil {
		t.Fatal("expected error when CHROME_HELPER_FILES and CHROME_HELPER_DIR are empty")
	} else {
		var ce *errs.ControlError
		if !errors.As(err, &ce) || ce.Code != "HELPER_PATH_FORBIDDEN" || !strings.Contains(ce.Recovery, "CHROME_HELPER_FILES") {
			t.Fatalf("unexpected error: %#v", err)
		}
	}

	// Explicitly allowlisted file succeeds, while unallowlisted file fails.
	srcs, err := LoadHelperFiles([]string{allowedFile}, LoadPolicy{AllowedFiles: []string{allowedFile}})
	if err != nil || len(srcs) != 1 || srcs[0].Code != "var ok = 1;" {
		t.Fatalf("expected allowlisted file to load, got srcs=%+v err=%v", srcs, err)
	}
	if _, err := LoadHelperFiles([]string{outsideFile}, LoadPolicy{AllowedFiles: []string{allowedFile}}); err == nil {
		t.Fatal("expected outside file to be rejected when not in AllowedFiles")
	}

	// AllowedDir allows files inside it, rejects outside files and escaping symlinks.
	srcs, err = LoadHelperFiles([]string{allowedFile}, LoadPolicy{AllowedDir: allowedDir})
	if err != nil || len(srcs) != 1 {
		t.Fatalf("expected file inside AllowedDir to load, got srcs=%+v err=%v", srcs, err)
	}
	if _, err := LoadHelperFiles([]string{outsideFile}, LoadPolicy{AllowedDir: allowedDir}); err == nil {
		t.Fatal("expected outside file to be rejected against AllowedDir")
	}
	if _, err := LoadHelperFiles([]string{escapeLink}, LoadPolicy{AllowedDir: allowedDir}); err == nil {
		t.Fatal("expected escaping symlink to be rejected against AllowedDir")
	}
}
