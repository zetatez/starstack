// Package api offers the HTTP REST surface for authentication and file CRUD.
package api

import (
	"archive/zip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/shiyi/starstack/internal/auth"
	"github.com/shiyi/starstack/internal/config"
	"github.com/shiyi/starstack/internal/fsops"
	"github.com/shiyi/starstack/internal/preview"
	"github.com/shiyi/starstack/internal/store"
	"github.com/shiyi/starstack/internal/trash"
)

// Server wires config, storage and auth into an HTTP handler.
type Server struct {
	cfg   *config.Config
	store *store.Store
	auth  *auth.Service
	fu    *fsops.Manager // personal space
	fsu   *fsops.Manager // shared/public disk
	trash *trash.Service
	prev  *preview.Service
	log   *slog.Logger
	login *loginLimiter
	// once keeps a directly constructed Server usable by external tests that
	// call handlers without going through New.
	once  sync.Once
	locks shareLocks
}

// New constructs the Server and its dependency managers.
func New(cfg *config.Config, st *store.Store, log *slog.Logger) (*Server, error) {
	fu, err := fsops.New(filepath.Join(cfg.DataDir, "users"))
	if err != nil {
		return nil, fmt.Errorf("personal space init: %w", err)
	}
	fsu, err := fsops.New(cfg.ShareRoot)
	if err != nil {
		return nil, fmt.Errorf("shared space init: %w", err)
	}
	ts, err := trash.New(st, cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("trash init: %w", err)
	}
	pv, err := preview.New(preview.Options{
		CacheDir:      filepath.Join(cfg.DataDir, "cache"),
		MemoryEntries: 2048,
		CacheMB:       cfg.CacheMB,
	})
	if err != nil {
		return nil, fmt.Errorf("preview init: %w", err)
	}
	return &Server{
		cfg: cfg, store: st, log: log,
		auth: auth.New(st, cfg.Secret),
		fu:   fu, fsu: fsu, trash: ts, prev: pv,
		login: newLoginLimiter(),
	}, nil
}

// Routes returns the configured chi router.
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Recoverer)
	r.Use(cors)

	r.Route("/api", func(r chi.Router) {
		// Public
		r.Post("/auth/login", s.handleLogin)
		r.Post("/auth/refresh", s.handleRefresh)
		r.Get("/health", s.handleHealth)

		// Board controls (used to avoid duplicating users)
		r.Get("/users/first", s.handleFirstUser)

		// Preview resources self-authenticate (accept token via header OR ?auth=
		// query param) because <img>/<video>/<iframe> cannot send headers.
		r.Get("/preview/thumb", s.handleThumb)
		r.Get("/preview/raw", s.handlePreviewRaw)

		// Public share pages: no login, guarded by the share token (+ password).
		r.Get("/public/{token}", s.handlePublicMeta)
		r.Get("/public/{token}/check", s.handlePublicCheck)
		r.Get("/public/{token}/list", s.handlePublicList)
		r.Get("/public/{token}/file", s.handlePublicFile)
		r.Get("/public/{token}/thumb", s.handlePublicThumb)
		r.Get("/public/{token}/zip", s.handlePublicZip)

		// Authenticated
		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Post("/auth/logout", s.handleLogout)

			r.Post("/users", s.handleCreateUser)
			r.Get("/users", s.handleListUsers)
			r.Patch("/users/{id}/state", s.handleSetUserState)
			r.Post("/users/{id}/password", s.handleResetPassword)
			r.Delete("/users/{id}", s.handleDeleteUser)
			r.Get("/me", s.handleMe)

			r.Get("/fs/list", s.handleList)
			r.Get("/fs/search", s.handleSearch)
			r.Post("/fs/mkdir", s.handleMkdir)
			r.Post("/fs/rename", s.handleRename)
			r.Post("/fs/move", s.handleMove)
			r.Post("/fs/copy", s.handleCopy)
			r.Post("/fs/delete", s.handleDelete)
			r.Post("/fs/upload", s.handleUpload)
			r.Get("/fs/download", s.handleDownload)
			r.Get("/fs/zip", s.handleZip)
			r.Post("/preview/rotate", s.handleRotate)

			r.Get("/trash/list", s.handleTrashList)
			r.Post("/trash/restore", s.handleTrashRestore)
			r.Post("/trash/purge", s.handleTrashPurge)
			r.Post("/trash/empty", s.handleTrashEmpty)

			r.Get("/share/list", s.handleListShares)
			r.Post("/share", s.handleCreateShare)
			r.Delete("/share/{token}", s.handleDeleteShare)
		})

		// Public share token access (no auth)
		r.Get("/share/{token}/download", s.handleShareToken(s.handleDownload))
		r.Get("/share/{token}/list", s.handleShareToken(s.handleList))
	})

	return r
}

// Housekeep prunes expired sessions/shares and enforces trash retention. It is
// safe to call from a background loop and at startup.
func (s *Server) Housekeep() {
	_ = s.store.PruneSessions()
	_ = s.store.PruneShares()
	s.throttle().gc()
	if n, err := s.trash.PruneExpired(s.cfg.TrashRetentionDays); err == nil && n > 0 {
		s.log.Info("trash auto-purged", "count", n, "retention_days", s.cfg.TrashRetentionDays)
	}
	if s.prev != nil {
		if removed, err := s.prev.Purge(); err == nil && removed > 0 {
			s.log.Info("thumbnail cache trimmed", "removed", removed)
		}
	}
}

// throttle returns the login limiter, lazily creating it so handlers behave the
// same on a zero-value Server as on one built by New.
func (s *Server) throttle() *loginLimiter {
	s.once.Do(func() {
		if s.login == nil {
			s.login = newLoginLimiter()
		}
	})
	return s.login
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Auth rides on the Authorization header, never cookies, so credential
		// mode is not enabled and "*" stays a legal wildcard. Never pair "*"
		// with Access-Control-Allow-Credentials.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PATCH,DELETE,OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization,Content-Type,Range")
		setVary(w.Header(), "Origin", "Access-Control-Request-Method", "Access-Control-Request-Headers")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setVary merges the given fields into the Vary header, preserving unrelated
// values set by handlers and never repeating a field.
func setVary(h http.Header, fields ...string) {
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, existing := range h.Values("Vary") {
		for _, f := range strings.Split(existing, ",") {
			f = strings.TrimSpace(f)
			if f == "" || seen[strings.ToLower(f)] {
				continue
			}
			seen[strings.ToLower(f)] = true
			out = append(out, f)
		}
	}
	for _, f := range fields {
		if seen[strings.ToLower(f)] {
			continue
		}
		seen[strings.ToLower(f)] = true
		out = append(out, f)
	}
	h.Set("Vary", strings.Join(out, ", "))
}

// ---- helpers ----

func (s *Server) mgrFor(scope string) (*fsops.Manager, error) {
	switch scope {
	case "", "me":
		return s.fu, nil
	case "share":
		return s.fsu, nil
	}
	return nil, fmt.Errorf("invalid scope %q", scope)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) currentUser(r *http.Request) *store.User {
	return r.Context().Value(ctxKeyUser).(*store.User)
}

// ctxKey is a private type for request context values.
type ctxKeyType int

const ctxKeyUser ctxKeyType = 0

// handleHealth reports liveness + version.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---- auth handlers ----

// loginFailedMsg is the only message a failed login may return: unknown user,
// wrong password and disabled account are indistinguishable to a caller.
const loginFailedMsg = "invalid credentials"

// Login throttling keeps credential stuffing from turning into a free oracle.
// Buckets are keyed by client IP and normalized username; a failure threshold
// starts an exponential backoff and the map is capped so a flood of distinct
// keys cannot grow memory without bound.
const (
	loginFailLimit  = 5
	loginBlockBase  = 30 * time.Second
	loginBlockMax   = 15 * time.Minute
	loginEntryTTL   = 30 * time.Minute
	loginMaxEntries = 4096
)

type loginEntry struct {
	fails   int
	blocked time.Time // attempts rejected until this instant
	expires time.Time // idle entry is evicted after this instant
}

type loginLimiter struct {
	mu      sync.Mutex
	entries map[string]*loginEntry
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{entries: make(map[string]*loginEntry)}
}

// blockedFor reports how long the caller must wait before any key allows
// another attempt.
func (l *loginLimiter) blockedFor(keys ...string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	var wait time.Duration
	for _, k := range keys {
		if e := l.entries[k]; e != nil && now.Before(e.blocked) {
			if d := e.blocked.Sub(now); d > wait {
				wait = d
			}
		}
	}
	return wait
}

// fail charges one failed attempt to every key and extends the backoff once
// the threshold is crossed.
func (l *loginLimiter) fail(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for _, k := range keys {
		e := l.entries[k]
		if e == nil {
			if len(l.entries) >= loginMaxEntries {
				l.sweepLocked(now)
				// Live entries fill the map: drop the accounting instead of
				// growing without limit. The IP bucket still throttles.
				if len(l.entries) >= loginMaxEntries {
					continue
				}
			}
			e = &loginEntry{}
			l.entries[k] = e
		}
		e.fails++
		e.expires = now.Add(loginEntryTTL)
		if e.fails >= loginFailLimit {
			shift := e.fails - loginFailLimit
			if shift > 5 {
				shift = 5
			}
			d := loginBlockBase << shift
			if d > loginBlockMax || d <= 0 {
				d = loginBlockMax
			}
			e.blocked = now.Add(d)
		}
	}
}

// succeed clears the failure history after a good login.
func (l *loginLimiter) succeed(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		delete(l.entries, k)
	}
}

// gc drops expired buckets; Housekeep calls it on every cycle.
func (l *loginLimiter) gc() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(time.Now())
}

func (l *loginLimiter) sweepLocked(now time.Time) {
	for k, e := range l.entries {
		if now.After(e.expires) && !now.Before(e.blocked) {
			delete(l.entries, k)
		}
	}
}

// clientIP is the caller address used for throttling. nginx overwrites
// X-Real-IP with $remote_addr, so that header is the only proxy hint trusted;
// X-Forwarded-For is client-appendable and chi's RealIP parsing is deprecated.
// Direct connections fall back to the RemoteAddr host.
func clientIP(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
		if ip := net.ParseIP(v); ip != nil {
			return ip.String()
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

// loginKeys derives the buckets one attempt touches: the client IP plus the
// normalized username, so neither a single host nor a single account can be
// hammered.
func loginKeys(r *http.Request, username string) []string {
	return []string{"ip:" + clientIP(r), "user:" + strings.ToLower(strings.TrimSpace(username))}
}

// dummyBcryptHash is a real hash of a password that is never accepted. It gives
// the paths that never reach a stored hash (unknown user, disabled account) the
// same bcrypt cost as a genuine failed comparison.
var dummyBcryptHash = sync.OnceValue(func() string {
	h, err := auth.HashPassword("starstack-timing-placeholder")
	if err != nil {
		return ""
	}
	return h
})

// handleFirstUser reports whether any user exists (to UI bootstrap admin).
func (s *Server) handleFirstUser(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.CountUsers()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"has_users": n > 0})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	keys := loginKeys(r, req.Username)
	if wait := s.throttle().blockedFor(keys...); wait > 0 {
		// Back off tells an attacker nothing about the account, only that this
		// IP+username pair has been guessing.
		w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		writeErr(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}
	// Only the very first login bootstraps the admin account. After that,
	// unknown usernames are rejected, so deleted users cannot recreate
	// themselves by logging in again.
	count, err := s.store.CountUsers()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	if count == 0 {
		if err := s.ensureUser(req.Username, req.Password, true); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	access, refresh, u, err := s.auth.Login(req.Username, req.Password)
	if err != nil {
		// Unknown user, wrong password, disabled account and storage errors all
		// look identical: no enumeration and no hint about account state.
		s.equalizeLoginCost(req.Username, req.Password)
		s.throttle().fail(keys...)
		writeErr(w, http.StatusUnauthorized, loginFailedMsg)
		return
	}
	s.throttle().succeed(keys...)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "refresh_token": refresh,
		"user": map[string]any{"id": u.ID, "username": u.Username, "is_admin": u.IsAdmin},
	})
}

// equalizeLoginCost spends one bcrypt comparison when Login returned before it
// reached a stored hash (unknown user, disabled account), so the response time
// does not reveal which of those happened.
func (s *Server) equalizeLoginCost(username, password string) {
	if u, err := s.store.GetUserByName(username); err == nil && !u.Disabled {
		return // the failed Login already compared the real hash
	}
	auth.ComparePassword(dummyBcryptHash(), password)
}

// ensureUser creates the user on first run deterministically (idempotent).
func (s *Server) ensureUser(username, password string, admin bool) error {
	_, err := s.store.GetUserByName(username)
	if errors.Is(err, store.ErrNotFound) {
		hash, err := auth.HashPassword(password)
		if err != nil {
			return fmt.Errorf("hash error")
		}
		if _, err := s.store.CreateUser(username, hash, admin); err != nil {
			return fmt.Errorf("user create failed")
		}
	}
	return nil
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	access, refresh, u, err := s.auth.Refresh(req.RefreshToken)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "refresh_token": refresh,
		"user": map[string]any{"id": u.ID, "username": u.Username, "is_admin": u.IsAdmin},
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.RefreshToken != "" {
		_ = s.auth.Logout(req.RefreshToken)
	}
	w.WriteHeader(http.StatusNoContent)
}

// requireAuth guards authenticated routes.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ah := r.Header.Get("Authorization")
		token := strings.TrimPrefix(ah, "Bearer ")
		if token == "" || token == ah {
			writeErr(w, http.StatusUnauthorized, "missing token")
			return
		}
		u, err := s.auth.ParseAccessToken(token)
		// A disabled account is rejected immediately, not when its 15-minute
		// access token happens to expire.
		if err != nil || u == nil || u.Disabled {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx := contextWithUser(r.Context(), u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func contextWithUser(ctx context.Context, u *store.User) context.Context {
	return context.WithValue(ctx, ctxKeyUser, u)
}

// ---- user management ----

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	me := s.currentUser(r)
	if !me.IsAdmin {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Admin    bool   `json:"is_admin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Username == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "username and password required")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hash error")
		return
	}
	if _, err := s.store.CreateUser(req.Username, hash, req.Admin); err != nil {
		writeErr(w, http.StatusConflict, "username taken")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"status": "created"})
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if !s.currentUser(r).IsAdmin {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	users, err := s.store.ListUsers()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	out := make([]map[string]any, 0, len(users))
	for _, u := range users {
		out = append(out, map[string]any{
			"id": u.ID, "username": u.Username, "is_admin": u.IsAdmin, "disabled": u.Disabled,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

// handleMe returns the current user's profile plus their storage usage.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	me := s.currentUser(r)
	_, err := s.fu.Resolve("/")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "fs error")
		return
	}
	entries, err := s.fu.List("/")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "fs error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": me.ID, "username": me.Username, "is_admin": me.IsAdmin, "disabled": me.Disabled,
		"scope_me": "/", "items": len(entries),
	})
}

// handleSetUserState enables/disables a user (admin only).
func (s *Server) handleSetUserState(w http.ResponseWriter, r *http.Request) {
	me := s.currentUser(r)
	if !me.IsAdmin {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var req struct {
		Disabled *bool `json:"disabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Disabled == nil {
		writeErr(w, http.StatusBadRequest, "disabled required")
		return
	}
	// Same self/last-admin guards as account deletion, so an admin can never
	// lock the only remaining login out of the system.
	if id == me.ID {
		writeErr(w, http.StatusBadRequest, "cannot change your own account state")
		return
	}
	u, err := s.store.GetUserByID(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	if *req.Disabled && u.IsAdmin && !u.Disabled && s.store.CountActiveAdmins() <= 1 {
		writeErr(w, http.StatusBadRequest, "cannot disable the last admin")
		return
	}
	if err := s.store.SetDisabled(id, *req.Disabled); err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleResetPassword resets a user's password (admin only).
func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.currentUser(r).IsAdmin {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad id")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "password required")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hash error")
		return
	}
	if err := s.store.UpdatePassword(id, hash); err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleDeleteUser deletes a user (admin only). Guards: cannot delete your own
// account, and the last remaining admin cannot be removed.
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	me := s.currentUser(r)
	if !me.IsAdmin {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad id")
		return
	}
	if id == me.ID {
		writeErr(w, http.StatusBadRequest, "cannot delete your own account")
		return
	}
	u, err := s.store.GetUserByID(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	// Refuse to drop the final active admin so the system is never locked out.
	if u.IsAdmin && !u.Disabled && s.store.CountActiveAdmins() <= 1 {
		writeErr(w, http.StatusBadRequest, "cannot delete the last admin")
		return
	}
	if err := s.store.DeleteUser(id); err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---- file operations ----

// fileParams reads the scope/path pair shared by every file endpoint. Both are
// optional: an empty scope means the personal space and an empty path the root,
// so there is no error to report.
func (s *Server) fileParams(r *http.Request) (scope, virtual string) {
	scope = r.URL.Query().Get("scope")
	if scope == "" {
		scope = "me"
	}
	virtual = r.URL.Query().Get("path")
	if virtual == "" {
		virtual = "/"
	}
	return scope, virtual
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	scope, virtual := s.fileParams(r)
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	opt, err := listOptions(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := mgr.ListPage(virtual, opt)
	if err != nil {
		if errors.Is(err, fsops.ErrInvalidCursor) {
			writeErr(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		writeErr(w, http.StatusNotFound, "path not found")
		return
	}
	// "entries" and "path" keep their old meaning; next_cursor is additive.
	writeJSON(w, http.StatusOK, map[string]any{
		"path": virtual, "entries": page.Entries,
		"next_cursor": page.NextCursor, "total": page.Total,
	})
}

// listOptions parses the optional limit/cursor pagination parameters. A bad
// limit or cursor is a client error, never a silently different page.
func listOptions(r *http.Request) (fsops.ListOptions, error) {
	var opt fsops.ListOptions
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return opt, fmt.Errorf("invalid limit")
		}
		opt.Limit = n
	}
	opt.Cursor = r.URL.Query().Get("cursor")
	return opt, nil
}

// SearchHit is a file entry found by a recursive search, including its full
// virtual path so the UI can navigate straight to it.
type SearchHit struct {
	fsops.Entry
	Path string `json:"path"`
}

// handleSearch walks a subtree and returns entries whose name contains the
// query (case-insensitive). Results and visited nodes are bounded so a huge
// tree cannot stall the server.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "me"
	}
	root := r.URL.Query().Get("path")
	if root == "" {
		root = "/"
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeErr(w, http.StatusBadRequest, "query required")
		return
	}
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	base, err := mgr.Resolve(root)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid path")
		return
	}
	if fi, err := os.Stat(base); err != nil || !fi.IsDir() {
		writeErr(w, http.StatusNotFound, "path not found")
		return
	}

	const maxResults, maxVisited = 200, 20000
	needle := strings.ToLower(query)
	results := make([]SearchHit, 0, 32)
	visited := 0
	truncated := false
	ctx := r.Context()

	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // skip unreadable entries
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		visited++
		if visited > maxVisited {
			truncated = true
			return fs.SkipAll
		}
		if p == base {
			return nil
		}
		if !strings.Contains(strings.ToLower(d.Name()), needle) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(mgr.Root, p)
		if err != nil {
			return nil
		}
		results = append(results, SearchHit{
			Entry: fsops.Entry{Name: d.Name(), IsDir: d.IsDir(), Size: info.Size(), ModTime: info.ModTime()},
			Path:  "/" + filepath.ToSlash(rel),
		})
		if len(results) >= maxResults {
			truncated = true
			return fs.SkipAll
		}
		return nil
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"query": query, "results": results, "truncated": truncated,
	})
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	scope, virtual := s.fileParams(r)
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := mgr.Mkdir(virtual); err != nil {
		// A name that already exists is a conflict, not a bad request.
		if errors.Is(err, fsops.ErrExist) {
			writeErr(w, http.StatusConflict, "already exists")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"status": "ok"})
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope   string `json:"scope"`
		Path    string `json:"path"`
		NewName string `json:"new_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Scope == "" {
		req.Scope = "me"
	}
	mgr, err := s.mgrFor(req.Scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := mgr.Rename(req.Path, req.NewName); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope     string `json:"scope"`
		Path      string `json:"path"`
		NewParent string `json:"new_parent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Scope == "" {
		req.Scope = "me"
	}
	mgr, err := s.mgrFor(req.Scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := mgr.Move(req.Path, req.NewParent); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope string `json:"scope"`
		Path  string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Scope == "" {
		req.Scope = "me"
	}
	mgr, err := s.mgrFor(req.Scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Delete moves the item into the acting user's trash (recoverable).
	if err := s.trash.Trash(s.currentUser(r).ID, mgr, req.Scope, req.Path); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "trashed"})
}

// handleTrashList returns the trash for the calling user.
func (s *Server) handleTrashList(w http.ResponseWriter, r *http.Request) {
	entries, err := s.trash.List(s.currentUser(r).ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"trash": entries})
}

// handleTrashRestore moves an item back to its original location.
func (s *Server) handleTrashRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := s.trash.Restore(s.currentUser(r).ID, req.ID, s.mgrFor); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "restored"})
}

// handleTrashPurge permanently deletes a single trash item.
func (s *Server) handleTrashPurge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := s.trash.Purge(s.currentUser(r).ID, req.ID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTrashEmpty permanently deletes all trash for the user.
func (s *Server) handleTrashEmpty(w http.ResponseWriter, r *http.Request) {
	n, err := s.trash.Empty(s.currentUser(r).ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"purged": n})
}

// handleUpload streams an uploaded file into the target directory.
// Form fields: dir (destination virtual dir), scope; files under "files".
// The multipart body is streamed straight to disk (no full-file buffering) and
// an existing name is kept by adding a "(1)" suffix instead of overwriting.
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "me"
	}
	dir := r.URL.Query().Get("dir")
	if dir == "" {
		dir = "/"
	}
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	destDir, err := mgr.Resolve(dir)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid destination")
		return
	}
	if fi, err := os.Stat(destDir); err != nil || !fi.IsDir() {
		writeErr(w, http.StatusNotFound, "destination not found")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxUploadMB<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid upload")
		return
	}

	result := []map[string]any{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, "upload error")
			return
		}
		name := part.FileName()
		if name == "" {
			// Older clients send the destination as a trailing form field.
			if part.FormName() == "dir" {
				b, _ := io.ReadAll(io.LimitReader(part, 4096))
				if d := strings.TrimSpace(string(b)); d != "" {
					if abs, rerr := mgr.Resolve(d); rerr == nil {
						if fi, serr := os.Stat(abs); serr == nil && fi.IsDir() {
							destDir = abs
						}
					}
				}
			}
			part.Close()
			continue
		}

		orig := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
		dst, finalName, err := fsops.CreateUnique(destDir, orig)
		if err != nil {
			result = append(result, map[string]any{"name": orig, "error": "create failed"})
			part.Close()
			continue
		}
		n, cerr := io.Copy(dst, part)
		closeErr := dst.Close()
		part.Close()
		if cerr != nil || closeErr != nil {
			_ = os.Remove(filepath.Join(destDir, finalName))
			result = append(result, map[string]any{"name": orig, "error": "write failed"})
			continue
		}
		result = append(result, map[string]any{
			"name": finalName, "original": orig, "size": n, "ok": true,
			"renamed": finalName != orig,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"uploaded": result})
}

// handleCopy duplicates a path into a target directory.
func (s *Server) handleCopy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope     string `json:"scope"`
		Path      string `json:"path"`
		NewParent string `json:"new_parent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Scope == "" {
		req.Scope = "me"
	}
	mgr, err := s.mgrFor(req.Scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := mgr.Copy(req.Path, req.NewParent); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleZip streams a zip archive of the requested paths (multi-select download).
// Accepts repeated ?path= query params plus ?scope=.
func (s *Server) handleZip(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "me"
	}
	paths := r.URL.Query()["path"]
	if len(paths) == 0 {
		writeErr(w, http.StatusBadRequest, "no paths")
		return
	}
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	// Resolve all requested paths first; abort on any invalid one.
	type zipRoot struct {
		virtual string
		abs     string
	}
	roots := make([]zipRoot, 0, len(paths))
	for _, p := range paths {
		// Resolve the raw virtual path: cleaning it first would rewrite ".."
		// away and bypass Resolve's explicit rejection of traversal segments.
		abs, err := mgr.Resolve(p)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid path")
			return
		}
		if err := mustExist(abs); err != nil {
			writeErr(w, http.StatusNotFound, "path not found")
			return
		}
		virtual, err := virtualOf(mgr.Root, abs)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid path")
			return
		}
		roots = append(roots, zipRoot{virtual: virtual, abs: abs})
	}

	// Choose a zip filename from the current directory name.
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="starstack.zip"`)
	zw := zip.NewWriter(w)
	defer zw.Close()
	used := make(map[string]bool, len(roots))
	for _, rt := range roots {
		name, err := archiveName(mgr.Root, rt.abs)
		if err != nil {
			s.log.Warn("zip entry skipped", "path", rt.abs, "err", err)
			continue
		}
		// One archive-wide name set: a selection may contain a folder and a
		// file that would otherwise land on the same entry path.
		if err := addZipEntryAt(zw, mgr, rt.virtual, rt.abs, name, used); err != nil {
			s.log.Warn("zip entry failed", "path", rt.abs, "err", err)
		}
	}
}

// virtualOf expresses a resolved absolute path as the canonical virtual path
// under root. Re-resolving the result yields the same absolute path, which is
// what the zip walk relies on to re-check containment of every entry.
func virtualOf(root, abs string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realRoot, abs)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(rel) || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fsops.ErrNotInRoot
	}
	return path.Clean("/" + filepath.ToSlash(rel)), nil
}

// archiveName turns an absolute path into a safe slash-separated archive name
// relative to the storage root. Keeping the relative path means a multi-select
// of /a/x.txt and /b/x.txt stays distinguishable instead of collapsing to two
// entries both called "x.txt".
func archiveName(root, abs string) (string, error) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", err
	}
	name := sanitizeArchiveName(filepath.ToSlash(rel))
	if name == "" {
		// The root itself: name it after the directory, never an empty entry.
		name = sanitizeArchiveName(filepath.Base(filepath.Clean(root)))
		if name == "" {
			name = "files"
		}
	}
	return name, nil
}

// sanitizeArchiveName drops empty, "." and ".." segments plus Windows drive
// prefixes so an archive entry can never escape its own extraction directory.
func sanitizeArchiveName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	parts := make([]string, 0, 8)
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, ":") {
			continue
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/")
}

// uniqueArchiveName reserves name and appends " (1)", " (2)", ... to a later
// entry with the same path, matching how uploads resolve name clashes.
func uniqueArchiveName(used map[string]bool, name string) string {
	if name == "" {
		name = "files"
	}
	if !used[name] {
		used[name] = true
		return name
	}
	ext := path.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if !used[cand] {
			used[cand] = true
			return cand
		}
	}
	cand := fmt.Sprintf("%s (%d)%s", base, time.Now().UnixNano(), ext)
	used[cand] = true
	return cand
}

// addZipEntryAt writes the entry at virtual/root. Every walked path is
// re-validated through Resolve and rejected if it is a symlink: a symlink
// planted inside an otherwise authorised directory must not pull its target
// (possibly outside the storage root) into the archive.
func addZipEntryAt(zw *zip.Writer, mgr *fsops.Manager, virtual, abs, name string, used map[string]bool) error {
	name = uniqueArchiveName(used, name)
	return walkZipEntry(zw, mgr, virtual, abs, name, used, func(p, arc string, fi fs.FileInfo) error {
		if fi.Mode()&os.ModeSymlink != 0 {
			// Skip: opening the path would follow the link.
			return nil
		}
		return addZipFile(zw, p, arc, fi)
	})
}

// walkZipEntry enumerates one authorised entry and hands every regular file to
// emit. Resource paths are re-resolved from the virtual path so containment is
// re-checked immediately before each read, and Lstat (not Stat) is used so a
// symlink is visible instead of silently followed.
func walkZipEntry(zw *zip.Writer, mgr *fsops.Manager, virtual, abs, name string,
	used map[string]bool,
	emit func(p, arc string, fi fs.FileInfo) error) error {
	fi, err := os.Lstat(abs)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		// The DoS-safe re-check: the leaf may have been swapped for a symlink
		// after the initial Resolve.
		checked, err := mgr.Resolve(virtual)
		if err != nil || checked != abs {
			return nil
		}
		return emit(abs, name, fi)
	}
	// Reserve the directory name (with and without the trailing slash) so a
	// nested entry can never collide with it.
	used[name] = true
	used[name+"/"] = true
	_, err = zw.Create(name + "/")
	if err != nil {
		return err
	}
	return filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			// Neither symlinked files nor symlinked directories are archived.
			return nil
		}
		rel, _ := filepath.Rel(abs, p)
		if rel == "." {
			// The root directory entry was written before the walk started.
			return nil
		}
		childVirtual := path.Join(virtual, filepath.ToSlash(rel))
		resolved, rerr := mgr.Resolve(childVirtual)
		if rerr != nil || resolved != p {
			// Escaped root, or replaced by a symlink since the walk began.
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		arc := uniqueArchiveName(used, filepath.ToSlash(filepath.Join(name, rel)))
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			used[arc+"/"] = true
			_, err = zw.Create(arc + "/")
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		return emit(p, arc, info)
	})
}

func addZipFile(zw *zip.Writer, src, arc string, fi fs.FileInfo) error {
	hdr, err := zip.FileInfoHeader(fi)
	if err != nil {
		return err
	}
	hdr.Name = arc
	hdr.Method = zip.Deflate
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// mustExist reports whether an absolute path exists.
func mustExist(abs string) error {
	_, err := os.Stat(abs)
	return err
}

// handleDownload serves a file with Range support for resume + streaming video.
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	scope, virtual := s.fileParams(r)
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	abs, err := mgr.Resolve(virtual)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	file, err := os.Open(abs)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || st.IsDir() {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	name := filepath.Base(abs)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+escapeQuote(name)+"\"")
	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, st.ModTime(), file)
}

// requirePreviewAuth authenticates via Authorization header OR the `auth`
// query param (needed for <img>/<video>/<iframe>, which cannot set headers).
func (s *Server) requirePreviewAuth(w http.ResponseWriter, r *http.Request) bool {
	ah := r.Header.Get("Authorization")
	tok := strings.TrimPrefix(ah, "Bearer ")
	if tok == "" || tok == ah {
		tok = r.URL.Query().Get("auth")
	}
	if tok == "" {
		writeErr(w, http.StatusUnauthorized, "missing token")
		return false
	}
	u, err := s.auth.ParseAccessToken(tok)
	if err != nil || u == nil || u.Disabled {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	return true
}

// handleRotate rotates one or more images (±90 / 180) and replaces the originals.
func (s *Server) handleRotate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope string   `json:"scope"`
		Paths []string `json:"paths"`
		Angle int      `json:"angle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Scope == "" {
		req.Scope = "me"
	}
	if len(req.Paths) == 0 {
		writeErr(w, http.StatusBadRequest, "no paths")
		return
	}
	if req.Angle != 90 && req.Angle != -90 && req.Angle != 180 {
		writeErr(w, http.StatusBadRequest, "angle must be 90, -90 or 180")
		return
	}
	mgr, err := s.mgrFor(req.Scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	results := make([]map[string]any, 0, len(req.Paths))
	for _, p := range req.Paths {
		res := map[string]any{"path": p}
		abs, err := mgr.Resolve(p)
		if err != nil {
			res["error"] = "invalid path"
			results = append(results, res)
			continue
		}
		if !preview.CanRotate(abs) {
			res["error"] = "unsupported format"
			results = append(results, res)
			continue
		}
		if err := preview.RotateOnDisk(abs, req.Angle); err != nil {
			res["error"] = err.Error()
			results = append(results, res)
			continue
		}
		_ = s.prev.Invalidate(abs) // regenerate thumbnail from rotated bytes
		res["ok"] = true
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{"rotated": results})
}

// handleThumb serves a generated JPEG thumbnail for an image (with disk+memory cache).
func (s *Server) handleThumb(w http.ResponseWriter, r *http.Request) {
	if !s.requirePreviewAuth(w, r) {
		return
	}
	scope, virtual := s.fileParams(r)
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	abs, err := mgr.Resolve(virtual)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if !preview.SupportedImage(abs) {
		writeErr(w, http.StatusUnsupportedMediaType, "not an image")
		return
	}
	size := 0
	if sz, err := strconv.Atoi(r.URL.Query().Get("size")); err == nil {
		size = sz
	}
	quality := 0
	if q, err := strconv.Atoi(r.URL.Query().Get("q")); err == nil {
		quality = q
	}
	thumb, err := s.prev.Thumb(abs, size, quality)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(thumb)
}

// handlePreviewRaw streams a file inline (no attachment disposition) so
// browsers can embed images, audio, video and PDFs. Supports HTTP Range.
func (s *Server) handlePreviewRaw(w http.ResponseWriter, r *http.Request) {
	if !s.requirePreviewAuth(w, r) {
		return
	}
	scope, virtual := s.fileParams(r)
	mgr, err := s.mgrFor(scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	abs, err := mgr.Resolve(virtual)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	file, err := os.Open(abs)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || st.IsDir() {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	name := filepath.Base(abs)
	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, name, st.ModTime(), file)
}

func (s *Server) handleListShares(w http.ResponseWriter, r *http.Request) {
	shares, err := s.store.ListShares(s.currentUser(r).ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shares": shares})
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope     string `json:"scope"`
		Path      string `json:"path"`
		Password  string `json:"password"`
		ExpiresAt int64  `json:"expires_at"` // unix; 0 = never
		AllowDown bool   `json:"allow_down"`
		MaxUses   int64  `json:"max_uses"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Scope == "" {
		req.Scope = "me"
	}
	mgr, err := s.mgrFor(req.Scope)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	sharePath := path.Clean("/" + strings.ReplaceAll(req.Path, "\\", "/"))
	if _, err := mgr.Resolve(sharePath); err != nil {
		writeErr(w, http.StatusNotFound, "path not found")
		return
	}
	if _, err := mgr.Stat(sharePath); err != nil {
		writeErr(w, http.StatusNotFound, "path not found")
		return
	}
	// Store share passwords hashed; legacy plaintext values remain readable.
	secret := ""
	if req.Password != "" {
		h, err := auth.HashPassword(req.Password)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "hash error")
			return
		}
		secret = h
	}
	sh := &store.Share{
		Token:     newToken(),
		Scope:     req.Scope,
		Path:      sharePath,
		Password:  secret,
		ExpiresAt: time.Unix(req.ExpiresAt, 0),
		AllowDown: req.AllowDown,
		MaxUses:   req.MaxUses,
		CreatedBy: s.currentUser(r).ID,
	}
	if err := s.store.CreateShare(sh); err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": sh.Token})
}

func (s *Server) handleDeleteShare(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	sh, err := s.store.GetShare(token)
	// A share owned by somebody else must look exactly like a missing one.
	if err != nil || sh.CreatedBy != s.currentUser(r).ID {
		writeErr(w, http.StatusNotFound, "share not found")
		return
	}
	if err := s.store.DeleteShare(token); err != nil {
		writeErr(w, http.StatusInternalServerError, "db error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// shareLocks serializes the "check used_count < max_uses, then bump" step per
// share token, so parallel opens cannot both claim the last free use. Entries
// are reference-counted and dropped once idle, keeping the map as small as the
// number of logs in flight.
type shareLocks struct {
	mu sync.Mutex
	m  map[string]*shareLock
}

type shareLock struct {
	mu   sync.Mutex
	refs int
}

func (l *shareLocks) acquire(token string) func() {
	l.mu.Lock()
	sl := l.m[token]
	if sl == nil {
		if l.m == nil {
			l.m = make(map[string]*shareLock)
		}
		sl = &shareLock{}
		l.m[token] = sl
	}
	sl.refs++
	l.mu.Unlock()

	sl.mu.Lock()
	return func() {
		sl.mu.Unlock()
		l.mu.Lock()
		sl.refs--
		if sl.refs == 0 {
			delete(l.m, token)
		}
		l.mu.Unlock()
	}
}

// chargeShareUse consumes one use for token inside the per-token critical
// section, so parallel landing-page opens cannot overshoot max_uses. It
// returns the share with the incremented counter, or false when the share is
// gone or already exhausted.
func (s *Server) chargeShareUse(token string) (*store.Share, bool) {
	unlock := s.locks.acquire(token)
	defer unlock()
	sh, err := s.store.GetShare(token)
	if err != nil {
		return nil, false
	}
	if sh.MaxUses > 0 && sh.Used >= sh.MaxUses {
		return nil, false
	}
	if err := s.store.BumpShareUsed(sh.ID); err != nil {
		return nil, false
	}
	sh.Used++
	return sh, true
}

// handleShareToken adapts a handler so unauthenticated share links can access
// a file/dir. It goes through publicShare, so it needs the same view ticket the
// /api/public routes require and never consumes a use itself.
func (s *Server) handleShareToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sh, ok := s.publicShare(w, r)
		if !ok {
			return
		}
		// Rewrite the query so the shared scope + path are served.
		q := r.URL.Query()
		q.Set("scope", sh.Scope)
		q.Set("path", sh.Path)
		r.URL.RawQuery = q.Encode()
		next(w, r)
	}
}

// ---- public share pages ----

// View tickets are the "this browser already opened the share" receipt. The
// landing page (or a successful password check) issues one, and resource
// requests must present it. That keeps max_uses accounting on the open itself
// instead of on each Range/list/thumbnail request, so a spent share cannot be
// re-read by hitting /list or /file directly, while a legitimate open keeps
// streaming, range-seeking and zipping freely.
const (
	viewTicketTTL    = 2 * time.Hour
	viewTicketCookie = "ss_view"
	viewTicketPrefix = "v1"
)

// viewTicketKey derives a ticket-signing key from the server secret, domain
// separated so the same secret cannot sign both JWTs and tickets.
func (s *Server) viewTicketKey() []byte {
	mac := hmac.New(sha256.New, []byte(s.cfg.Secret))
	_, _ = mac.Write([]byte("starstack/view-ticket/v1"))
	return mac.Sum(nil)
}

// issueViewTicket returns an opaque, replay-safe token for one share. It binds
// only the share token and an expiry: no user data, no path, no password.
func (s *Server) issueViewTicket(shareToken string, now time.Time) string {
	payload := viewTicketPrefix + "." + strconv.FormatInt(now.Add(viewTicketTTL).Unix(), 10) + "." + shareToken
	mac := hmac.New(sha256.New, s.viewTicketKey())
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validViewTicket verifies the signature, the expiry and the share binding.
func (s *Server) validViewTicket(shareToken, ticket string, now time.Time) bool {
	payloadB64, sigB64, ok := strings.Cut(ticket, ".")
	if !ok {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.viewTicketKey())
	_, _ = mac.Write(payload)
	if subtle.ConstantTimeCompare(sig, mac.Sum(nil)) != 1 {
		return false
	}
	// payload = "v1.<exp>.<share token>"
	parts := strings.SplitN(string(payload), ".", 3)
	if len(parts) != 3 || parts[0] != viewTicketPrefix || parts[2] != shareToken {
		return false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	return true
}

// viewTicketFrom reads the ticket from the HttpOnly cookie set by the landing
// page, falling back to an explicit ?vt= for clients without cookies.
func (s *Server) viewTicketFrom(r *http.Request) string {
	if c, err := r.Cookie(viewTicketCookie); err == nil && c.Value != "" {
		return c.Value
	}
	return r.URL.Query().Get("vt")
}

// grantViewTicket attaches a fresh ticket scoped to this share's path.
func (s *Server) grantViewTicket(w http.ResponseWriter, shareToken string) {
	http.SetCookie(w, &http.Cookie{
		Name:  viewTicketCookie,
		Value: s.issueViewTicket(shareToken, time.Now()),
		// The ticket is share-bound by its signature, so a broad API path is
		// safe and also lets the legacy /api/share/{token}/* routes read it.
		Path:     "/api/",
		MaxAge:   int(viewTicketTTL / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// loadShare fetches a share and rejects a missing or expired one. It does
// not consume a use: only the landing page and password check do.
func (s *Server) loadShare(w http.ResponseWriter, r *http.Request) (*store.Share, bool) {
	sh, err := s.store.GetShare(chi.URLParam(r, "token"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "share not found")
		return nil, false
	}
	if sh.ExpiresAt.Unix() > 0 && time.Now().After(sh.ExpiresAt) {
		writeErr(w, http.StatusGone, "share expired")
		return nil, false
	}
	return sh, true
}

// publicShare resolves a share token for a resource request (list/file/thumb/
// zip). Access requires the view ticket issued when this browser opened the
// share; the use counter is never touched here, so Range requests and page
// reloads are free. A missing or invalid ticket is reported as 404 so a spent
// share stays indistinguishable from a nonexistent one.
func (s *Server) publicShare(w http.ResponseWriter, r *http.Request) (*store.Share, bool) {
	sh, ok := s.loadShare(w, r)
	if !ok {
		return nil, false
	}
	if !s.validViewTicket(sh.Token, s.viewTicketFrom(r), time.Now()) {
		writeErr(w, http.StatusNotFound, "share not found")
		return nil, false
	}
	return sh, true
}

// publicTarget maps a path relative to the shared root onto the filesystem while
// preventing escapes outside the shared item.
func (s *Server) publicTarget(sh *store.Share, rel string) (*fsops.Manager, string, string, error) {
	mgr, err := s.mgrFor(sh.Scope)
	if err != nil {
		return nil, "", "", err
	}
	root := path.Clean("/" + strings.ReplaceAll(sh.Path, "\\", "/"))
	rootAbs, err := mgr.Resolve(root)
	if err != nil {
		return nil, "", "", err
	}
	clean := path.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	// A shared file has no children.
	if fi, err := os.Stat(rootAbs); err == nil && !fi.IsDir() && clean != "/" {
		return nil, "", "", fsops.ErrInvalid
	}
	virt := root
	if clean != "/" {
		virt = path.Join(root, clean)
	}
	if root != "/" && virt != root && !strings.HasPrefix(virt, root+"/") {
		return nil, "", "", fsops.ErrNotInRoot
	}
	abs, err := mgr.Resolve(virt)
	if err != nil {
		return nil, "", "", err
	}
	return mgr, virt, abs, nil
}

// handlePublicMeta describes a share without requiring its password, so the
// page can render the item name and ask for a password when needed. This is
// the share landing page: opening a password-free share consumes one use and
// issues the view ticket that resource requests need. Password-protected
// shares are charged by handlePublicCheck instead, so a bare URL cannot burn
// the budget.
func (s *Server) handlePublicMeta(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.loadShare(w, r)
	if !ok {
		return
	}
	if sh.MaxUses > 0 && sh.Used >= sh.MaxUses {
		writeErr(w, http.StatusGone, "share exhausted")
		return
	}
	if sh.Password == "" {
		charged, ok := s.chargeShareUse(sh.Token)
		if !ok {
			writeErr(w, http.StatusGone, "share exhausted")
			return
		}
		sh = charged
	}
	_, _, abs, err := s.publicTarget(sh, "/")
	if err != nil {
		writeErr(w, http.StatusNotFound, "share not found")
		return
	}
	fi, err := os.Stat(abs)
	if err != nil {
		writeErr(w, http.StatusNotFound, "share not found")
		return
	}
	// Only an open that was actually granted gets a ticket: a password-protected
	// share yields one after a successful check, not from this metadata call.
	if sh.Password == "" {
		s.grantViewTicket(w, sh.Token)
	}
	name := filepath.Base(abs)
	// A share of the storage root has no meaningful basename.
	if path.Clean("/"+strings.ReplaceAll(sh.Path, "\\", "/")) == "/" {
		name = "Shared files"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token": sh.Token, "name": name, "is_dir": fi.IsDir(),
		"password_required": sh.Password != "", "allow_down": sh.AllowDown,
		"expires_at": sh.ExpiresAt, "max_uses": sh.MaxUses, "used": sh.Used,
	})
}

// handlePublicCheck validates a password (and expiry/usage) without listing,
// which is useful for single-file shares. A successful check opens the
// password-protected landing page: it consumes the use handlePublicMeta left
// uncharged and issues the view ticket, so the password is verified exactly
// once per open rather than on every resource request.
func (s *Server) handlePublicCheck(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.loadShare(w, r)
	if !ok {
		return
	}
	if sh.MaxUses > 0 && sh.Used >= sh.MaxUses {
		writeErr(w, http.StatusGone, "share exhausted")
		return
	}
	// A passwordless share is opened (and charged, and ticketed) by its landing
	// page. Handing out a ticket here instead would let anyone mint unlimited
	// tickets for free, which is exactly the bypass the ticket exists to close.
	if sh.Password == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !auth.VerifyPassword(sh.Password, r.URL.Query().Get("pw")) {
		writeErr(w, http.StatusUnauthorized, "password required")
		return
	}
	charged, ok := s.chargeShareUse(sh.Token)
	if !ok {
		writeErr(w, http.StatusGone, "share exhausted")
		return
	}
	sh = charged
	s.grantViewTicket(w, sh.Token)
	w.WriteHeader(http.StatusNoContent)
}

// handlePublicList lists a folder inside a share. Paths are relative to the
// shared item ("" or "/" is its root).
func (s *Server) handlePublicList(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.publicShare(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	mgr, virt, abs, err := s.publicTarget(sh, rel)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
		writeErr(w, http.StatusBadRequest, "not a folder")
		return
	}
	entries, err := mgr.List(virt)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	base := path.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		p := e.Name
		if base != "/" {
			p = path.Join(base, e.Name)
		}
		out = append(out, map[string]any{
			"name": e.Name, "is_dir": e.IsDir, "size": e.Size, "mtime": e.ModTime, "path": p,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": base, "entries": out, "allow_down": sh.AllowDown})
}

// handlePublicFile serves a file inside a share (Range-capable). Downloads can
// be blocked per share; inline previews remain possible.
func (s *Server) handlePublicFile(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.publicShare(w, r)
	if !ok {
		return
	}
	_, _, abs, err := s.publicTarget(sh, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	file, err := os.Open(abs)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || st.IsDir() {
		writeErr(w, http.StatusBadRequest, "not a file")
		return
	}
	inline := r.URL.Query().Get("inline") != ""
	if !inline && !sh.AllowDown {
		writeErr(w, http.StatusForbidden, "downloads are disabled for this share")
		return
	}
	name := filepath.Base(abs)
	if inline {
		w.Header().Set("Content-Disposition", "inline")
	} else {
		w.Header().Set("Content-Disposition", `attachment; filename="`+escapeQuote(name)+`"`)
	}
	if ct := mime.TypeByExtension(filepath.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, st.ModTime(), file)
}

// handlePublicThumb serves a cached thumbnail for an image inside a share.
func (s *Server) handlePublicThumb(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.publicShare(w, r)
	if !ok {
		return
	}
	_, _, abs, err := s.publicTarget(sh, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if !preview.SupportedImage(abs) {
		writeErr(w, http.StatusUnsupportedMediaType, "not an image")
		return
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	q, _ := strconv.Atoi(r.URL.Query().Get("q"))
	thumb, err := s.prev.Thumb(abs, size, q)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(thumb)
}

// handlePublicZip streams a folder (or file) inside a share as a zip archive.
func (s *Server) handlePublicZip(w http.ResponseWriter, r *http.Request) {
	sh, ok := s.publicShare(w, r)
	if !ok {
		return
	}
	if !sh.AllowDown {
		writeErr(w, http.StatusForbidden, "downloads are disabled for this share")
		return
	}
	mgr, virt, abs, err := s.publicTarget(sh, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	st, err := os.Lstat(abs)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	name := filepath.Base(abs)
	if name == "" || name == "/" || name == "." {
		name = "share"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+escapeQuote(name)+`.zip"`)
	zw := zip.NewWriter(w)
	defer zw.Close()
	if st.IsDir() {
		if err := addZipEntryAt(zw, mgr, virt, abs, name, map[string]bool{}); err != nil {
			s.log.Warn("public zip failed", "path", abs, "err", err)
		}
		return
	}
	// A shared file that is itself a symlink is never archived.
	if st.Mode()&os.ModeSymlink != 0 {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if err := addZipFile(zw, abs, name, st); err != nil {
		s.log.Warn("public zip failed", "path", abs, "err", err)
	}
}

func newToken() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		// Extremely unlikely; fall back to a time-derived value.
		return hex.EncodeToString([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
	}
	return hex.EncodeToString(buf)
}

func escapeQuote(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `"`, `\"`), "\n", " ")
}
