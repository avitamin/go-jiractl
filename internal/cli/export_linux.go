//go:build linux

package cli

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"

	"github.com/avitamin/go-jiractl/internal/domain"
	"golang.org/x/sys/unix"
)

// Every ancestor is opened relative to the preceding directory descriptor with
// O_NOFOLLOW. Renaming or replacing pathname ancestors cannot redirect writes.
func exportArtifact(path string, data []byte, overwrite bool) error {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return domain.Failure("STORAGE_ERROR", "cannot open export root", 11)
	}
	defer func() { _ = unix.Close(fd) }()
	for _, part := range strings.Split(strings.Trim(filepath.Dir(path), "/"), "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return domain.Failure("POLICY_DENIED", "unsafe export parent", 12)
		}
		_ = unix.Close(fd)
		fd = next
	}
	name := filepath.Base(path)
	var stat unix.Stat_t
	if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if stat.Mode&unix.S_IFMT != unix.S_IFREG {
			return domain.Failure("POLICY_DENIED", "export destination is not a regular file", 12)
		}
		if !overwrite {
			return domain.Failure("STORAGE_ERROR", "export destination exists", 11)
		}
	} else if err != unix.ENOENT {
		return domain.Failure("STORAGE_ERROR", "cannot inspect export destination", 11)
	}
	writeName := name
	if overwrite {
		writeName = ".export-" + rand.Text()
	}
	fileFD, err := unix.Openat(fd, writeName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return domain.Failure("STORAGE_ERROR", "cannot create export destination", 11)
	}
	f := os.NewFile(uintptr(fileFD), writeName)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return domain.Failure("STORAGE_ERROR", "export write failed", 11)
	}
	if overwrite {
		if err := unix.Renameat(fd, writeName, fd, name); err != nil {
			return domain.Failure("STORAGE_ERROR", "cannot publish export", 11)
		}
	}
	if err := unix.Fsync(fd); err != nil {
		return domain.Failure("STORAGE_ERROR", "cannot sync export directory", 11)
	}
	return nil
}
