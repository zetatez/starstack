// Package trash moves deleted files into a per-user trash area so they can be
// restored or permanently purged. Moving is cross-device safe (falls back to
// copy+delete when the trash lives on a different mount than the source).
package trash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/shiyi/starstack/internal/fsops"
	"github.com/shiyi/starstack/internal/store"
)

// Service manages the trash area underneath the data directory.
type Service struct {
	store    *store.Store
	trashDir string
}

func New(st *store.Store, dataDir string) (*Service, error) {
	dir := filepath.Join(dataDir, "trash")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Service{store: st, trashDir: dir}, nil
}

// Trash moves a virtual path (resolved via mgr) into the acting user's trash.
// It records a row so the item can be restored later. Cancellation is available
// through TrashContext; this wrapper keeps the old call sites working.
func (s *Service) Trash(userID int64, mgr *fsops.Manager, scope, virtual string) error {
	return s.TrashContext(context.Background(), userID, mgr, scope, virtual)
}

// TrashContext is Trash with cancellation: the move (rename, or copy+delete on
// a cross-device trash) stops as soon as ctx is cancelled, leaving the source
// untouched and no DB row behind.
//
// Size is deliberately NOT computed here. Walking the whole tree before moving
// made the delete request hang (unbounded on million-file directories) and was
// not cancellable. Instead the row is stored with Size 0 ("unknown") and List
// fills it in lazily on first read, caching the result in the DB (see
// ListContext), so the walk happens at most once per entry and outside the
// delete path.
func (s *Service) TrashContext(ctx context.Context, userID int64, mgr *fsops.Manager, scope, virtual string) error {
	abs, err := mgr.Resolve(virtual)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return err
	}
	base := filepath.Base(abs)
	if virtual == "/" || abs == mgr.Root {
		return fmt.Errorf("%w: cannot trash root", fsops.ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Layout: trash/<userID>/<unix>/<name>. The unix dir avoids name collisions.
	dest := filepath.Join(s.trashDir, fmt.Sprintf("%d", userID),
		fmt.Sprintf("%d", time.Now().UnixNano()), base)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	entry := &store.TrashEntry{
		OrigPath: scopeVirtual(scope, virtual), TrashPath: dest, IsDir: isDir(abs),
	}
	if err := moveAcross(ctx, abs, dest); err != nil {
		return err
	}
	return s.store.AddTrash(userID, entry)
}

// List returns trash entries for a user (sizes are filled in lazily).
func (s *Service) List(userID int64) ([]store.TrashEntry, error) {
	return s.ListContext(context.Background(), userID)
}

// ListContext returns trash entries for a user, computing and caching the size
// of entries that were stored without one (TrashContext). A computed size is
// persisted so later listings are plain DB reads; cancellation stops the walk.
func (s *Service) ListContext(ctx context.Context, userID int64) ([]store.TrashEntry, error) {
	entries, err := s.store.ListTrash(userID)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].Size != 0 {
			continue
		}
		size, err := sizeOf(ctx, entries[i].TrashPath)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			// Entry vanished or is unreadable: report "unknown" instead of
			// failing the whole listing.
			continue
		}
		entries[i].Size = size
		if size > 0 {
			_ = s.store.SetTrashSize(entries[i].ID, size)
		}
	}
	return entries, nil
}

// Restore moves an entry back to its original location (if free) and removes
// the DB row.
func (s *Service) Restore(userID, id int64, mgr func(scope string) (*fsops.Manager, error)) error {
	e, err := s.store.GetTrash(userID, id)
	if err != nil {
		return err
	}
	scope, virt := unscopeVirtual(e.OrigPath)
	mg, err := mgr(scope)
	if err != nil {
		return err
	}
	abs, err := mg.Resolve(virt)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(abs); err == nil {
		return fmt.Errorf("destination already exists")
	}
	if err := moveAcross(context.Background(), e.TrashPath, abs); err != nil {
		return err
	}
	return s.store.DeleteTrashRow(id)
}

// Permanently removes a single trash entry (both disk file and DB row).
func (s *Service) Purge(userID, id int64) error {
	e, err := s.store.GetTrash(userID, id)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(e.TrashPath); err != nil {
		return err
	}
	// Prune now-empty parent dirs.
	pruneEmptyParent(filepath.Dir(e.TrashPath))
	return s.store.DeleteTrashRow(id)
}

// PruneExpired permanently deletes trash entries older than the given number of
// days (Nextcloud-style trash retention). A non-positive value keeps them forever.
func (s *Service) PruneExpired(days int) (int, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().AddDate(0, 0, -days).Unix()
	entries, err := s.store.ListExpiredTrash(cutoff)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if err := os.RemoveAll(e.TrashPath); err != nil {
			continue
		}
		pruneEmptyParent(filepath.Dir(e.TrashPath))
		_ = s.store.DeleteTrashRow(e.ID)
		n++
	}
	return n, nil
}

// Empty deletes every trash entry for the user.
func (s *Service) Empty(userID int64) (int, error) {
	entries, err := s.store.ListTrash(userID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		_ = os.RemoveAll(e.TrashPath)
		_ = s.store.DeleteTrashRow(e.ID)
		n++
	}
	if err := os.RemoveAll(filepath.Join(s.trashDir, fmt.Sprintf("%d", userID))); err != nil {
		return n, err
	}
	return n, nil
}

// ---- helpers ----

func scopeVirtual(scope, virtual string) string {
	return scope + ":" + virtual
}

func unscopeVirtual(s string) (scope, virtual string) {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			return s[:i], s[i+1:]
		}
	}
	return "me", "/"
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// sizeOf returns the recursive size of a file or directory tree. It checks ctx
// for every directory entry so a cancelled request stops walking immediately.
func sizeOf(ctx context.Context, p string) (int64, error) {
	var total int64
	err := filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	if cerr := ctx.Err(); cerr != nil {
		return 0, cerr
	}
	return total, err
}

// moveAcross renames when possible; on cross-device link it copies then deletes.
func moveAcross(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) {
		// Some other failure (e.g. not exist).
		return err
	}
	if err := copyRecursive(ctx, src, dst); err != nil {
		if ctx.Err() != nil {
			// The copy path is unique (timestamped dir), so cleaning it up
			// cannot touch pre-existing data.
			_ = os.RemoveAll(dst)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = os.RemoveAll(dst)
		return err
	}
	return os.RemoveAll(src)
}

func copyRecursive(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return copyFile(ctx, src, dst)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := copyRecursive(ctx, filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	// Chunked copy (instead of io.Copy) so large files stay cancellable.
	buf := make([]byte, 256*1024)
	var cerr error
	for {
		if err := ctx.Err(); err != nil {
			cerr = err
			break
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				cerr = werr
				break
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cerr = rerr
			break
		}
	}
	cerr2 := out.Close()
	if cerr != nil {
		return cerr
	}
	return cerr2
}

// pruneEmptyParent removes empty directories up to the trash root.
func pruneEmptyParent(dir string) {
	for dir != "" && dir != "." {
		if err := os.Remove(dir); err != nil {
			return
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
	}
}
