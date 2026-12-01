package trash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/shiyi/starstack/internal/auth"
	"github.com/shiyi/starstack/internal/fsops"
	"github.com/shiyi/starstack/internal/store"
)

func TestTrashRestoreLifecycle(t *testing.T) {
	base := t.TempDir()
	st, err := store.Open(base + "/db.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	svc, err := New(st, base)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := fsops.New(filepath.Join(base, "users"))
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("pw")
	uid, _ := st.CreateUser("u", hash, false)

	if err := mgr.Mkdir("/docs"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mgr.Root, "docs", "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := svc.Trash(uid, mgr, "me", "/docs"); err != nil {
		t.Fatalf("trash: %v", err)
	}
	// Source should be gone.
	if _, err := os.Stat(filepath.Join(mgr.Root, "docs")); !os.IsNotExist(err) {
		t.Errorf("source should be moved to trash")
	}
	entries, err := svc.List(uid)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash list: %+v err=%v", entries, err)
	}
	e := entries[0]
	if e.OrigPath != "me:/docs" || !e.IsDir || e.Size != 2 {
		t.Errorf("trash entry wrong: %+v", e)
	}

	// Restore.
	if err := svc.Restore(uid, e.ID, func(scope string) (*fsops.Manager, error) { return mgr, nil }); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mgr.Root, "docs", "a.txt")); err != nil {
		t.Errorf("restored file missing: %v", err)
	}
	if lenMust(svc.List(uid)) != 0 {
		t.Errorf("trash should be empty after restore")
	}
}

func lenMust(es []store.TrashEntry, err error) int {
	if err != nil {
		return -1
	}
	return len(es)
}

func TestPruneExpiredKeepsRecent(t *testing.T) {
	base := t.TempDir()
	st, err := store.Open(base + "/db.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc, err := New(st, base)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := fsops.New(filepath.Join(base, "users"))
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("pw")
	uid, _ := st.CreateUser("u", hash, false)
	if err := os.WriteFile(filepath.Join(mgr.Root, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Trash(uid, mgr, "me", "/a.txt"); err != nil {
		t.Fatal(err)
	}

	// Recently deleted items survive a normal retention window.
	if n, err := svc.PruneExpired(30); err != nil || n != 0 {
		t.Fatalf("recent trash must be kept: n=%d err=%v", n, err)
	}
	if lenMust(svc.List(uid)) != 1 {
		t.Fatal("recent trash entry was removed")
	}
	// Retention 0 disables auto-purge.
	if n, err := svc.PruneExpired(0); err != nil || n != 0 {
		t.Fatalf("retention 0 must keep: n=%d err=%v", n, err)
	}
}

// newTrashEnv builds a store, a trash service and a personal-space manager
// under one throwaway directory.
func newTrashEnv(t *testing.T) (*store.Store, *Service, *fsops.Manager, int64) {
	t.Helper()
	base := t.TempDir()
	st, err := store.Open(base + "/db.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc, err := New(st, base)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := fsops.New(filepath.Join(base, "users"))
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("pw")
	uid, err := st.CreateUser("u", hash, false)
	if err != nil {
		t.Fatal(err)
	}
	return st, svc, mgr, uid
}

// The delete call must not walk the tree; the size is computed on the first
// listing and then cached in the DB so later listings never walk it again.
func TestTrashSizeIsLazyAndCached(t *testing.T) {
	st, svc, mgr, uid := newTrashEnv(t)

	payload := make([]byte, 1234)
	if err := os.WriteFile(filepath.Join(mgr.Root, "a.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Trash(uid, mgr, "me", "/a.bin"); err != nil {
		t.Fatalf("trash: %v", err)
	}

	// Stored unknown: nothing was walked while the request was served.
	rows, err := st.ListTrash(uid)
	if err != nil || len(rows) != 1 {
		t.Fatalf("trash rows: %+v err=%v", rows, err)
	}
	if rows[0].Size != 0 {
		t.Errorf("trash must store an unknown size, got %d", rows[0].Size)
	}

	entries, err := svc.List(uid)
	if err != nil || len(entries) != 1 {
		t.Fatalf("trash list: %+v err=%v", entries, err)
	}
	if entries[0].Size != int64(len(payload)) {
		t.Errorf("lazily computed size: want %d, got %d", len(payload), entries[0].Size)
	}

	// Cached: removing the bytes must not change the reported size.
	if err := os.RemoveAll(entries[0].TrashPath); err != nil {
		t.Fatal(err)
	}
	again, err := svc.List(uid)
	if err != nil || len(again) != 1 {
		t.Fatalf("second list: %+v err=%v", again, err)
	}
	if again[0].Size != int64(len(payload)) {
		t.Errorf("size should come from the DB cache, got %d", again[0].Size)
	}
}

// A cancelled context makes the move return promptly, leaves the source in
// place and records no row claiming an item that was never moved.
func TestTrashContextCancelLeavesSource(t *testing.T) {
	_, svc, mgr, uid := newTrashEnv(t)

	src := filepath.Join(mgr.Root, "a.txt")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := svc.TrashContext(ctx, uid, mgr, "me", "/a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled trash: want context.Canceled, got %v", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source must stay after a cancelled move: %v", err)
	}
	if n := lenMust(svc.List(uid)); n != 0 {
		t.Errorf("cancelled move must not record a row, got %d", n)
	}
}

// Purging is idempotent on disk: when the bytes are already gone the row is
// still dropped instead of the call failing forever.
func TestPurgeIsIdempotentOnDisk(t *testing.T) {
	_, svc, mgr, uid := newTrashEnv(t)

	if err := os.WriteFile(filepath.Join(mgr.Root, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Trash(uid, mgr, "me", "/a.txt"); err != nil {
		t.Fatal(err)
	}
	entries, err := svc.List(uid)
	if err != nil || len(entries) != 1 {
		t.Fatalf("list: %+v err=%v", entries, err)
	}
	// Simulate a purge interrupted after the bytes were removed.
	if err := os.RemoveAll(entries[0].TrashPath); err != nil {
		t.Fatal(err)
	}
	if err := svc.Purge(uid, entries[0].ID); err != nil {
		t.Fatalf("purge with missing bytes should still drop the row: %v", err)
	}
	if n := lenMust(svc.List(uid)); n != 0 {
		t.Errorf("purge left %d rows", n)
	}
}
