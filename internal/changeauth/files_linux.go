//go:build linux

package changeauth

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func (osSecureLoader) ReadRootFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("path is not absolute")
	}
	clean := filepath.Clean(path)
	parts := strings.Split(strings.TrimPrefix(clean, string(filepath.Separator)), string(filepath.Separator))
	current := string(filepath.Separator)
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("symlink is not allowed")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
			return nil, errors.New("path is not root-controlled")
		}
		if i < len(parts)-1 {
			if !info.IsDir() {
				return nil, errors.New("path parent is not a directory")
			}
		} else if !info.Mode().IsRegular() {
			return nil, errors.New("file is not regular")
		}
	}
	return os.ReadFile(clean)
}

func readPrivateKey(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("path is not absolute")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("private key is unsafe")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return nil, errors.New("private key owner is unsafe")
	}
	return os.ReadFile(path)
}
