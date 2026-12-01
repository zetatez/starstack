package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/shiyi/starstack/internal/auth"
	"github.com/shiyi/starstack/internal/config"
	"github.com/shiyi/starstack/internal/store"
)

// testEnv is a fully wired Server over a throwaway data dir and share root.
type testEnv struct {
	srv       *Server
	st        *store.Store
	dataDir   string
	shareRoot string
	user      *store.User
	access    string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	base := t.TempDir()
	env := &testEnv{
		dataDir:   filepath.Join(base, "data"),
		shareRoot: filepath.Join(base, "share"),
	}
	if err := os.MkdirAll(env.dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(env.dataDir, "starstack.db"))
	if err != nil {
		t.Fatal(err)
	}
	env.st = st
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		DataDir:            env.dataDir,
		ShareRoot:          env.shareRoot,
		Secret:             "test-secret-do-not-reuse",
		MaxUploadMB:        64,
		CacheMB:            0,
		TrashRetentionDays: 0,
	}
	srv, err := New(cfg, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	env.srv = srv

	hash, err := auth.HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	uid, err := st.CreateUser("alice", hash, true)
	if err != nil {
		t.Fatal(err)
	}
	env.user, err = st.GetUserByID(uid)
	if err != nil {
		t.Fatal(err)
	}
	env.access, _, err = srv.auth.Issue(env.user)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// do runs one request through the real router.
func (e *testEnv) do(t *testing.T, method, target, token string, body any) *httptest.ResponseRecorder {
	return e.doWith(t, method, target, token, body, nil)
}

// doWith is do plus a cookie, for the view-ticket flows.
func (e *testEnv) doWith(t *testing.T, method, target, token string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	e.srv.Routes().ServeHTTP(rec, req)
	return rec
}

// viewCookie returns the ticket cookie set by a response, or fails.
func viewCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == viewTicketCookie {
			return c
		}
	}
	t.Fatalf("no %s cookie in response (headers %v)", viewTicketCookie, rec.Header())
	return nil
}

// personalRoot is the on-disk root backing scope "me".
func (e *testEnv) personalRoot() string {
	return filepath.Join(e.dataDir, "users")
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func expectStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d (body %s)", rec.Code, want, strings.TrimSpace(rec.Body.String()))
	}
}

func (e *testEnv) createShare(t *testing.T, sh *store.Share) *store.Share {
	t.Helper()
	if sh.Scope == "" {
		sh.Scope = "me"
	}
	if sh.CreatedBy == 0 {
		sh.CreatedBy = e.user.ID
	}
	if err := e.st.CreateShare(sh); err != nil {
		t.Fatal(err)
	}
	got, err := e.st.GetShare(sh.Token)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRequireAuth(t *testing.T) {
	env := newTestEnv(t)

	// A token signed with the server secret but already expired.
	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":  env.user.ID,
		"name": env.user.Username,
		"iat":  time.Now().Add(-2 * time.Hour).Unix(),
		"exp":  time.Now().Add(-time.Hour).Unix(),
	}).SignedString([]byte(env.srv.cfg.Secret))
	if err != nil {
		t.Fatal(err)
	}

	disabledEnv := newTestEnv(t)
	if err := disabledEnv.st.SetDisabled(disabledEnv.user.ID, true); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		token  string
		want   int
		callOn *testEnv
	}{
		{"no token", "", http.StatusUnauthorized, env},
		{"malformed", "not-a-jwt", http.StatusUnauthorized, env},
		{"expired", expired, http.StatusUnauthorized, env},
		{"disabled user", disabledEnv.access, http.StatusUnauthorized, disabledEnv},
		{"valid", env.access, http.StatusOK, env},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.callOn.srv.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

// Public routes must answer without any Authorization header: an anonymous
// caller gets the share's own 404, never a 401 from requireAuth.
func TestPublicRoutesBypassAuth(t *testing.T) {
	env := newTestEnv(t)
	expectStatus(t, env.do(t, http.MethodGet, "/api/health", "", nil), http.StatusOK)
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/nope", "", nil), http.StatusNotFound)
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/nope/list", "", nil), http.StatusNotFound)
	expectStatus(t, env.do(t, http.MethodGet, "/api/share/nope/list", "", nil), http.StatusNotFound)
}

func TestPublicTargetRejectsEscapes(t *testing.T) {
	env := newTestEnv(t)
	root := env.personalRoot()
	writeFile(t, filepath.Join(root, "docs", "a.txt"), "hello")
	// A secret that must never be reachable through the share.
	writeFile(t, filepath.Join(root, "private", "secret.txt"), "TOPSECRET")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	writeFile(t, outside, "OUTSIDE")

	sh := env.createShare(t, &store.Share{
		Token: "share-docs", Path: "/docs", AllowDown: true,
	})

	// Resource routes require the ticket issued by the landing page.
	openRec := env.do(t, http.MethodGet, "/api/public/share-docs", "", nil)
	expectStatus(t, openRec, http.StatusOK)
	ticket := viewCookie(t, openRec)

	mgr, _, abs, err := env.srv.publicTarget(sh, "/")
	if err != nil {
		t.Fatalf("publicTarget(root): %v", err)
	}
	shareRoot := filepath.Join(root, "docs")
	if abs != shareRoot {
		t.Errorf("share root resolved to %q", abs)
	}
	if !withinRoot(mgr.Root, abs) {
		t.Errorf("share root %q escaped manager root %q", abs, mgr.Root)
	}

	// Traversal segments and absolute-looking input are normalized against the
	// share root rather than handed to the OS: the resolved target must stay
	// inside the shared item, and the HTTP layer answers 404 for anything that
	// does not exist there.
	for _, rel := range []string{
		"../../etc/passwd",
		"/../../etc/passwd",
		outside,
		"../private/secret.txt",
	} {
		_, _, p, err := env.srv.publicTarget(sh, rel)
		if err == nil && !withinRoot(shareRoot, p) {
			t.Errorf("publicTarget(%q) escaped the share to %q", rel, p)
		}
	}

	// And over HTTP the caller sees 404, never the outside bytes.
	for _, rel := range []string{"../../etc/passwd", outside, "../private/secret.txt"} {
		rec := env.doWith(t, http.MethodGet, "/api/public/share-docs/file?path="+urlQuery(rel), "", nil, ticket)
		expectStatus(t, rec, http.StatusNotFound)
		if b := rec.Body.String(); strings.Contains(b, "TOPSECRET") || strings.Contains(b, "OUTSIDE") {
			t.Errorf("path %q leaked outside content: %s", rel, b)
		}
	}

	// A symlink inside the share pointing at the SQLite DB must not be followed.
	link := filepath.Join(root, "docs", "leak.db")
	if err := os.Symlink(filepath.Join(env.dataDir, "starstack.db"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, p, err := env.srv.publicTarget(sh, "/leak.db"); err == nil {
		t.Errorf("publicTarget followed a DB symlink to %q", p)
	}
	rec := env.doWith(t, http.MethodGet, "/api/public/share-docs/file?path="+urlQuery("/leak.db"), "", nil, ticket)
	expectStatus(t, rec, http.StatusNotFound)
	if strings.Contains(rec.Body.String(), "SQLite format 3") {
		t.Error("share served the SQLite database")
	}

	// The token is scoped to its own subtree: a sibling directory under "me"
	// is never reachable, even by naming it directly.
	otherPath := "/private/secret.txt"
	if _, _, p, err := env.srv.publicTarget(sh, otherPath); err == nil && !withinRoot(shareRoot, p) {
		t.Errorf("share guest reached %q outside its own subtree", p)
	}
	rec = env.doWith(t, http.MethodGet, "/api/public/share-docs/file?path="+urlQuery(otherPath), "", nil, ticket)
	expectStatus(t, rec, http.StatusNotFound)
	if strings.Contains(rec.Body.String(), "TOPSECRET") {
		t.Error("share served a sibling directory outside its own subtree")
	}
}

// withinRoot reports whether p is root or a descendant of it.
func withinRoot(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func TestPublicShareLifecycleErrors(t *testing.T) {
	env := newTestEnv(t)
	writeFile(t, filepath.Join(env.personalRoot(), "docs", "a.txt"), "hello")

	expired := env.createShare(t, &store.Share{
		Token: "expired", Path: "/docs", AllowDown: true,
		ExpiresAt: time.Now().Add(-time.Hour),
	})
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/"+expired.Token, "", nil), http.StatusGone)

	revoked := env.createShare(t, &store.Share{
		Token: "revoked", Path: "/docs", AllowDown: true,
	})
	if err := env.st.DeleteShare(revoked.Token); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/"+revoked.Token, "", nil), http.StatusNotFound)
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/"+revoked.Token+"/file?path=/a.txt", "", nil), http.StatusNotFound)

	// A share whose budget is spent refuses the landing page, and without the
	// ticket that page would have issued, resources are unreachable too. This
	// is the bypass the view ticket closes: bumping Used must not leave /list
	// or /file readable for the next 6 hours until PruneShares runs.
	spent := env.createShare(t, &store.Share{
		Token: "exhausted", Path: "/docs", AllowDown: true, MaxUses: 1,
	})
	if err := env.st.BumpShareUsed(spent.ID); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/"+spent.Token, "", nil), http.StatusGone)
	for _, path := range []string{"/list", "/file?path=/a.txt", "/zip?path=/"} {
		rec := env.do(t, http.MethodGet, "/api/public/"+spent.Token+path, "", nil)
		if rec.Code == http.StatusOK {
			t.Errorf("%s served a spent share without a ticket", path)
		}
		if strings.Contains(rec.Body.String(), "hello") {
			t.Errorf("%s leaked file content from a spent share", path)
		}
	}
}

// A(max_uses=1): the first open gets everything it needs, the second open is
// refused, and a caller without the ticket can never read the share.
func TestShareViewTicketLifecycle(t *testing.T) {
	env := newTestEnv(t)
	writeFile(t, filepath.Join(env.personalRoot(), "docs", "a.txt"), "hello world")

	sh := env.createShare(t, &store.Share{
		Token: "{{eix_secret_c5a8d0a4f9d0e6e1}}", Path: "/docs", AllowDown: true, MaxUses: 1,
	})
	base := "/api/public/" + sh.Token

	// Open #1: landing page charges the single use and issues the ticket.
	openRec := env.do(t, http.MethodGet, base, "", nil)
	expectStatus(t, openRec, http.StatusOK)
	ticket := viewCookie(t, openRec)
	afterOpen, err := env.st.GetShare(sh.Token)
	if err != nil {
		t.Fatal(err)
	}
	if afterOpen.Used != 1 {
		t.Fatalf("landing page used = %d, want 1", afterOpen.Used)
	}

	// Everything the page needs works with the ticket, and none of it counts.
	expectStatus(t, env.doWith(t, http.MethodGet, base+"/list", "", nil, ticket), http.StatusOK)
	expectStatus(t, env.doWith(t, http.MethodGet, base+"/file?path=/a.txt", "", nil, ticket), http.StatusOK)
	expectStatus(t, env.doWith(t, http.MethodGet, base+"/zip?path=/", "", nil, ticket), http.StatusOK)
	// Video-style Range requests: several per file, still free.
	for _, rng := range []string{"bytes=0-4", "bytes=5-10", "bytes=0-"} {
		req := httptest.NewRequest(http.MethodGet, base+"/file?path=/a.txt", nil)
		req.AddCookie(ticket)
		req.Header.Set("Range", rng)
		rec := httptest.NewRecorder()
		env.srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent && rec.Code != http.StatusOK {
			t.Errorf("range %q: status %d", rng, rec.Code)
		}
	}
	stillOne, err := env.st.GetShare(sh.Token)
	if err != nil {
		t.Fatal(err)
	}
	if stillOne.Used != 1 {
		t.Errorf("resource requests must not consume uses: used = %d, want 1", stillOne.Used)
	}

	// Open #2: budget is spent, so the landing page is refused.
	expectStatus(t, env.do(t, http.MethodGet, base, "", nil), http.StatusGone)

	// Without a ticket, resources look like a missing share.
	for _, path := range []string{"/list", "/file?path=/a.txt", "/zip?path=/", "/thumb?path=/a.txt"} {
		rec := env.do(t, http.MethodGet, base+path, "", nil)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusGone {
			t.Errorf("%s without ticket: status %d, want 404/410", path, rec.Code)
		}
	}

	// Forged signatures and expired tickets are rejected.
	good := env.srv.issueViewTicket(sh.Token, time.Now())
	forged := good[:len(good)-2] + "AA"
	if forged == good {
		forged = good[:len(good)-2] + "BB"
	}
	otherShareTicket := env.srv.issueViewTicket("someone-else", time.Now())
	expiredTicket := env.srv.issueViewTicket(sh.Token, time.Now().Add(-viewTicketTTL-time.Hour))
	for name, bad := range map[string]string{
		"forged signature": forged,
		"other share":      otherShareTicket,
		"expired":          expiredTicket,
		"garbage":          "not-a-ticket",
	} {
		rec := env.doWith(t, http.MethodGet, base+"/list", "", nil, &http.Cookie{Name: viewTicketCookie, Value: bad})
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s ticket: status %d, want 404", name, rec.Code)
		}
	}

	// The legacy /api/share/{token}/list route enforces the same ticket.
	expectStatus(t, env.do(t, http.MethodGet, "/api/share/"+sh.Token+"/list", "", nil), http.StatusNotFound)
	expectStatus(t, env.doWith(t, http.MethodGet, "/api/share/"+sh.Token+"/list", "", nil, ticket), http.StatusOK)
}

// A password share charges exactly once: the check that succeeds issues the
// ticket, and the landing page alone never burns the budget.
func TestSharePasswordCheckChargesOnce(t *testing.T) {
	env := newTestEnv(t)
	writeFile(t, filepath.Join(env.personalRoot(), "docs", "a.txt"), "hello")

	hash, err := auth.HashPassword("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	sh := env.createShare(t, &store.Share{
		Token: "{{eix_secret_d7f0a1c3b5e9a284}}", Path: "/docs", AllowDown: true,
		MaxUses: 1, Password: hash,
	})
	base := "/api/public/" + sh.Token

	// Metadata renders without a password and does not charge.
	metaRec := env.do(t, http.MethodGet, base, "", nil)
	expectStatus(t, metaRec, http.StatusOK)
	for _, c := range metaRec.Result().Cookies() {
		if c.Name == viewTicketCookie {
			t.Error("password share handed out a ticket before the check")
		}
	}
	unused, err := env.st.GetShare(sh.Token)
	if err != nil {
		t.Fatal(err)
	}
	if unused.Used != 0 {
		t.Fatalf("metadata consumed a use: %d", unused.Used)
	}

	// Wrong password changes nothing.
	expectStatus(t, env.do(t, http.MethodGet, base+"/check?pw=wrong", "", nil), http.StatusUnauthorized)
	expectStatus(t, env.do(t, http.MethodGet, base+"/list", "", nil), http.StatusNotFound)

	// The successful check charges one use and issues the ticket.
	checkRec := env.do(t, http.MethodGet, base+"/check?pw=s3cret", "", nil)
	expectStatus(t, checkRec, http.StatusNoContent)
	ticket := viewCookie(t, checkRec)
	charged, err := env.st.GetShare(sh.Token)
	if err != nil {
		t.Fatal(err)
	}
	if charged.Used != 1 {
		t.Fatalf("check used = %d, want 1", charged.Used)
	}
	expectStatus(t, env.doWith(t, http.MethodGet, base+"/list", "", nil, ticket), http.StatusOK)
	expectStatus(t, env.doWith(t, http.MethodGet, base+"/file?path=/a.txt", "", nil, ticket), http.StatusOK)

	// A second unlock is refused: the budget is already spent.
	expectStatus(t, env.do(t, http.MethodGet, base+"/check?pw=s3cret", "", nil), http.StatusGone)
	if again, err := env.st.GetShare(sh.Token); err != nil || again.Used != 1 {
		t.Fatalf("refused check must not charge: used=%v err=%v", again, err)
	}
}

func TestHandleCreateShare(t *testing.T) {
	env := newTestEnv(t)
	if err := os.MkdirAll(filepath.Join(env.personalRoot(), "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	// No login: the route is behind requireAuth.
	expectStatus(t, env.do(t, http.MethodPost, "/api/share", "",
		map[string]any{"scope": "me", "path": "/docs"}), http.StatusUnauthorized)

	// Unknown scope is an invalid request.
	expectStatus(t, env.do(t, http.MethodPost, "/api/share", env.access,
		map[string]any{"scope": "bogus", "path": "/docs"}), http.StatusBadRequest)

	// Traversal is normalized away and the missing target is reported as 404.
	for _, p := range []string{"/../etc/passwd", "/does-not-exist"} {
		rec := env.do(t, http.MethodPost, "/api/share", env.access,
			map[string]any{"scope": "me", "path": p})
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusBadRequest {
			t.Errorf("create share %q: status %d, want 404/400 (%s)", p, rec.Code, rec.Body.String())
		}
	}

	// Happy path: a token comes back and is attributed to the caller.
	rec := env.do(t, http.MethodPost, "/api/share", env.access,
		map[string]any{"scope": "me", "path": "/docs", "allow_down": true})
	expectStatus(t, rec, http.StatusCreated)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Token == "" {
		t.Fatal("create share returned an empty token")
	}
	stored, err := env.st.GetShare(out.Token)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CreatedBy != env.user.ID {
		t.Errorf("created_by = %d, want %d", stored.CreatedBy, env.user.ID)
	}
	if stored.Path != "/docs" || !stored.AllowDown {
		t.Errorf("stored share = %+v", stored)
	}

	// The new share is reachable without auth.
	expectStatus(t, env.do(t, http.MethodGet, "/api/public/"+out.Token, "", nil), http.StatusOK)
}

// urlQuery escapes a value for use as a raw query parameter.
func urlQuery(v string) string {
	return strings.NewReplacer("%", "%25", "&", "%26", "+", "%2B", "#", "%23", " ", "%20").Replace(v)
}
