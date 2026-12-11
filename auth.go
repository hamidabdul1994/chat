package main

// Accounts, sessions, admin approval, groups and history endpoints.
//
//	POST /api/signup              {username,password}   → 201, account is PENDING
//	POST /api/login               {username,password}   → sets session cookie
//	POST /api/logout
//	GET  /api/me
//	POST /api/password            {old,new}
//	GET  /api/users                                     approved users (for DMs)
//	GET  /api/dm/partners
//	GET  /api/dm/history?with=bob&before=ID
//	GET  /api/groups
//	POST /api/groups              {name}
//	POST /api/groups/join?id=     POST /api/groups/leave?id=
//	GET  /api/groups/history?id=&before=ID
//	GET  /api/rtc/config                                ICE servers for video calls
//
//	Admin only:
//	GET  /api/admin/users?status=pending
//	POST /api/admin/users/status  {userId,status}       approve | reject | disable
//	GET  /api/admin/events?user=&event=&limit=
//	GET  /api/admin/stats
//	POST /api/admin/groups/delete?id=

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	logger "github.com/hamidabdul1994/go-logger"
)

const sessionCookie = "gochat_session"

type ctxKey struct{}

func clientIP(r *http.Request) string {
	if cfg.Server.TrustProxy {
		if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
			return strings.TrimSpace(strings.Split(xf, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// isPeerRequest: the federation bridge authenticates with the shared secret.
func isPeerRequest(r *http.Request) bool {
	secret := cfg.Federation.PeerSecret
	if secret == "" {
		return false
	}
	got := r.Header.Get("X-Peer-Secret")
	if got == "" {
		got = r.URL.Query().Get("peer_secret")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(secret)) == 1
}

func (a *API) sessionUser(r *http.Request) *User {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	u, err := a.store.SessionUser(c.Value)
	if err != nil {
		return nil
	}
	return u
}

func currentUser(r *http.Request) *User {
	u, _ := r.Context().Value(ctxKey{}).(*User)
	return u
}

// requireUser wraps a handler so it only runs for a logged-in, approved user.
// allowPeer also lets the federation bridge through (user is nil then).
func (a *API) requireUser(h http.HandlerFunc, allowPeer bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if allowPeer && isPeerRequest(r) {
			h(w, r)
			return
		}
		u := a.sessionUser(r)
		if u == nil {
			jsonErr(w, http.StatusUnauthorized, "login required")
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	}
}

func (a *API) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return a.requireUser(func(w http.ResponseWriter, r *http.Request) {
		if !currentUser(r).IsAdmin {
			jsonErr(w, http.StatusForbidden, "admin only")
			return
		}
		h(w, r)
	}, false)
}

func method(m string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != m {
			jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h(w, r)
	}
}

type API struct {
	store *Store
	hub   *Hub
}

func (a *API) routes(mux *http.ServeMux) {
	mux.HandleFunc("/api/signup", method("POST", a.signup))
	mux.HandleFunc("/api/login", method("POST", a.login))
	mux.HandleFunc("/api/logout", method("POST", a.logout))
	mux.HandleFunc("/api/me", a.requireUser(a.me, false))
	mux.HandleFunc("/api/password", method("POST", a.requireUser(a.changePassword, false)))
	mux.HandleFunc("/api/users", a.requireUser(a.users, false))
	mux.HandleFunc("/api/dm/partners", a.requireUser(a.dmPartners, false))
	mux.HandleFunc("/api/dm/history", a.requireUser(a.dmHistory, false))
	mux.HandleFunc("/api/groups", a.requireUser(a.groups, false))
	mux.HandleFunc("/api/groups/join", method("POST", a.requireUser(a.joinGroup, false)))
	mux.HandleFunc("/api/groups/leave", method("POST", a.requireUser(a.leaveGroup, false)))
	mux.HandleFunc("/api/groups/history", a.requireUser(a.groupHistory, false))
	mux.HandleFunc("/api/rtc/config", a.requireUser(a.rtcConfig, false))

	mux.HandleFunc("/api/admin/users", a.requireAdmin(a.adminUsers))
	mux.HandleFunc("/api/admin/users/status", method("POST", a.requireAdmin(a.adminSetStatus)))
	mux.HandleFunc("/api/admin/events", a.requireAdmin(a.adminEvents))
	mux.HandleFunc("/api/admin/stats", a.requireAdmin(a.adminStats))
	mux.HandleFunc("/api/admin/groups/delete", method("POST", a.requireAdmin(a.adminDeleteGroup)))
}

// ─── Auth ─────────────────────────────────────────────────────────────────────

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a *API) signup(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if err := readJSON(r, &c); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	c.Username = strings.TrimSpace(c.Username)
	if err := validUsername(c.Username); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validPassword(c.Password); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	u, err := a.store.CreateUser(c.Username, c.Password, StatusPending, false)
	if errors.Is(err, ErrUserExists) {
		jsonErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		logger.Error("signup", "user", c.Username, "err", err)
		jsonErr(w, http.StatusInternalServerError, "signup failed")
		return
	}
	a.store.LogEvent(u.ID, u.Username, "signup", "awaiting admin approval", clientIP(r))
	a.hub.notifyAdmins(map[string]any{"type": "admin_pending", "username": u.Username})
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, map[string]any{"status": u.Status, "message": "Account created. An admin must approve it before you can log in."})
}

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if err := readJSON(r, &c); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	c.Username = strings.TrimSpace(c.Username)
	ip := clientIP(r)
	u, err := a.store.Authenticate(c.Username, c.Password)
	if err != nil {
		var uid int64
		if existing, e := a.store.UserByName(c.Username); e == nil {
			uid = existing.ID
		}
		a.store.LogEvent(uid, c.Username, "login_failed", "", ip)
		jsonErr(w, http.StatusUnauthorized, ErrBadLogin.Error())
		return
	}
	switch u.Status {
	case StatusApproved:
	case StatusPending:
		a.store.LogEvent(u.ID, u.Username, "login_blocked", "pending approval", ip)
		jsonErr(w, http.StatusForbidden, "Your account is waiting for admin approval.")
		return
	default:
		a.store.LogEvent(u.ID, u.Username, "login_blocked", u.Status, ip)
		jsonErr(w, http.StatusForbidden, "Your account has been "+u.Status+".")
		return
	}
	tok, err := a.store.CreateSession(u.ID, ip)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "login failed")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure:  r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		Expires: time.Now().Add(sessionTTL),
	})
	a.store.LogEvent(u.ID, u.Username, "login", r.UserAgent(), ip)
	a.store.TouchLastSeen(u.ID)
	writeJSON(w, u)
}

func (a *API) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if u, err := a.store.SessionUser(c.Value); err == nil {
			a.store.LogEvent(u.ID, u.Username, "logout", "", clientIP(r))
		}
		a.store.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *API) me(w http.ResponseWriter, r *http.Request) { writeJSON(w, currentUser(r)) }

func (a *API) changePassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Old, New string }
	if err := readJSON(r, &req); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	u := currentUser(r)
	if _, err := a.store.Authenticate(u.Username, req.Old); err != nil {
		jsonErr(w, http.StatusUnauthorized, "current password is wrong")
		return
	}
	if err := validPassword(req.New); err != nil {
		jsonErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.SetPassword(u.ID, req.New); err != nil {
		jsonErr(w, http.StatusInternalServerError, "update failed")
		return
	}
	a.store.LogEvent(u.ID, u.Username, "password_changed", "", clientIP(r))
	writeJSON(w, map[string]bool{"ok": true})
}

// ─── Users / DMs ──────────────────────────────────────────────────────────────

func (a *API) users(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.ListUsers(StatusApproved)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	online := a.hub.onlineUsers()
	type pub struct {
		Username string `json:"username"`
		Online   bool   `json:"online"`
	}
	out := make([]pub, 0, len(list))
	for _, u := range list {
		out = append(out, pub{u.Username, online[strings.ToLower(u.Username)]})
	}
	writeJSON(w, out)
}

func (a *API) dmPartners(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.DMPartners(currentUser(r).ID)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, list)
}

func pageArgs(r *http.Request) (before int64, limit int) {
	before, _ = strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return
}

func (a *API) dmHistory(w http.ResponseWriter, r *http.Request) {
	me := currentUser(r)
	other, err := a.store.UserByName(r.URL.Query().Get("with"))
	if err != nil {
		jsonErr(w, http.StatusNotFound, "user not found")
		return
	}
	before, limit := pageArgs(r)
	msgs, err := a.store.DMHistory(me, other, before, limit)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, msgs)
}

// ─── Groups ───────────────────────────────────────────────────────────────────

func groupIDParam(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	return id
}

func (a *API) groups(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	switch r.Method {
	case http.MethodGet:
		list, err := a.store.ListGroups(u.ID)
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, "query failed")
			return
		}
		writeJSON(w, list)
	case http.MethodPost:
		var req struct{ Name string }
		if err := readJSON(r, &req); err != nil {
			jsonErr(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		name := strings.TrimSpace(req.Name)
		if len(name) < 2 || len(name) > 40 {
			jsonErr(w, http.StatusBadRequest, "group name must be 2–40 characters")
			return
		}
		g, err := a.store.CreateGroup(name, u.ID)
		if errors.Is(err, ErrGroupExists) {
			jsonErr(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			jsonErr(w, http.StatusInternalServerError, "create failed")
			return
		}
		a.store.LogEvent(u.ID, u.Username, "group_create", g.Name, clientIP(r))
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, g)
	default:
		jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (a *API) joinGroup(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	g, err := a.store.GroupByID(groupIDParam(r), u.ID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "group not found")
		return
	}
	if err := a.store.JoinGroup(g.ID, u.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, "join failed")
		return
	}
	if !g.IsMember {
		a.store.LogEvent(u.ID, u.Username, "group_join", g.Name, clientIP(r))
		a.hub.groupSystem(g.ID, u.Username+" joined "+g.Name)
	}
	g, _ = a.store.GroupByID(g.ID, u.ID)
	writeJSON(w, g)
}

func (a *API) leaveGroup(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	g, err := a.store.GroupByID(groupIDParam(r), u.ID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "group not found")
		return
	}
	if err := a.store.LeaveGroup(g.ID, u.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, "leave failed")
		return
	}
	if g.IsMember {
		a.store.LogEvent(u.ID, u.Username, "group_leave", g.Name, clientIP(r))
		a.hub.groupSystem(g.ID, u.Username+" left "+g.Name)
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *API) groupHistory(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	id := groupIDParam(r)
	if !a.store.IsMember(id, u.ID) {
		jsonErr(w, http.StatusForbidden, ErrNotMember.Error())
		return
	}
	before, limit := pageArgs(r)
	msgs, err := a.store.GroupHistory(id, before, limit)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, msgs)
}

// ─── Admin ────────────────────────────────────────────────────────────────────

func (a *API) adminUsers(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.ListUsers(r.URL.Query().Get("status"))
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, list)
}

func (a *API) adminSetStatus(w http.ResponseWriter, r *http.Request) {
	admin := currentUser(r)
	var req struct {
		UserID int64  `json:"userId"`
		Status string `json:"status"`
	}
	if err := readJSON(r, &req); err != nil {
		jsonErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	switch req.Status {
	case StatusApproved, StatusRejected, StatusDisabled:
	default:
		jsonErr(w, http.StatusBadRequest, "status must be approved, rejected or disabled")
		return
	}
	target, err := a.store.UserByID(req.UserID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "user not found")
		return
	}
	if target.ID == admin.ID && req.Status != StatusApproved {
		jsonErr(w, http.StatusBadRequest, "you cannot disable your own account")
		return
	}
	if err := a.store.SetUserStatus(target.ID, req.Status, admin.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, "update failed")
		return
	}
	a.store.LogEvent(target.ID, target.Username, req.Status, "by "+admin.Username, clientIP(r))
	if req.Status != StatusApproved {
		a.hub.kickUser(target.Username, "Your account has been "+req.Status+" by an admin.")
	}
	target, _ = a.store.UserByID(target.ID)
	writeJSON(w, target)
}

func (a *API) adminEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	evs, err := a.store.Events(q.Get("user"), q.Get("event"), limit)
	if err != nil {
		jsonErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, evs)
}

func (a *API) adminStats(w http.ResponseWriter, r *http.Request) {
	count, stored, _ := a.store.DMStats()
	pending, _ := a.store.ListUsers(StatusPending)
	writeJSON(w, map[string]any{
		"dmCount":       count,
		"dmStoredBytes": stored,
		"pendingUsers":  len(pending),
		"onlineUsers":   len(a.hub.onlineUsers()),
	})
}

func (a *API) adminDeleteGroup(w http.ResponseWriter, r *http.Request) {
	admin := currentUser(r)
	g, err := a.store.GroupByID(groupIDParam(r), admin.ID)
	if err != nil {
		jsonErr(w, http.StatusNotFound, "group not found")
		return
	}
	if err := a.store.DeleteGroup(g.ID); err != nil {
		jsonErr(w, http.StatusInternalServerError, "delete failed")
		return
	}
	a.store.LogEvent(admin.ID, admin.Username, "group_delete", g.Name, clientIP(r))
	writeJSON(w, map[string]bool{"ok": true})
}

// ensureAdmin creates the first admin account on an empty database.
//
//	admin.user     / GOCHAT_ADMIN_USER     (default "admin")
//	admin.password / GOCHAT_ADMIN_PASSWORD (if unset, a random one is generated)
func ensureAdmin(s *Store) {
	n, err := s.CountAdmins()
	if err != nil {
		fatal("count admins", "err", err)
	}
	if n > 0 {
		return
	}
	name, pw := cfg.Admin.User, cfg.Admin.Password
	generated := pw == ""
	if generated {
		pw = generateToken()[:16]
	}
	if err := validUsername(name); err != nil {
		fatal("invalid admin.user", "user", name, "err", err)
	}
	u, err := s.CreateUser(name, pw, StatusApproved, true)
	if err != nil {
		fatal("create admin", "user", name, "err", err)
	}
	s.LogEvent(u.ID, u.Username, "admin_created", "bootstrap", "")
	source := "from admin.password / GOCHAT_ADMIN_PASSWORD"
	if generated {
		source = "randomly generated"
	}
	// Printed to stdout, once, outside the structured logger so the password is
	// not kept by a log pipeline. Only the bcrypt hash is stored, so this is the
	// only time it can be shown.
	fmt.Fprintf(os.Stdout, "\n  Admin account created (%s)\n    user:     %s\n    password: %s\n  Log in and change it under ⚙ → Change password.\n\n", source, name, pw)
}

// ─── Video calls ──────────────────────────────────────────────────────────────

func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// rtcConfig returns the ICE servers the browser passes to RTCPeerConnection.
func (a *API) rtcConfig(w http.ResponseWriter, r *http.Request) {
	type iceServer struct {
		URLs       []string `json:"urls"`
		Username   string   `json:"username,omitempty"`
		Credential string   `json:"credential,omitempty"`
	}
	servers := []iceServer{}
	if stun := splitList(cfg.RTC.StunURLs); len(stun) > 0 {
		servers = append(servers, iceServer{URLs: stun})
	}
	if turn := splitList(cfg.RTC.TurnURLs); len(turn) > 0 {
		servers = append(servers, iceServer{URLs: turn, Username: cfg.RTC.TurnUsername, Credential: cfg.RTC.TurnPassword})
	}
	writeJSON(w, map[string]any{"iceServers": servers})
}
