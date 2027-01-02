package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"

	"github.com/m1k1o/neko-rooms/internal/config"
)

const adminSessionCookie = "neko_rooms_admin_session"
const adminPlainSessionCookie = adminSessionCookie + "_http"
const adminSessionLifetime = 30 * 24 * time.Hour
const adminSessionRenewInterval = time.Hour

// Only hashes of opaque, cryptographically random tokens are kept in memory
// and persisted to disk (0600, atomic rename). Plaintext tokens are never stored.
type adminAuth struct {
	config        *config.Server
	mode          string
	prefix        string
	lifetime      time.Duration
	renewInterval time.Duration
	now           func() time.Time
	store         *adminSessionStore
	oidc          *adminOIDC
	mu            sync.Mutex
	sessions      map[[32]byte]adminSession
}

func newAdminAuth(cfg *config.Server) *adminAuth {
	mode, err := cfg.Admin.AuthenticationMode()
	if err != nil {
		panic(fmt.Errorf("invalid admin authentication configuration: %w", err))
	}
	lifetime := cfg.Admin.SessionTTL
	if lifetime <= 0 {
		lifetime = adminSessionLifetime
	}
	a := &adminAuth{
		config:        cfg,
		mode:          mode,
		prefix:        strings.TrimSuffix(path.Join("/", cfg.Admin.PathPrefix), "/"),
		lifetime:      lifetime,
		renewInterval: adminSessionRenewInterval,
		now:           time.Now,
		sessions:      make(map[[32]byte]adminSession),
	}
	if mode == "oidc" {
		oidcAuth, err := newAdminOIDC(cfg.Admin.OIDC, func() time.Time { return a.now() })
		if err != nil {
			panic(fmt.Errorf("invalid admin OIDC configuration: %w", err))
		}
		a.oidc = oidcAuth
	}
	if cfg.Admin.SessionStorePath != "" {
		store, err := newAdminSessionStore(cfg.Admin.SessionStorePath)
		if err != nil {
			log.Warn().Err(err).Str("path", cfg.Admin.SessionStorePath).Msg("persistent admin session store disabled; sessions will stay in memory only")
		} else {
			a.store = store
			expectedUser := cfg.Admin.Username
			if mode == "oidc" {
				// OIDC sessions carry the verified IdP username (and optional local
				// fallback sessions carry cfg.Admin.Username), so do not prune on
				// a single static local username across restarts.
				expectedUser = ""
			}
			loaded, pruned, err := store.load(a.now().UTC(), expectedUser)
			if err != nil {
				log.Warn().Err(err).Str("path", cfg.Admin.SessionStorePath).Msg("cannot load persistent admin sessions; starting with empty session table")
			} else {
				a.sessions = loaded
				if pruned {
					a.persistLocked()
				}
				log.Info().
					Str("path", cfg.Admin.SessionStorePath).
					Int("loaded_sessions", len(a.sessions)).
					Msg("persistent admin session store enabled")
			}
		}
	}
	return a
}

func (a *adminAuth) root() string            { return a.prefix + "/" }
func (a *adminAuth) loginURL() string        { return a.prefix + "/auth/login" }
func (a *adminAuth) logoutURL() string       { return a.prefix + "/auth/logout" }
func (a *adminAuth) loggedOutURL() string    { return a.prefix + "/auth/logged-out" }
func (a *adminAuth) oidcLoginURL() string    { return a.prefix + "/auth/oidc/login" }
func (a *adminAuth) oidcCallbackURL() string { return a.prefix + "/auth/oidc/callback" }

func (a *adminAuth) isAuthPath(p string) bool {
	return p == a.prefix+"/auth/status" ||
		p == a.loginURL() ||
		p == a.logoutURL() ||
		p == a.loggedOutURL() ||
		p == a.oidcLoginURL() ||
		p == a.oidcCallbackURL()
}

func (a *adminAuth) isAPIPath(p string) bool {
	return p == a.prefix+"/api" || strings.HasPrefix(p, a.prefix+"/api/")
}

func (a *adminAuth) mount(r chi.Router) {
	r.HandleFunc(a.prefix+"/auth/status", a.status)
	r.HandleFunc(a.loginURL(), a.login)
	r.HandleFunc(a.logoutURL(), a.logout)
	r.HandleFunc(a.loggedOutURL(), a.loggedOut)
	r.HandleFunc(a.oidcLoginURL(), a.oidcLogin)
	r.HandleFunc(a.oidcCallbackURL(), a.oidcCallback)
}

func (a *adminAuth) validCredentials(username, password string) bool {
	user, pass := sha256.Sum256([]byte(username)), sha256.Sum256([]byte(password))
	wantUser, wantPass := sha256.Sum256([]byte(a.config.Admin.Username)), sha256.Sum256([]byte(a.config.Admin.Password))
	return subtle.ConstantTimeCompare(user[:], wantUser[:])&subtle.ConstantTimeCompare(pass[:], wantPass[:]) == 1
}

// Separate HTTP cookies avoid browsers rejecting an insecure overwrite of a
// retained Secure cookie when operators explicitly switch transport.
func (a *adminAuth) cookieName(r *http.Request) string {
	if a.requestOrigin(r).Scheme == "http" {
		return adminPlainSessionCookie
	}
	return adminSessionCookie
}

func (a *adminAuth) persistLocked() {
	if a.store == nil {
		return
	}
	if err := a.store.save(toPersistedAdminSessions(a.sessions)); err != nil {
		log.Warn().Err(err).Str("path", a.store.path).Msg("unable to persist admin sessions")
	}
}

func (a *adminAuth) shouldRenew(sess adminSession, now time.Time) bool {
	if a.renewInterval <= 0 {
		return true
	}
	return !sess.expiresAt.After(now.Add(a.lifetime - a.renewInterval))
}

func (a *adminAuth) sessionValid(r *http.Request) bool {
	_, ok := a.validateSessionUser(nil, r)
	return ok
}

func (a *adminAuth) sessionUser(r *http.Request) (string, bool) {
	return a.validateSessionUser(nil, r)
}

func (a *adminAuth) validateSession(w http.ResponseWriter, r *http.Request) bool {
	_, ok := a.validateSessionUser(w, r)
	return ok
}

func (a *adminAuth) validateSessionUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	cookie, err := r.Cookie(a.cookieName(r))
	if err != nil || len(cookie.Value) != base64.RawURLEncoding.EncodedLen(32) {
		return "", false
	}
	key := sha256.Sum256([]byte(cookie.Value))
	now := a.now().UTC()
	var renewed *adminSession

	a.mu.Lock()
	sess, ok := a.sessions[key]
	if ok && !now.Before(sess.expiresAt) {
		delete(a.sessions, key)
		a.persistLocked()
		a.mu.Unlock()
		return "", false
	}
	if ok && w != nil && a.shouldRenew(sess, now) {
		sess.expiresAt = now.Add(a.lifetime)
		a.sessions[key] = sess
		a.persistLocked()
		copied := sess
		renewed = &copied
	}
	a.mu.Unlock()

	if renewed != nil {
		http.SetCookie(w, a.cookie(r, cookie.Value, renewed.expiresAt, int(a.lifetime.Seconds())))
	}
	if !ok {
		return "", false
	}
	return sess.username, true
}

func (a *adminAuth) revoke(r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Revoke every matching cookie, including ambiguous duplicate paths.
	changed := false
	for _, cookie := range r.Cookies() {
		if cookie.Name == adminSessionCookie || cookie.Name == adminPlainSessionCookie {
			key := sha256.Sum256([]byte(cookie.Value))
			if _, ok := a.sessions[key]; ok {
				delete(a.sessions, key)
				changed = true
			}
		}
	}
	if changed {
		a.persistLocked()
	}
}

func (a *adminAuth) cookie(r *http.Request, token string, expires time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: a.cookieName(r), Value: token,
		Path: path.Join("/", a.prefix), HttpOnly: true,
		Secure: a.requestOrigin(r).Scheme == "https", SameSite: http.SameSiteLaxMode,
		Expires: expires, MaxAge: maxAge,
	}
}

func (a *adminAuth) createSession(w http.ResponseWriter, r *http.Request) error {
	return a.createSessionForUser(w, r, a.config.Admin.Username)
}

func (a *adminAuth) createSessionForUser(w http.ResponseWriter, r *http.Request, username string) error {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	key := sha256.Sum256([]byte(token))
	now := a.now().UTC()
	expires := now.Add(a.lifetime)
	a.revoke(r)
	a.mu.Lock()
	// Sweep expired entries on issuance, without a background lifecycle.
	for k, sess := range a.sessions {
		if !now.Before(sess.expiresAt) {
			delete(a.sessions, k)
		}
	}
	a.sessions[key] = adminSession{
		username:  username,
		createdAt: now,
		expiresAt: expires,
	}
	a.persistLocked()
	a.mu.Unlock()
	http.SetCookie(w, a.cookie(r, token, expires, int(a.lifetime.Seconds())))
	return nil
}

func (a *adminAuth) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch a.mode {
		case "proxy":
			res, err := a.proxyAuthenticate(r)
			if err != nil {
				http.Error(w, "proxy auth failed", http.StatusForbidden)
				return
			}
			defer res.Body.Close()
			if res.StatusCode < 200 || res.StatusCode >= 300 {
				for k, values := range res.Header {
					for _, value := range values {
						w.Header().Add(k, value)
					}
				}
				w.WriteHeader(res.StatusCode)
				_, _ = io.Copy(w, res.Body)
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
		case "basic":
			user, pass, ok := r.BasicAuth()
			if !ok || !a.validCredentials(user, pass) {
				w.Header().Set("WWW-Authenticate", `Basic realm="neko-rooms admin"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		case "form", "oidc":
			w.Header().Set("Cache-Control", "no-store")
			// Deliberately never inspect Authorization: cached Basic credentials
			// and temporary Agent Bearer keys cannot establish an owner session.
			if !a.validateSession(w, r) {
				ext := path.Ext(r.URL.Path)
				html := ext == ".html" || r.URL.Path == a.prefix || r.URL.Path == a.root() ||
					(ext == "" && strings.Contains(r.Header.Get("Accept"), "text/html"))
				if r.Method == http.MethodGet && !a.isAPIPath(r.URL.Path) && html {
					loginTarget := a.loginURL()
					if a.mode == "oidc" {
						loginTarget = a.oidcLoginURL()
					}
					http.Redirect(w, r, loginTarget+"?next="+url.QueryEscape(a.safeNext(r.URL.RequestURI())), http.StatusSeeOther)
				} else {
					http.Error(w, "management login required", http.StatusUnauthorized)
				}
				return
			}
			if !safeMethod(r.Method) && !a.checkOrigin(w, r) {
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// Forwarded headers are meaningful only under the existing explicit --proxy
// trust setting. Include the port: another service on the same NAS is foreign.
func (a *adminAuth) requestOrigin(r *http.Request) *url.URL {
	origin := &url.URL{Scheme: "http", Host: r.Host}
	if r.TLS != nil {
		origin.Scheme = "https"
	}
	if a.config.Proxy {
		if proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); proto == "https" {
			origin.Scheme = "https"
		}
		if host := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); host != "" {
			origin.Host = host
		}
	}
	return origin
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func (a *adminAuth) sameOrigin(r *http.Request, value string, referer bool) bool {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if !referer && (u.Path != "" || u.RawQuery != "" || u.ForceQuery) {
		return false
	}
	want := a.requestOrigin(r)
	return u.Scheme == want.Scheme && strings.EqualFold(u.Hostname(), want.Hostname()) && originPort(u) == originPort(want)
}

func (a *adminAuth) checkOrigin(w http.ResponseWriter, r *http.Request) bool {
	origins := r.Header.Values("Origin")
	valid := false
	if len(origins) != 0 {
		valid = len(origins) == 1 && a.sameOrigin(r, origins[0], false)
	} else if referers := r.Header.Values("Referer"); len(referers) == 1 {
		valid = a.sameOrigin(r, referers[0], true)
	}
	if !valid {
		http.Error(w, "same-origin Origin or Referer required", http.StatusForbidden)
	}
	return valid
}

// Only canonical paths within this manager UI may be used as return targets.
// Reject encoded separators, traversal, auth/API routes and file-like targets
// other than HTML; for the deprecated root prefix, allow just the manager root.
func (a *adminAuth) safeNext(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Opaque != "" ||
		!strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") ||
		strings.ContainsAny(value, "\\\r\n\x00") || strings.ContainsAny(u.Path, "\\\r\n\x00") || strings.Contains(u.Path, "//") || u.RawPath != "" {
		return a.root()
	}
	clean := path.Clean(u.Path)
	if u.Path != clean && u.Path != clean+"/" {
		return a.root()
	}
	if a.prefix == "" {
		if u.Path != "/" && u.Path != "/index.html" {
			return a.root()
		}
	} else if u.Path != a.prefix && !strings.HasPrefix(u.Path, a.root()) {
		return a.root()
	}
	if a.isAPIPath(u.Path) || u.Path == a.prefix+"/auth" || strings.HasPrefix(u.Path, a.prefix+"/auth/") {
		return a.root()
	}
	if ext := path.Ext(u.Path); ext != "" && ext != ".html" {
		return a.root()
	}
	return u.String()
}

func methodNotAllowed(w http.ResponseWriter, allowed string) {
	w.Header().Set("Allow", allowed)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func (a *adminAuth) status(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	authenticated := false
	username := ""
	switch a.mode {
	case "none":
		authenticated = true
	case "form", "oidc":
		username, authenticated = a.sessionUser(r)
	case "basic":
		user, pass, ok := r.BasicAuth()
		authenticated = ok && a.validCredentials(user, pass)
		if authenticated {
			username = a.config.Admin.Username
		}
	case "proxy":
		res, err := a.proxyAuthenticate(r)
		if err == nil {
			authenticated = res.StatusCode >= 200 && res.StatusCode < 300
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}
	loginURL := a.loginURL()
	if a.mode == "oidc" {
		loginURL = a.oidcLoginURL()
	}
	response := struct {
		Mode          string `json:"mode"`
		Authenticated bool   `json:"authenticated"`
		Username      string `json:"username,omitempty"`
		LoginURL      string `json:"login_url"`
		LogoutURL     string `json:"logout_url"`
	}{Mode: a.mode, Authenticated: authenticated, LoginURL: loginURL, LogoutURL: a.logoutURL()}
	if authenticated && (a.mode == "form" || a.mode == "oidc" || a.mode == "basic") {
		response.Username = username
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (a *adminAuth) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, "GET, POST")
		return
	}
	if a.mode == "oidc" {
		if r.Method == http.MethodGet {
			next := a.safeNext(r.URL.Query().Get("next"))
			if a.sessionValid(r) {
				http.Redirect(w, r, next, http.StatusSeeOther)
				return
			}
			if r.URL.Query().Get("local") != "1" {
				http.Redirect(w, r, a.oidcLoginURL()+"?next="+url.QueryEscape(next), http.StatusSeeOther)
				return
			}
			if !a.config.Admin.OIDCLocalFallbackEnabled() {
				http.Error(w, "local fallback login is not enabled", http.StatusNotFound)
				return
			}
			a.loginPage(w, http.StatusOK, "", "", next)
			return
		}
		if !a.config.Admin.OIDCLocalFallbackEnabled() {
			http.Error(w, "local fallback login is not enabled", http.StatusNotFound)
			return
		}
	} else if a.mode != "form" {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, a.root(), http.StatusSeeOther)
		} else {
			http.Error(w, "form login is not enabled", http.StatusNotFound)
		}
		return
	} else if r.Method == http.MethodGet {
		if a.sessionValid(r) {
			http.Redirect(w, r, a.safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
			return
		}
		a.loginPage(w, http.StatusOK, "", "", a.safeNext(r.URL.Query().Get("next")))
		return
	}
	if !a.checkOrigin(w, r) {
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" {
		http.Error(w, "login requires application/x-www-form-urlencoded", http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid login form", http.StatusBadRequest)
		return
	}
	next := a.safeNext(r.PostForm.Get("next"))
	username := r.PostForm.Get("username")
	if !a.validCredentials(username, r.PostForm.Get("password")) {
		a.loginPage(w, http.StatusUnauthorized, "Invalid username or password.", username, next)
		return
	}
	if err := a.createSession(w, r); err != nil {
		http.Error(w, "unable to create management session", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (a *adminAuth) logout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if a.mode != "form" && a.mode != "oidc" {
		http.Error(w, "form login is not enabled", http.StatusNotFound)
		return
	}
	if !a.checkOrigin(w, r) {
		return
	}
	a.revoke(r)
	http.SetCookie(w, a.cookie(r, "", time.Unix(1, 0), -1))
	if a.mode == "oidc" {
		a.clearOIDCTxCookie(w, r)
		http.Redirect(w, r, a.loggedOutURL(), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, a.loginURL(), http.StatusSeeOther)
}

// Keep native proxy authentication's forwarding and challenge/redirect behavior
// outside the form mode. Status probes consume the result without forwarding it.
func (a *adminAuth) proxyAuthenticate(r *http.Request) (*http.Response, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, a.config.Admin.ProxyAuth, nil)
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	if clientIP, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		req.Header.Add("X-Forwarded-For", clientIP)
	}
	req.Header.Add("X-Forwarded-Method", r.Method)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	req.Header.Add("X-Forwarded-Proto", proto)
	if r.Host != "" {
		req.Header.Add("X-Forwarded-Host", r.Host)
	}
	req.Header.Add("X-Forwarded-Uri", r.URL.RequestURI())
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client.Do(req)
}

// With the deprecated root prefix the session cookie also accompanies room
// requests. Remove only this owner's cookies, preserving Neko/viewer cookies.
// Form and OIDC modes additionally discard stale browser Basic credentials at dispatch.
func (a *adminAuth) withoutOwnerCredentials(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := r.Clone(r.Context())
		_, secureErr := r.Cookie(adminSessionCookie)
		_, plainErr := r.Cookie(adminPlainSessionCookie)
		_, oidcTxErr := r.Cookie(oidcTxCookie)
		if secureErr == nil || plainErr == nil || oidcTxErr == nil {
			clean.Header.Del("Cookie")
			for _, cookie := range r.Cookies() {
				if cookie.Name != adminSessionCookie && cookie.Name != adminPlainSessionCookie && cookie.Name != oidcTxCookie {
					clean.AddCookie(cookie)
				}
			}
		}
		if a.mode == "form" || a.mode == "oidc" {
			for _, header := range r.Header.Values("Authorization") {
				parts := strings.Fields(header)
				if len(parts) != 0 && strings.EqualFold(parts[0], "Basic") {
					clean.Header.Del("Authorization")
					break
				}
			}
		}
		next.ServeHTTP(w, clean)
	})
}

//go:embed admin_auth_login.html
var adminLoginHTML string

var adminLoginTemplate = template.Must(template.New("admin-login").Parse(adminLoginHTML))

func (a *adminAuth) loginPage(w http.ResponseWriter, status int, message, username, next string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	action := a.loginURL()
	if a.mode == "oidc" {
		action += "?local=1"
	}
	_ = adminLoginTemplate.Execute(w, struct{ Action, Next, Error, Username string }{
		Action: action, Next: next, Error: message, Username: username,
	})
}
