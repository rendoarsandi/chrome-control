package helpers

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/rendoarsandi/chrome-control/internal/errs"
	"github.com/rendoarsandi/chrome-control/internal/safepath"
)

const (
	MaxFileBytes  = 65536
	MaxTotalBytes = 131072
)

// HelperSource represents one assistant-authored JS helper file loaded from disk.
type HelperSource struct {
	Path string
	Code string
	Hash string
}

// LoadPolicy defines which helper files or helper directory the server permits browser_exec to load.
type LoadPolicy struct {
	AllowedFiles []string
	AllowedDir   string
}

// LoadHelperFiles reads explicitly allowlisted assistant-authored helper files with strict containment and size bounds.
func LoadHelperFiles(paths []string, policy LoadPolicy) ([]HelperSource, error) {
	if len(paths) == 0 {
		return nil, nil
	}

	allowedSet := make(map[string]bool, len(policy.AllowedFiles))
	for _, ap := range policy.AllowedFiles {
		if canon, err := safepath.CanonicalizePath(ap); err == nil {
			allowedSet[canon] = true
		}
	}

	seen := make(map[string]bool, len(paths))
	var sources []HelperSource
	total := 0

	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, errs.New(
				"HELPER_PATH_INVALID",
				"Helper paths must be absolute.",
				"Use an absolute path configured in CHROME_HELPER_FILES or inside CHROME_HELPER_DIR.",
				nil,
			)
		}

		canon, err := safepath.CanonicalizePath(p)
		if err != nil {
			return nil, errs.New(
				"HELPER_PATH_FORBIDDEN",
				"Helper file is not allowed: "+p,
				"Configure allowed helper files via CHROME_HELPER_FILES or CHROME_HELPER_DIR in the MCP server environment.",
				nil,
			)
		}

		var rootDir string
		switch {
		case policy.AllowedDir != "":
			if res, rerr := safepath.ResolvePath(p, []string{policy.AllowedDir}); rerr == nil {
				rootDir = res.RootDir
				canon = res.FullPath
			}
		}
		if rootDir == "" && allowedSet[canon] {
			rootDir = filepath.Dir(canon)
		}
		if rootDir == "" {
			return nil, errs.New(
				"HELPER_PATH_FORBIDDEN",
				"Helper file is outside CHROME_HELPER_FILES and CHROME_HELPER_DIR: "+p,
				"Add the file to CHROME_HELPER_FILES or place it inside CHROME_HELPER_DIR in the MCP server environment.",
				nil,
			)
		}

		if seen[canon] {
			continue
		}
		seen[canon] = true

		data, _, err := safepath.ReadFile(canon, []string{rootDir}, MaxFileBytes)
		if err != nil {
			if errors.Is(err, safepath.ErrFileTooLarge) || errors.Is(err, safepath.ErrNotRegularFile) {
				return nil, errs.New(
					"HELPER_FILE_LIMIT",
					"Helpers must be regular files of at most 64 KiB each and 128 KiB total.",
					"Provide smaller regular helper files.",
					nil,
				)
			}
			if errors.Is(err, safepath.ErrOutsideRoot) {
				return nil, errs.New(
					"HELPER_PATH_FORBIDDEN",
					"Helper file escapes the allowed helper root: "+p,
					"Add the file to CHROME_HELPER_FILES or place it inside CHROME_HELPER_DIR in the MCP server environment.",
					nil,
				)
			}
			return nil, errs.New(
				"HELPER_FILE_UNAVAILABLE",
				"Could not read helper file: "+p,
				"Check the file path and host filesystem permissions.",
				nil,
			)
		}

		total += len(data)
		if len(data) > MaxFileBytes || total > MaxTotalBytes {
			return nil, errs.New(
				"HELPER_FILE_LIMIT",
				"Helper files exceed the size limit.",
				"Provide smaller helper files.",
				nil,
			)
		}
		sum := sha256.Sum256(data)
		sources = append(sources, HelperSource{
			Path: canon,
			Code: string(data),
			Hash: hex.EncodeToString(sum[:]),
		})
	}
	return sources, nil
}
