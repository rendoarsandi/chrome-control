package safepath

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrInvalidPath indicates an empty, relative, or malformed path.
	ErrInvalidPath = errors.New("path must be an absolute local path")
	// ErrNoAllowedRoots indicates no allowed root directories are configured.
	ErrNoAllowedRoots = errors.New("no allowed root directories are configured")
	// ErrOutsideRoot indicates the canonical target path escapes all allowed roots.
	ErrOutsideRoot = errors.New("path is outside allowed root directories")
	// ErrFileExists indicates the destination file already exists and overwrite is disabled.
	ErrFileExists = errors.New("destination file already exists")
	// ErrNotRegularFile indicates the target is a directory, symlink, or special file.
	ErrNotRegularFile = errors.New("path is not a regular file")
	// ErrFileTooLarge indicates the file exceeds the configured byte limit.
	ErrFileTooLarge = errors.New("file exceeds maximum allowed size")
)

// Resolved holds a validated canonical path and its enclosing allowed root.
type Resolved struct {
	RootDir  string
	RelPath  string
	FullPath string
}

// WriteOptions controls safe file creation and atomic replacement inside an os.Root.
type WriteOptions struct {
	Perm          os.FileMode
	Overwrite     bool
	CreateRoot    bool
	CreateParents bool
}

// DefaultExportDir returns the safe server-managed directory used when CHROME_ALLOWED_DIRS is unset.
func DefaultExportDir() string {
	return filepath.Join(os.TempDir(), "chrome-control-exports")
}

// CanonicalizePath resolves symlinks on an existing path or on its deepest existing ancestor
// for paths that do not yet exist. Dangling symlinks are followed and resolved so they cannot
// bypass containment checks.
func CanonicalizePath(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", ErrInvalidPath
	}
	return canonicalize(filepath.Clean(p), 0)
}

func canonicalize(clean string, depth int) (string, error) {
	if depth > 40 {
		return "", fmt.Errorf("%w: too many symlink levels", ErrOutsideRoot)
	}
	cur := clean
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// Check if cur itself is a dangling symlink before walking up.
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			linkTarget, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(cur), linkTarget)
			}
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(linkTarget))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return canonicalize(filepath.Join(parts...), depth+1)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// ResolvePath validates that targetPath is an absolute path contained strictly beneath one of allowedRoots
// (not equal to a root directory itself).
func ResolvePath(targetPath string, allowedRoots []string) (Resolved, error) {
	return resolve(targetPath, allowedRoots, false)
}

// ResolveDir validates that targetPath is an absolute path equal to or contained beneath one of allowedRoots.
func ResolveDir(targetPath string, allowedRoots []string) (Resolved, error) {
	return resolve(targetPath, allowedRoots, true)
}

func resolve(targetPath string, allowedRoots []string, allowRootSelf bool) (Resolved, error) {
	if targetPath == "" || !filepath.IsAbs(targetPath) {
		return Resolved{}, ErrInvalidPath
	}
	if len(allowedRoots) == 0 {
		return Resolved{}, ErrNoAllowedRoots
	}
	canonTarget, err := CanonicalizePath(targetPath)
	if err != nil {
		return Resolved{}, err
	}
	for _, root := range allowedRoots {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		canonRoot, err := CanonicalizePath(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(canonRoot, canonTarget)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		if rel == "." && !allowRootSelf {
			return Resolved{}, ErrNotRegularFile
		}
		return Resolved{
			RootDir:  canonRoot,
			RelPath:  rel,
			FullPath: canonTarget,
		}, nil
	}
	return Resolved{}, ErrOutsideRoot
}

// ReadFile reads a regular file contained within allowedRoots via os.Root, enforcing maxBytes if > 0.
func ReadFile(targetPath string, allowedRoots []string, maxBytes int64) ([]byte, Resolved, error) {
	res, err := ResolvePath(targetPath, allowedRoots)
	if err != nil {
		return nil, Resolved{}, err
	}
	root, err := os.OpenRoot(res.RootDir)
	if err != nil {
		return nil, res, err
	}
	defer root.Close()

	f, err := root.Open(res.RelPath)
	if err != nil {
		return nil, res, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, res, err
	}
	if !info.Mode().IsRegular() {
		return nil, res, ErrNotRegularFile
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, res, ErrFileTooLarge
	}
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, res, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, res, ErrFileTooLarge
	}
	return data, res, nil
}

// WriteFile writes data to targetPath inside allowedRoots using os.Root.
// When opts.Overwrite is false, it atomically fails with ErrFileExists if the file already exists.
// When opts.Overwrite is true, it refuses symlinks/directories and performs atomic temp-file write + rename inside os.Root.
func WriteFile(targetPath string, allowedRoots []string, data []byte, opts WriteOptions) (Resolved, error) {
	return writeStream(targetPath, allowedRoots, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}, opts)
}

// CopyFile copies a regular file from srcPath (jailed to srcRootDir if non-empty) to destPath inside allowedDestRoots.
func CopyFile(srcRootDir, srcPath, destPath string, allowedDestRoots []string, opts WriteOptions) (Resolved, error) {
	res, err := ResolvePath(destPath, allowedDestRoots)
	if err != nil {
		return Resolved{}, err
	}

	var srcFile *os.File
	var srcRoot *os.Root
	if srcRootDir != "" {
		srcRes, serr := ResolvePath(srcPath, []string{srcRootDir})
		if serr != nil {
			return res, serr
		}
		srcRoot, serr = os.OpenRoot(srcRes.RootDir)
		if serr != nil {
			return res, serr
		}
		defer srcRoot.Close()
		srcFile, serr = srcRoot.Open(srcRes.RelPath)
		if serr != nil {
			return res, serr
		}
	} else {
		var serr error
		srcFile, serr = os.Open(srcPath)
		if serr != nil {
			return res, serr
		}
	}
	defer srcFile.Close()

	info, err := srcFile.Stat()
	if err != nil {
		return res, err
	}
	if !info.Mode().IsRegular() {
		return res, ErrNotRegularFile
	}

	return writeStream(destPath, allowedDestRoots, func(w io.Writer) error {
		_, err := io.Copy(w, srcFile)
		return err
	}, opts)
}

func writeStream(targetPath string, allowedRoots []string, writeFn func(io.Writer) error, opts WriteOptions) (Resolved, error) {
	res, err := ResolvePath(targetPath, allowedRoots)
	if err != nil {
		return Resolved{}, err
	}
	if info, lerr := os.Lstat(targetPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return res, ErrNotRegularFile
	}
	perm := opts.Perm
	if perm == 0 {
		perm = 0o644
	}
	if opts.CreateRoot {
		if err := os.MkdirAll(res.RootDir, 0o755); err != nil {
			return res, err
		}
	}
	root, err := os.OpenRoot(res.RootDir)
	if err != nil {
		return res, err
	}
	defer root.Close()

	relDir := filepath.Dir(res.RelPath)
	if opts.CreateParents && relDir != "." && relDir != "" {
		if err := root.MkdirAll(relDir, 0o755); err != nil {
			return res, err
		}
	}

	if !opts.Overwrite {
		f, err := root.OpenFile(res.RelPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return res, ErrFileExists
			}
			return res, err
		}
		if err := writeFn(f); err != nil {
			_ = f.Close()
			_ = root.Remove(res.RelPath)
			return res, err
		}
		if err := f.Close(); err != nil {
			_ = root.Remove(res.RelPath)
			return res, err
		}
		return res, nil
	}

	// Overwrite mode: never replace a directory or symlink; write atomically to a sibling temp file then rename.
	if info, lerr := root.Lstat(res.RelPath); lerr == nil {
		if !info.Mode().IsRegular() {
			return res, ErrNotRegularFile
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return res, lerr
	}

	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmpName := fmt.Sprintf(".%s.tmp-%s", filepath.Base(res.RelPath), hex.EncodeToString(rnd[:]))
	tmpRel := tmpName
	if relDir != "." && relDir != "" {
		tmpRel = filepath.Join(relDir, tmpName)
	}
	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return res, err
	}
	if err := writeFn(f); err != nil {
		_ = f.Close()
		_ = root.Remove(tmpRel)
		return res, err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpRel)
		return res, err
	}
	if err := root.Rename(tmpRel, res.RelPath); err != nil {
		_ = root.Remove(tmpRel)
		return res, err
	}
	return res, nil
}

// RemoveFile deletes a regular file inside allowedRoots via os.Root, refusing directories and symlinks.
func RemoveFile(targetPath string, allowedRoots []string) (Resolved, error) {
	res, err := ResolvePath(targetPath, allowedRoots)
	if err != nil {
		return Resolved{}, err
	}
	if info, lerr := os.Lstat(targetPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return res, ErrNotRegularFile
	}
	root, err := os.OpenRoot(res.RootDir)
	if err != nil {
		return res, err
	}
	defer root.Close()

	info, err := root.Lstat(res.RelPath)
	if err != nil {
		return res, err
	}
	if !info.Mode().IsRegular() {
		return res, ErrNotRegularFile
	}
	if err := root.Remove(res.RelPath); err != nil {
		return res, err
	}
	return res, nil
}

// ReadDir lists directory entries inside allowedRoots via os.Root.
func ReadDir(dirPath string, allowedRoots []string) (Resolved, []os.DirEntry, error) {
	res, err := ResolveDir(dirPath, allowedRoots)
	if err != nil {
		return Resolved{}, nil, err
	}
	root, err := os.OpenRoot(res.RootDir)
	if err != nil {
		return res, nil, err
	}
	defer root.Close()

	f, err := root.Open(res.RelPath)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return res, nil, err
	}
	if !info.IsDir() {
		return res, nil, ErrNotRegularFile
	}
	entries, err := f.ReadDir(-1)
	if err != nil {
		return res, nil, err
	}
	return res, entries, nil
}
