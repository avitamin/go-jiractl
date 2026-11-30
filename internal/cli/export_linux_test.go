//go:build linux

package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/avitamin/go-jiractl/internal/testenv"
)

func TestExportRejectsSymlinkAncestorsAndExistingDestination(t *testing.T) {
	dir := testenv.Isolate(t)
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := exportArtifact(filepath.Join(link, "out"), []byte("secret"), false); err == nil {
		t.Fatal("followed parent symlink")
	}
	if _, err := os.Stat(filepath.Join(target, "out")); !os.IsNotExist(err) {
		t.Fatal("wrote through symlink")
	}
	out := filepath.Join(target, "out")
	if err := exportArtifact(out, []byte("original"), false); err != nil {
		t.Fatal(err)
	}
	if err := exportArtifact(out, []byte("replacement"), false); err == nil {
		t.Fatal("overwrote existing file")
	}
	b, err := os.ReadFile(out)
	if err != nil || string(b) != "original" {
		t.Fatal("existing file changed")
	}
	// No overwrite/removal test: existing user files are never deleted by agents.
}
