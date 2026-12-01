package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/shiyi/starstack/internal/auth"
	"github.com/shiyi/starstack/internal/store"
)

func TestUserLifecycle(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	id, err := s.CreateUser("alice", hash, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("alice", hash, false); err == nil {
		t.Error("duplicate username should fail")
	}
	u, err := s.GetUserByName("alice")
	if err != nil || u.ID != id || !u.IsAdmin {
		t.Errorf("GetUserByName: %+v err=%v", u, err)
	}
	if _, err := s.GetUserByName("nobody"); err != store.ErrNotFound {
		t.Errorf("missing user: want ErrNotFound, got %v", err)
	}
	if err := s.DeleteUser(id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetUserByID(id); err != store.ErrNotFound {
		t.Errorf("deleted user should be gone, got %v", err)
	}
}

func TestShareLimits(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	uid, _ := s.CreateUser("bob", hash, false)

	sh := &store.Share{
		Token:     "tok1",
		Path:      "/x.txt",
		Password:  "",
		ExpiresAt: time.Now().Add(time.Hour),
		AllowDown: true,
		MaxUses:   2,
		CreatedBy: uid,
	}
	if err := s.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetShare("tok1")
	if err != nil || got.Path != "/x.txt" {
		t.Fatalf("GetShare: %+v err=%v", got, err)
	}
	_ = s.BumpShareUsed(sh.ID)
	_ = s.BumpShareUsed(sh.ID)
	if err := s.PruneShares(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetShare("tok1"); err != store.ErrNotFound {
		t.Errorf("exhausted share should be pruned, got %v", err)
	}
}

func TestSessionRotation(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	auth.New(s, "test-secret")
	hash, _ := auth.HashPassword("pw")
	uid, _ := s.CreateUser("carol", hash, false)

	exp := time.Now().Add(time.Hour)
	if err := s.SaveSession("h1", uid, exp); err != nil {
		t.Fatal(err)
	}
	if err := s.RotateSession("h1", "h2", uid, exp); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetSession("h1"); err != store.ErrNotFound {
		t.Error("old session should be consumed after rotation")
	}
	uID, _, err := s.GetSession("h2")
	if err != nil || uID != uid {
		t.Errorf("rotated session: %d err=%v", uID, err)
	}
}

func TestListExpiredTrash(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	uid, _ := s.CreateUser("dave", hash, false)
	e := &store.TrashEntry{OrigPath: "me:/a.txt", TrashPath: "/nonexistent/a.txt", Size: 1}
	if err := s.AddTrash(uid, e); err != nil {
		t.Fatal(err)
	}
	// A future cutoff treats the fresh entry as expired.
	got, err := s.ListExpiredTrash(time.Now().Add(time.Hour).Unix())
	if err != nil || len(got) != 1 {
		t.Fatalf("expired trash: %+v err=%v", got, err)
	}
	// A past cutoff leaves it alone.
	got, err = s.ListExpiredTrash(time.Now().Add(-time.Hour).Unix())
	if err != nil || len(got) != 0 {
		t.Fatalf("fresh trash should survive: %+v err=%v", got, err)
	}
}

func TestUpdatePasswordRevokesSessions(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	uid, _ := s.CreateUser("erin", hash, false)
	other, _ := s.CreateUser("frank", hash, false)
	exp := time.Now().Add(time.Hour)
	for _, h := range []string{"erin-1", "erin-2"} {
		if err := s.SaveSession(h, uid, exp); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveSession("frank-1", other, exp); err != nil {
		t.Fatal(err)
	}

	newHash, _ := auth.HashPassword("new-pw")
	if err := s.UpdatePassword(uid, newHash); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"erin-1", "erin-2"} {
		if _, _, err := s.GetSession(h); err != store.ErrNotFound {
			t.Errorf("session %s should be revoked by the password change, got %v", h, err)
		}
	}
	if _, _, err := s.GetSession("frank-1"); err != nil {
		t.Errorf("other users' sessions must survive, got %v", err)
	}
}

func TestCountActiveAdmins(t *testing.T) {
	s, err := store.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	if _, err := s.CreateUser("admin1", hash, true); err != nil {
		t.Fatal(err)
	}
	a2, _ := s.CreateUser("admin2", hash, true)
	if _, err := s.CreateUser("plain", hash, false); err != nil {
		t.Fatal(err)
	}
	if got := s.CountActiveAdmins(); got != 2 {
		t.Fatalf("active admins: want 2, got %d", got)
	}
	if err := s.SetDisabled(a2, true); err != nil {
		t.Fatal(err)
	}
	if got := s.CountActiveAdmins(); got != 1 {
		t.Errorf("disabled admin must not count as active: want 1, got %d", got)
	}
	if got := s.CountAdmins(); got != 2 {
		t.Errorf("CountAdmins still sees both admins: want 2, got %d", got)
	}
}

// writeTree creates dir/child/leaf under base and returns the leaf path.
func writeTree(t *testing.T, dir string, leaf string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "child", leaf)
	if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Deleting a user must remove their own trash directory and nothing else:
// <data>/users is the single personal-space root shared by every account, so an
// id-named folder there is ordinary content, not that user's home.
func TestDeleteUserRemovesOnlyOwnedData(t *testing.T) {
	base := t.TempDir()
	s, err := store.Open(base + "/starstack.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	a, err := s.CreateUser("a", hash, false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateUser("b", hash, false)
	if err != nil {
		t.Fatal(err)
	}
	aID := strconv.FormatInt(a, 10)
	bID := strconv.FormatInt(b, 10)

	owned := writeTree(t, filepath.Join(base, "trash", aID, "1"), "x.txt")
	otherTrash := writeTree(t, filepath.Join(base, "trash", bID, "1"), "y.txt")
	sharedIDDir := writeTree(t, filepath.Join(base, "users", aID), "keep.txt")
	sharedRootFile := filepath.Join(base, "users", "notes.txt")
	if err := os.WriteFile(sharedRootFile, []byte("shared"), 0o644); err != nil {
		t.Fatal(err)
	}
	legacyFiles := writeTree(t, filepath.Join(base, "files", aID, "1"), "legacy.bin")
	legacyShares := writeTree(t, filepath.Join(base, "shares", aID, "1"), "legacy.bin")

	if err := s.DeleteUser(a); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "trash", aID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("owned trash dir should be removed, got %v", err)
	}
	if _, err := os.Stat(filepath.Dir(owned)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("owned trash leaf should be removed, got %v", err)
	}
	for _, keep := range []string{otherTrash, sharedIDDir, sharedRootFile, legacyFiles, legacyShares} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("unattributable or shared data %s must survive: %v", keep, err)
		}
	}
	if _, err := s.GetUserByID(a); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleted user row should be gone, got %v", err)
	}
	if _, err := s.GetUserByID(b); err != nil {
		t.Errorf("other user must survive: %v", err)
	}
}

// An invalid ID is rejected before any filesystem or DB mutation happens.
func TestDeleteUserRejectsInvalidID(t *testing.T) {
	base := t.TempDir()
	s, err := store.Open(base + "/starstack.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	id, err := s.CreateUser("victim", hash, false)
	if err != nil {
		t.Fatal(err)
	}
	marker := writeTree(t, filepath.Join(base, "trash", strconv.FormatInt(id, 10), "1"), "keep.txt")

	for _, bad := range []int64{0, -1, -1 << 40} {
		if err := s.DeleteUser(bad); err == nil {
			t.Errorf("DeleteUser(%d) must fail", bad)
		}
	}
	if _, err := s.GetUserByID(id); err != nil {
		t.Errorf("failed delete must leave the user intact: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("failed delete must leave data intact: %v", err)
	}
}

// Disk removal is idempotent, so a retry after a partial failure can finish the
// job instead of wedging on paths that are already gone.
func TestPurgeUserDataIsIdempotent(t *testing.T) {
	base := t.TempDir()
	s, err := store.Open(base + "/starstack.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	hash, _ := auth.HashPassword("pw")
	id, err := s.CreateUser("gone", hash, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(id); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	if err := s.PurgeUserData(id); err != nil {
		t.Errorf("purge after delete should be a no-op: %v", err)
	}
}
