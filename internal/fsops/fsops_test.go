package fsops

import (
	"errors"
	"io/fs"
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

// newSymlinkFixture builds root and an outside directory as siblings, so a
// symlink target can escape without living under root.
func newSymlinkFixture(t *testing.T) (m *Manager, outside string) {
	t.Helper()
	base := t.TempDir()
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := New(filepath.Join(base, "root"))
	if err != nil {
		t.Fatal(err)
	}
	return m, outside
}

func realRootOf(t *testing.T, m *Manager) string {
	t.Helper()
	realRoot, err := filepath.EvalSymlinks(m.Root)
	if err != nil {
		t.Fatal(err)
	}
	return realRoot
}

func requireInsideRoot(t *testing.T, root, p string) {
	t.Helper()
	if !filepath.IsAbs(p) {
		t.Errorf("resolved path %q is not absolute", p)
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || filepath.IsAbs(rel) || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Errorf("resolved path %q escapes root %q (rel %q, err %v)", p, root, rel, err)
	}
}

func symlinkOrSkip(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestResolveNormalPaths(t *testing.T) {
	m := newTestMgr(t)
	realRoot := realRootOf(t, m)
	if err := os.MkdirAll(filepath.Join(realRoot, "docs", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "docs", "sub", "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ virtual, want string }{
		{"/", realRoot},
		{"/docs", filepath.Join(realRoot, "docs")},
		{"/docs/sub/a.txt", filepath.Join(realRoot, "docs", "sub", "a.txt")},
		// A relative path without a leading slash is anchored at root too.
		{"docs/sub/a.txt", filepath.Join(realRoot, "docs", "sub", "a.txt")},
	} {
		abs, err := m.Resolve(tc.virtual)
		if err != nil {
			t.Errorf("Resolve(%q): %v", tc.virtual, err)
			continue
		}
		if abs != tc.want {
			t.Errorf("Resolve(%q) = %q, want %q", tc.virtual, abs, tc.want)
		}
		requireInsideRoot(t, realRoot, abs)
	}
}

// Absolute-looking input is still a virtual path: it is anchored under root
// rather than handed to the OS as an absolute location.
func TestResolveAbsoluteInputAnchoredAtRoot(t *testing.T) {
	m := newTestMgr(t)
	realRoot := realRootOf(t, m)
	abs, err := m.Resolve("/etc/passwd")
	if err != nil {
		t.Fatalf("Resolve(/etc/passwd): %v", err)
	}
	if want := filepath.Join(realRoot, "etc", "passwd"); abs != want {
		t.Errorf("Resolve(/etc/passwd) = %q, want %q", abs, want)
	}
	requireInsideRoot(t, realRoot, abs)
}

func TestResolveNonexistentLeafWithExistingParents(t *testing.T) {
	m := newTestMgr(t)
	realRoot := realRootOf(t, m)
	if err := os.MkdirAll(filepath.Join(realRoot, "docs", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	abs, err := m.Resolve("/docs/sub/missing.txt")
	if err != nil {
		t.Fatalf("Resolve(missing leaf): %v", err)
	}
	if want := filepath.Join(realRoot, "docs", "sub", "missing.txt"); abs != want {
		t.Errorf("Resolve = %q, want %q", abs, want)
	}
	requireInsideRoot(t, realRoot, abs)
}

func TestResolveRejectsSymlinkFileOutsideRoot(t *testing.T) {
	m, outside := newSymlinkFixture(t)
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("bcrypt-hash"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, secret, filepath.Join(m.Root, "leak.txt"))

	if _, err := m.Resolve("/leak.txt"); err == nil {
		t.Fatal("Resolve(/leak.txt) followed a symlink outside root")
	} else if !errors.Is(err, ErrNotInRoot) {
		t.Errorf("Resolve(/leak.txt) error = %v, want ErrNotInRoot", err)
	}
}

func TestResolveRejectsSymlinkParentOutsideRoot(t *testing.T) {
	m, outside := newSymlinkFixture(t)
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, outside, filepath.Join(m.Root, "escape"))

	// Both an existing target and a not-yet-created child must be refused:
	// otherwise the unlink/mkdir callers could write into the outside tree.
	for _, virtual := range []string{"/escape/secret.txt", "/escape/new/deeper.txt"} {
		if _, err := m.Resolve(virtual); err == nil {
			t.Errorf("Resolve(%q) followed an escaping parent symlink", virtual)
		} else if !errors.Is(err, ErrNotInRoot) {
			t.Errorf("Resolve(%q) error = %v, want ErrNotInRoot", virtual, err)
		}
	}
}

func TestResolveMissingLeafUnderEscapingSymlink(t *testing.T) {
	m, outside := newSymlinkFixture(t)
	symlinkOrSkip(t, outside, filepath.Join(m.Root, "linked"))

	// The intermediate segment exists as an out-of-root symlink; the leaf does
	// not exist, so a naive "deepest existing ancestor" check must still catch it.
	if _, err := m.Resolve("/linked/new-file.txt"); err == nil {
		t.Fatal("Resolve allowed a missing leaf beneath an outside symlink")
	}
}

func TestResolveSymlinkedRootAllowsInsideFiles(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "realroot")
	if err := os.MkdirAll(filepath.Join(realRoot, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRoot, "docs", "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(base, "rootlink")
	symlinkOrSkip(t, realRoot, rootLink)

	m, err := New(rootLink)
	if err != nil {
		t.Fatalf("New(symlinked root): %v", err)
	}
	abs, err := m.Resolve("/docs/a.txt")
	if err != nil {
		t.Fatalf("Resolve under symlinked root: %v", err)
	}
	want := filepath.Join(realRoot, "docs", "a.txt")
	if abs != want {
		t.Errorf("Resolve = %q, want real path %q", abs, want)
	}
	requireInsideRoot(t, realRoot, abs)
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

func TestMkdirExistingReturnsErrExist(t *testing.T) {
	m := newTestMgr(t)
	if err := m.Mkdir("/docs"); err != nil {
		t.Fatalf("first Mkdir: %v", err)
	}
	if err := m.Mkdir("/docs"); !errors.Is(err, ErrExist) {
		t.Errorf("Mkdir on existing dir = %v, want ErrExist", err)
	}
	// Missing parents are not created implicitly.
	if err := m.Mkdir("/a/b"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Mkdir with missing parent = %v, want fs.ErrNotExist", err)
	}
}

func TestListPageCursorPagination(t *testing.T) {
	m := newTestMgr(t)
	for _, dir := range []string{"bdir", "adir"} {
		if err := m.Mkdir("/" + dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"c.txt", "a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(m.Root, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var names []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		page, err := m.ListPage("/", ListOptions{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("ListPage(page %d): %v", pages, err)
		}
		if page.Total != 5 {
			t.Errorf("total = %d, want 5", page.Total)
		}
		if len(page.Entries) == 0 || len(page.Entries) > 2 {
			t.Fatalf("page size = %d, want 1..2", len(page.Entries))
		}
		for _, e := range page.Entries {
			names = append(names, e.Name)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	want := []string{"adir", "bdir", "a.txt", "b.txt", "c.txt"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("paginated order = %v, want %v", names, want)
	}

	// Limits clamp instead of failing; zero means the default.
	if page, err := m.ListPage("/", ListOptions{Limit: MaxListLimit + 500}); err != nil ||
		len(page.Entries) != 5 || page.NextCursor != "" {
		t.Errorf("clamped limit page: entries=%d cursor=%q err=%v",
			len(page.Entries), page.NextCursor, err)
	}
	// A malformed cursor is a distinct, recognizable error.
	for _, bad := range []string{"!!!", "eA"} {
		if _, err := m.ListPage("/", ListOptions{Cursor: bad}); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("ListPage(cursor=%q) error = %v, want ErrInvalidCursor", bad, err)
		}
	}
}

// Copying an authorized directory must not drag in whatever its symlinks point
// at: a link can address the other storage root or the SQLite database, so
// following it would copy foreign bytes into the destination.
func TestCopySkipsSymlinksLeavingRoot(t *testing.T) {
	m := newTestMgr(t)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOPSECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(m.Root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.Root, "docs", "own.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(m.Root, "docs", "leak.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Mkdir(filepath.Join(m.Root, "dest"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := m.Copy("/docs", "/dest"); err != nil {
		t.Fatalf("copy: %v", err)
	}
	copied := filepath.Join(m.Root, "dest", "docs")
	if b, err := os.ReadFile(filepath.Join(copied, "own.txt")); err != nil || string(b) != "mine" {
		t.Fatalf("regular file should be copied: %v %q", err, b)
	}
	if _, err := os.Lstat(filepath.Join(copied, "leak.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("symlink must be skipped, got %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(copied, "leak.txt")); err == nil && strings.Contains(string(b), "TOPSECRET") {
		t.Error("outside content was copied through a symlink")
	}
}
