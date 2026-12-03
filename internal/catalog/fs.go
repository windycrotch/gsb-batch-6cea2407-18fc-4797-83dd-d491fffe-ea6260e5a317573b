// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// joinPath joins path elements with the platform separator.
func joinPath(elements ...string) string {
	return filepath.Join(elements...)
}

// ensureDir creates a directory (and its parents) with the given permissions.
func ensureDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

// removeAll removes a path and everything below it. A missing path is not an error.
func removeAll(path string) error {
	if path == "" {
		return nil
	}
	if err := os.RemoveAll(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

// writeFileAtomic writes data to a file by first writing a temporary sibling
// file and then renaming it into place, so readers never observe a partial file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := ensureDir(dir); err != nil {
		return err
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return errors.Join(err, removeAll(tmp))
	}

	if err := os.Rename(tmp, path); err != nil {
		return errors.Join(err, removeAll(tmp))
	}

	return nil
}

// copyFile copies a single file from src to dst, creating parent directories.
// The destination is written atomically so a concurrent reader never sees a
// partially copied file.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := ensureDir(filepath.Dir(dst)); err != nil {
		return err
	}

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return errors.Join(err, removeAll(tmp))
	}

	if err := out.Close(); err != nil {
		return errors.Join(err, removeAll(tmp))
	}

	if err := os.Rename(tmp, dst); err != nil {
		return errors.Join(err, removeAll(tmp))
	}

	return nil
}

// CopyFile copies a single file from src to dst, creating parent directories
// and writing the destination atomically.
func CopyFile(src, dst string) error {
	return copyFile(src, dst)
}

// replaceLink atomically points name at target. It first tries a symbolic link
// (so the catalog directory stays relocatable); when symlink creation is not
// permitted — notably on Windows without developer mode or the symlink
// privilege — it falls back to a pointer file containing the target path.
// Either form is resolved by readLink.
func replaceLink(name, target string) error {
	tmp := name + ".linktmp"
	_ = removeAll(tmp)

	if err := os.Symlink(target, tmp); err == nil {
		if renameErr := os.Rename(tmp, name); renameErr == nil {
			return nil
		} else {
			// A failed rename still leaves the fallback path available below.
			removeAll(tmp)
		}
	} else {
		// Any symlink failure (missing privilege, unsupported filesystem, ...)
		// falls through to the pointer-file approach.
		removeAll(tmp)
	}

	// Pointer-file fallback.
	if err := writeFileAtomic(tmp, []byte(target)); err != nil {
		return err
	}
	if err := os.Rename(tmp, name); err != nil {
		return errors.Join(err, removeAll(tmp))
	}

	return nil
}

// readLink resolves a link created by replaceLink. Symbolic links are read
// directly; regular files are treated as pointer files whose content names the
// target. Relative targets are resolved against baseDir.
func readLink(baseDir, name string) (string, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return "", err
	}

	var target string
	if info.Mode()&os.ModeSymlink != 0 {
		target, err = os.Readlink(name)
		if err != nil {
			return "", err
		}
	} else if info.Mode().IsRegular() {
		data, err := os.ReadFile(name)
		if err != nil {
			return "", err
		}
		target = strings.TrimSpace(string(data))
	} else {
		return "", errors.New("catalog current pointer is neither a symlink nor a file")
	}

	if target == "" {
		return "", errors.New("catalog current pointer is empty")
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(baseDir, filepath.FromSlash(target))
	}

	return target, nil
}
