// Package fileio confines local publications and refuses to replace corrupt CAS
// bytes. Readers and writers operate in a controlled, dedicated asset directory.
package fileio

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"mltd.local/assetcli/internal/digest"
)

func Resolve(root, relative string) (string, error) {
	if relative == "" || relative == "." || strings.ContainsAny(relative, "\\\x00:") || strings.HasPrefix(relative, "/") || path.Clean(relative) != relative {
		return "", fmt.Errorf("path must be a clean relative POSIX path: %q", relative)
	}
	for _, part := range strings.Split(relative, "/") {
		if part == ".." || part == "." || part == "" {
			return "", fmt.Errorf("unsafe relative path: %q", relative)
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	// A root chosen by the caller may itself be a symlink. Resolve its nearest
	// existing ancestor once; descendants must never traverse symlinks.
	ancestor, tail := abs, []string{}
	for {
		_, err = os.Stat(ancestor)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", err
		}
		tail = append(tail, filepath.Base(ancestor))
		ancestor = parent
	}
	real, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return "", err
	}
	for i := len(tail) - 1; i >= 0; i-- {
		real = filepath.Join(real, tail[i])
	}
	candidate := real
	for _, part := range strings.Split(relative, "/") {
		candidate = filepath.Join(candidate, part)
		info, err := os.Lstat(candidate)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("symlink inside asset root: %q", relative)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return candidate, nil
}

func Publish(root, relative, expected string, incoming io.Reader) (bool, error) {
	if !digest.Valid(expected) {
		return false, fmt.Errorf("invalid SHA-256 digest: %q", expected)
	}
	target, err := Resolve(root, relative)
	if err != nil {
		return false, err
	}
	if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return false, err
	}
	// Recheck after mkdir to reject pre-existing directory links.
	if _, err = Resolve(root, relative); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".incoming-*.tmp")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	hash := sha256.New()
	_, copyErr := io.CopyBuffer(io.MultiWriter(tmp, hash), incoming, make([]byte, digest.BufferBytes))
	if copyErr == nil {
		copyErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if copyErr != nil {
		return false, copyErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if actual != expected {
		return false, fmt.Errorf("object digest mismatch: expected %s, got %s", expected, actual)
	}
	// Linking a fully verified temporary file creates the immutable name without
	// a replace window on either supported OS. An existing name is verified.
	if err = os.Link(name, target); err == nil {
		return true, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return false, err
	}
	if _, err = Resolve(root, relative); err != nil {
		return false, err
	}
	existing, err := digest.HashFile(target)
	if err != nil {
		return false, err
	}
	if existing.SHA256 != expected {
		return false, fmt.Errorf("store is corrupt: %s hashes to %s; refusing to overwrite", relative, existing.SHA256)
	}
	return false, nil
}
