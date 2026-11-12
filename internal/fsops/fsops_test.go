package fsops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestMgr(t *testing.T) *Manager {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	m, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestResolveRejectsEscapes(t *testing.T) {
	m := newTestMgr(t)
	cases := []string{
		"../secret",
		"/../../etc/passwd",
		"a/../../b",
		"..",
		"/..",
		"..\\..\\windows",
	}
	for _, c := range cases {
		if _, err := m.Resolve(c); err == nil {
			t.Errorf("Resolve(%q) should fail, got nil", c)
		}
	}
}

func TestResolveStaysInRoot(t *testing.T) {
	m := newTestMgr(t)
	abs, err := m.Resolve("/docs/sub")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(abs, m.Root) {
		t.Errorf("resolved %q outside root %q", abs, m.Root)
	}
	rel, _ := filepath.Rel(m.Root, abs)
	if strings.HasPrefix(rel, "..") {
		t.Errorf("rel path escapes: %q", rel)
	}
}

func TestListMkdirRenameMoveDelete(t *testing.T) {
	m := newTestMgr(t)

	if err := m.Mkdir("/docs"); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f := filepath.Join(m.Root, "docs", "a.txt")
	if err := os.WriteFile(f, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	entries, err := m.List("/")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "docs" {
		t.Errorf("list: %+v", entries)
	}

	if err := m.Rename("/docs/a.txt", "b.txt"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.Root, "docs", "b.txt")); err != nil {
		t.Errorf("renamed file missing: %v", err)
	}
	// Same name duplicate must fail.
	if err := m.Rename("/docs/b.txt", "b.txt"); err == nil {
		t.Error("rename to same name should fail")
	}

	if err := m.Mkdir("/dest"); err != nil {
		t.Fatal(err)
	}
	if err := m.Move("/docs/b.txt", "/dest"); err != nil {
		t.Fatalf("move: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.Root, "dest", "b.txt")); err != nil {
		t.Errorf("moved file missing: %v", err)
	}
	// Cannot move a dir into itself.
	if err := m.Mkdir("/docs/sub"); err != nil {
		t.Fatal(err)
	}
	if err := m.Move("/docs", "/docs/sub"); err == nil {
		t.Error("moving dir into itself should fail")
	}

	if err := m.Delete("/dest"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.Root, "dest")); !os.IsNotExist(err) {
		t.Errorf("delete did not remove dir: %v", err)
	}
	if err := m.Delete("/"); err == nil {
		t.Error("deleting root should fail")
	}
}

func TestCopy(t *testing.T) {
	m := newTestMgr(t)
	_ = m.Mkdir("/docs")
	_ = os.WriteFile(filepath.Join(m.Root, "docs", "a.txt"), []byte("hi"), 0o644)
	_ = m.Mkdir("/src")
	_ = os.WriteFile(filepath.Join(m.Root, "src", "b.txt"), []byte("b"), 0o644)

	if err := m.Copy("/src", "/docs"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(m.Root, "docs", "src", "b.txt")); err != nil || string(b) != "b" {
		t.Fatalf("copied nested file: %v %q", err, b)
	}
	// Collision with an existing name keeps both (never clobbers).
	if err := m.Copy("/src", "/docs"); err != nil {
		t.Fatalf("second copy should keep both: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(m.Root, "docs", "src (1)", "b.txt")); err != nil || string(b) != "b" {
		t.Fatalf("kept-both copy missing: %v %q", err, b)
	}
	if b, err := os.ReadFile(filepath.Join(m.Root, "docs", "src", "b.txt")); err != nil || string(b) != "b" {
		t.Fatalf("original copy was disturbed: %v %q", err, b)
	}
	// Copying a dir into itself must fail.
	if err := m.Copy("/docs", "/docs/src"); err == nil {
		t.Error("copying into itself should fail")
	}
}

func TestCreateUnique(t *testing.T) {
	dir := t.TempDir()
	f1, n1, err := CreateUnique(dir, "report.txt")
	if err != nil || n1 != "report.txt" {
		t.Fatalf("first create: %q %v", n1, err)
	}
	f1.Close()
	f2, n2, err := CreateUnique(dir, "report.txt")
	if err != nil || n2 != "report (1).txt" {
		t.Fatalf("second create: %q %v", n2, err)
	}
	f2.Close()
	f3, n3, err := CreateUnique(dir, "report.txt")
	if err != nil || n3 != "report (2).txt" {
		t.Fatalf("third create: %q %v", n3, err)
	}
	f3.Close()
	if n := UniqueName(dir, "report.txt"); n != "report (3).txt" {
		t.Fatalf("unique name: %q", n)
	}
	// Dotfiles keep their leading dot instead of growing a leading space.
	f4, n4, err := CreateUnique(dir, ".env")
	if err != nil || n4 != ".env" {
		t.Fatalf("dotfile create: %q %v", n4, err)
	}
	f4.Close()
	f5, n5, err := CreateUnique(dir, ".env")
	if err != nil || n5 != ".env (1)" {
		t.Fatalf("dotfile keep-both: %q %v", n5, err)
	}
	f5.Close()
}

func TestRenameRejectsSeparators(t *testing.T) {
	m := newTestMgr(t)
	_ = m.Mkdir("/docs")
	for _, bad := range []string{"a/b", "a\\b", "..", ".", ""} {
		if err := m.Rename("/docs", bad); err == nil {
			t.Errorf("rename to %q should fail", bad)
		}
	}
}
