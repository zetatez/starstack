// Package fsops maps user-visible virtual paths onto the real filesystem with
// strict path-safety guarantees. It backs all file CRUD handlers.
package fsops

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrNotExist / ErrExist / ErrInvalid are sentinel errors returned by helpers.
var (
	ErrNotExist  = fs.ErrNotExist
	ErrExist     = fs.ErrExist
	ErrInvalid   = fmt.Errorf("invalid path")
	ErrNotInRoot = fmt.Errorf("path outside root")
	// ErrInvalidCursor reports a malformed or foreign pagination cursor.
	ErrInvalidCursor = errors.New("invalid cursor")
)

// Directory listing page size bounds. A zero limit in ListOptions means the
// default; anything larger than MaxListLimit is clamped down.
const (
	DefaultListLimit = 200
	MaxListLimit     = 1000
)

// ListOptions controls one page of a directory listing.
type ListOptions struct {
	Limit  int    // 0 = DefaultListLimit; values above MaxListLimit are clamped
	Cursor string // opaque value from a previous Page.NextCursor; "" = first page
}

// Page is one slice of a directory listing. NextCursor is empty on the last
// page. Total is the number of listable entries in the directory, independent
// of the requested page.
type Page struct {
	Entries    []Entry `json:"entries"`
	NextCursor string  `json:"next_cursor"`
	Total      int     `json:"total"`
}

// Entry is a directory listing item.
type Entry struct {
	Name    string    `json:"name"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mtime"`
}

// Manager resolves virtual paths for one storage root (personal space or share).
type Manager struct {
	Root string // absolute root directory on disk
}

func New(root string) (*Manager, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &Manager{Root: abs}, nil
}

// Resolve converts a user-provided virtual path into an absolute disk path.
// It rejects any "." or ".." component and any path whose real target (after
// following symlinks) is outside the manager's root.
//
// Root itself is canonicalized and every existing component is checked with
// os.Lstat/filepath.EvalSymlinks, including the deepest existing ancestor of a
// not-yet-existing path. This blocks a symlink inside a shared root from
// exposing files elsewhere on disk.
//
// TOCTOU residual risk: the filesystem is checked here and then accessed again
// by the caller, so an attacker who can replace a component with a symlink in
// between can still escape. Closing that fully requires opening with
// openat2(RESOLVE_BENEATH/RESOLVE_NO_SYMLINKS) or an O_NOFOLLOW component walk
// and doing all I/O through the returned descriptor. This function guarantees
// only that the path is contained at resolution time.
func (m *Manager) Resolve(virtual string) (string, error) {
	normalized := strings.ReplaceAll(virtual, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == "." || seg == ".." {
			return "", ErrNotInRoot
		}
	}
	clean := path.Clean("/" + normalized)
	// Keep the virtual path relative to root; root is resolved separately so a
	// symlinked root does not make the containment check compare unlike paths.
	relVirtual := strings.TrimPrefix(clean, "/")

	rootAbs, err := filepath.Abs(m.Root)
	if err != nil {
		return "", ErrInvalid
	}
	realRoot, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return "", fmt.Errorf("%w: cannot resolve root: %v", ErrInvalid, err)
	}
	return resolveWithinRoot(realRoot, filepath.FromSlash(relVirtual))
}

// resolveWithinRoot walks rel from root, resolving every symlink. Once a
// component does not exist, the remaining components cannot be symlinks, so
// they are appended to the already-resolved parent and checked lexically.
func resolveWithinRoot(realRoot, rel string) (string, error) {
	if rel == "" {
		return realRoot, nil
	}
	cur := realRoot
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		next := filepath.Join(cur, part)
		fi, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				candidate := next
				if len(parts) > i+1 {
					candidate = filepath.Join(append([]string{next}, parts[i+1:]...)...)
				}
				if !withinRoot(realRoot, candidate) {
					return "", fmt.Errorf("%w: %s escapes root", ErrNotInRoot, candidate)
				}
				return candidate, nil
			}
			return "", err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(next)
			if err != nil {
				// A dangling symlink cannot be safely followed or written
				// through: opening it could create a file outside root.
				return "", fmt.Errorf("%w: cannot resolve symlink %s: %v", ErrInvalid, next, err)
			}
			if !withinRoot(realRoot, target) {
				return "", fmt.Errorf("%w: symlink %s points outside root", ErrNotInRoot, next)
			}
			cur = target
			continue
		}
		cur = next
	}
	if !withinRoot(realRoot, cur) {
		return "", fmt.Errorf("%w: %s escapes root", ErrNotInRoot, cur)
	}
	return cur, nil
}

// withinRoot reports whether p is root or a descendant of it. filepath.Rel
// handles platform separators and Windows case-insensitive volume/component
// comparison, and rejects siblings whose names merely share a prefix.
func withinRoot(root, p string) bool {
	if p == root {
		return true
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	// An absolute rel means Rel could not express p under root (for example a
	// different Windows volume); treat it as outside.
	return !filepath.IsAbs(rel) && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// List enumerates every entry under a virtual directory path. It backs the
// internal callers that need the whole listing (usage counts, public share
// pages); HTTP directory browsing uses ListPage so huge directories are not
// serialized in one response.
func (m *Manager) List(virtual string) ([]Entry, error) {
	return m.listEntries(virtual)
}

// listEntries reads and sorts a directory, calling Info once per entry.
func (m *Manager) listEntries(virtual string) ([]Entry, error) {
	abs, err := m.Resolve(virtual)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%w: not a directory", ErrInvalid)
	}
	dirents, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(dirents))
	for _, d := range dirents {
		e := Entry{Name: d.Name(), IsDir: d.IsDir()}
		info, err := d.Info()
		if err != nil {
			continue
		}
		e.Size = info.Size()
		e.ModTime = info.ModTime()
		out = append(out, e)
	}
	// Dirs first, then name. This order is the contract the cursor relies on.
	sort.SliceStable(out, func(i, j int) bool { return entryLess(out[i], out[j]) })
	return out, nil
}

// ListPage returns one page of a directory listing in the stable dirs-then-name
// order. The cursor is the opaque NextCursor of the previous page; a malformed
// cursor yields ErrInvalidCursor so the API can answer 400.
func (m *Manager) ListPage(virtual string, opt ListOptions) (Page, error) {
	limit := opt.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	entries, err := m.listEntries(virtual)
	if err != nil {
		return Page{}, err
	}
	total := len(entries)
	start := 0
	if opt.Cursor != "" {
		key, err := decodeCursor(opt.Cursor)
		if err != nil {
			return Page{}, err
		}
		// entries is sorted with entryLess, so "after key" is monotone and can
		// be binary-searched instead of scanning the directory again.
		start = sort.Search(total, func(i int) bool { return entryAfterCursor(entries[i], key) })
	}
	end := start + limit
	if end > total {
		end = total
	}
	page := Page{Entries: entries[start:end], Total: total}
	if end < total && end > start {
		page.NextCursor = encodeCursor(entries[end-1])
	}
	return page, nil
}

// entryLess is the listing order: directories first, then ascending name.
func entryLess(a, b Entry) bool {
	if a.IsDir != b.IsDir {
		return a.IsDir
	}
	return a.Name < b.Name
}

// cursorKey is the sort position of the last entry of a page.
type cursorKey struct {
	isDir bool
	name  string
}

func encodeCursor(e Entry) string {
	prefix := "f"
	if e.IsDir {
		prefix = "d"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(prefix + e.Name))
}

func decodeCursor(s string) (cursorKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) < 2 {
		return cursorKey{}, ErrInvalidCursor
	}
	name := string(raw[1:])
	// A real directory entry name can never contain these.
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return cursorKey{}, ErrInvalidCursor
	}
	switch raw[0] {
	case 'd':
		return cursorKey{isDir: true, name: name}, nil
	case 'f':
		return cursorKey{isDir: false, name: name}, nil
	}
	return cursorKey{}, ErrInvalidCursor
}

// entryAfterCursor reports whether e sorts strictly after k.
func entryAfterCursor(e Entry, k cursorKey) bool {
	if e.IsDir != k.isDir {
		// Directories come first, so a file sorts after any cursor directory.
		return k.isDir
	}
	return e.Name > k.name
}

// Mkdir creates a single directory. It does not create missing parents and
// fails with fs.ErrExist when the target already exists, so the API can report
// a conflict instead of a misleading success.
func (m *Manager) Mkdir(virtual string) error {
	abs, err := m.Resolve(virtual)
	if err != nil {
		return err
	}
	if strings.TrimSpace(virtual) == "" || virtual == "/" {
		return fmt.Errorf("%w: cannot create root", ErrInvalid)
	}
	return os.Mkdir(abs, 0o755)
}

// Rename renames a file or directory to a new name within the same parent dir.
func (m *Manager) Rename(virtual, newName string) error {
	if strings.ContainsAny(newName, "/\\") || strings.TrimSpace(newName) == "" ||
		newName == "." || newName == ".." {
		return fmt.Errorf("%w: invalid name", ErrInvalid)
	}
	abs, err := m.Resolve(virtual)
	if err != nil {
		return err
	}
	if err := mustExist(abs); err != nil {
		return err
	}
	dir := filepath.Dir(abs)
	dst := filepath.Join(dir, newName)
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("%w: destination exists", ErrExist)
	}
	return os.Rename(abs, dst)
}

// Move relocates a file/dir into a different (existing) directory within root.
func (m *Manager) Move(virtual, newParent string) error {
	abs, err := m.Resolve(virtual)
	if err != nil {
		return err
	}
	if err := mustExist(abs); err != nil {
		return err
	}
	if strings.TrimSpace(newParent) == "" || newParent == "/" {
		newParent = "/"
	}
	absParent, err := m.Resolve(newParent)
	if err != nil {
		return err
	}
	fi, err := os.Stat(absParent)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: not a directory", ErrInvalid)
	}
	// Refuse to move a directory into itself or its own subtree.
	if strings.HasPrefix(absParent, abs+string(os.PathSeparator)) || absParent == abs {
		return fmt.Errorf("%w: cannot move into itself", ErrInvalid)
	}
	// No-op move (same parent): succeed silently.
	if filepath.Dir(abs) == absParent {
		return nil
	}
	dst := filepath.Join(absParent, filepath.Base(abs))
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("%w: destination exists", ErrExist)
	}
	return os.Rename(abs, dst)
}

// Copy duplicates a file or directory tree into an existing parent directory.
func (m *Manager) Copy(virtual, newParent string) error {
	abs, err := m.Resolve(virtual)
	if err != nil {
		return err
	}
	if err := mustExist(abs); err != nil {
		return err
	}
	absParent, err := m.Resolve(newParent)
	if err != nil {
		return err
	}
	fi, err := os.Stat(absParent)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: not a directory", ErrInvalid)
	}
	// Refuse to copy a directory into itself / its own subtree.
	if strings.HasPrefix(absParent, abs+string(os.PathSeparator)) || absParent == abs {
		return fmt.Errorf("%w: cannot copy into itself", ErrInvalid)
	}
	dst := filepath.Join(absParent, filepath.Base(abs))
	if _, err := os.Stat(dst); err == nil {
		// "Keep both": never clobber an existing item on copy.
		dst = filepath.Join(absParent, UniqueName(absParent, filepath.Base(abs)))
	}
	return copyRecursive(abs, dst)
}

// copyRecursive copies a file, or a directory tree, from src to dst.
//
// Symlinks are skipped instead of followed. A link inside an authorized
// directory can point anywhere on the host (the other storage root, the SQLite
// database), so following it would copy foreign bytes into the destination and
// leak data the caller was never allowed to read. Entry types come from
// DirEntry.Type(), which is free for the common case and enough to spot links.
func copyRecursive(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !fi.IsDir() {
		return copyFile(src, dst)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if err := copyRecursive(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// UniqueName returns a non-colliding name inside dir using the familiar
// "name (1).ext" suffix (the same "keep both" convention Nextcloud uses).
func UniqueName(dir, name string) string {
	name = filepath.Base(name)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	// Dotfiles like ".env" have no real extension; keep the leading dot.
	if base == "" {
		base, ext = name, ""
	}
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Stat(filepath.Join(dir, cand)); errors.Is(err, fs.ErrNotExist) {
			return cand
		}
	}
	return fmt.Sprintf("%s (%d)%s", base, time.Now().UnixNano(), ext)
}

// CreateUnique atomically reserves a new file in dir, appending a "(n)" suffix
// when the requested name is taken. Callers can stream straight to the returned
// file, so uploads never silently overwrite existing data.
func CreateUnique(dir, name string) (*os.File, string, error) {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		name = "upload"
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	// Dotfiles like ".env" have no real extension; keep the leading dot.
	if base == "" {
		base, ext = name, ""
	}
	for i := 0; i < 10000; i++ {
		cand := name
		if i > 0 {
			cand = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		f, err := os.OpenFile(filepath.Join(dir, cand), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, cand, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("%w: could not find a free name", ErrExist)
}

// Delete removes a file, or a directory recursively (for trash, the caller
// moves it into the trash area first).
func (m *Manager) Delete(virtual string) error {
	abs, err := m.Resolve(virtual)
	if err != nil {
		return err
	}
	if err := mustExist(abs); err != nil {
		return err
	}
	if virtual == "/" || abs == m.Root {
		return fmt.Errorf("%w: cannot delete root", ErrInvalid)
	}
	return os.RemoveAll(abs)
}

// Stat returns basic info about a virtual path.
func (m *Manager) Stat(virtual string) (Entry, error) {
	abs, err := m.Resolve(virtual)
	if err != nil {
		return Entry{}, err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return Entry{}, err
	}
	return Entry{Name: filepath.Base(abs), IsDir: fi.IsDir(), Size: fi.Size(), ModTime: fi.ModTime()}, nil
}

func mustExist(abs string) error {
	fi, err := os.Stat(abs)
	if err != nil {
		return err
	}
	_ = fi
	return nil
}
