package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectFSContainsReads(t *testing.T) {
	project := t.TempDir()
	inside := filepath.Join(project, "example")
	if err := os.WriteFile(inside, []byte("MODE=preview"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("example", filepath.Join(project, "inside")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "example"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(project, "outside")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files := osFS{root: root}
	if b, err := files.ReadFile("inside"); err != nil || string(b) != "MODE=preview" {
		t.Fatalf("legitimate repo read: %v", err)
	}
	if files.Exists("outside") {
		t.Fatal("project FS exposed an external directory")
	}
	if _, err := files.ReadFile("outside/example"); err == nil {
		t.Fatal("project FS authorized a read outside its root")
	}
	if _, err := files.ListDir("outside"); err == nil {
		t.Fatal("project FS listed outside its root")
	}
}
