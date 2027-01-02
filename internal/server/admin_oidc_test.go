package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/api"
	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/types"
)

type mockOIDCClaims struct {
	Sub               string   `json:"sub"`
	PreferredUsername string   `json:"preferred_username,omitempty"`
	Email             string   `json:"email,omitempty"`
	EmailVerified     bool     `json:"email_verified"`
	Groups            []string `json:"groups,omitempty"`
}

type mockAuthCode struct {
	clientID      string
	redirectURI   string
	nonce         string
	codeChallenge string
	claims        mockOIDCClaims
}

type mockOIDCIdP struct {
	t                 *testing.T
	server            *httptest.Server
	key               *rsa.PrivateKey
	kid               string
	mu                sync.Mutex
	publicIssuer      string
	expectedClientID  string
	expectedSecret    string
	nextClaims        mockOIDCClaims
	forceNonce        string
	codes             map[string]mockAuthCode
	unavailable       atomic.Bool
	discoveryRequests atomic.Int64
	tokenRequests     atomic.Int64
	jwksRequests      atomic.Int64
	lastTokenQuery    string
	lastRedirectURI   string
}

func newMockOIDCIdP(t *testing.T, publicIssuer, clientID, clientSecret string) *mockOIDCIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &mockOIDCIdP{
		t:                t,
		key:              key,
		kid:              "test-key-1",
		publicIssuer:     publicIssuer,
		expectedClientID: clientID,
		expectedSecret:   clientSecret,
		nextClaims: mockOIDCClaims{
			Sub:               "ylang",
			PreferredUsername: "ylang",
			Email:             "ylangylangcn@gmail.com",
			EmailVerified:     true,
			Groups:            []string{"Administrators"},
		},
		codes: make(map[string]mockAuthCode),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", idp.handleDiscovery)
	mux.HandleFunc("/jwks", idp.handleJWKS)
	mux.HandleFunc("/authorize", idp.handleAuthorize)
	mux.HandleFunc("/token", idp.handleToken)
	idp.server = httptest.NewServer(mux)
	if idp.publicIssuer == "" {
		idp.publicIssuer = idp.server.URL
	}
	t.Cleanup(idp.server.Close)
	return idp
}

func (m *mockOIDCIdP) issuer() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.publicIssuer
}

func (m *mockOIDCIdP) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	m.discoveryRequests.Add(1)
	if m.unavailable.Load() {
		http.Error(w, "idp starting", http.StatusServiceUnavailable)
		return
	}
	iss := strings.TrimRight(m.issuer(), "/")
	doc := map[string]any{
		"issuer":                                iss,
		"authorization_endpoint":                iss + "/authorize",
		"token_endpoint":                        iss + "/token?src=discovery",
		"jwks_uri":                              iss + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

func (m *mockOIDCIdP) handleJWKS(w http.ResponseWriter, r *http.Request) {
	m.jwksRequests.Add(1)
	if m.unavailable.Load() {
		http.Error(w, "idp starting", http.StatusServiceUnavailable)
		return
	}
	pub := m.key.PublicKey
	eBytes := big.NewInt(int64(pub.E)).Bytes()
	jwks := map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"kid": m.kid,
				"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(eBytes),
			},
		},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(jwks)
}

func (m *mockOIDCIdP) issueCodeFromAuthURL(t *testing.T, authURL string) (code, state, redirectURI string) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("invalid authorize URL %q: %v", authURL, err)
	}
	q := u.Query()
	if q.Get("response_type") != "code" {
		t.Fatalf("expected response_type=code, got %q", q.Get("response_type"))
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("missing PKCE S256 challenge in authorize URL: %s", authURL)
	}
	if q.Get("nonce") == "" || q.Get("state") == "" {
		t.Fatalf("missing nonce/state in authorize URL: %s", authURL)
	}
	if q.Get("client_id") != m.expectedClientID {
		t.Fatalf("unexpected client_id %q, want %q", q.Get("client_id"), m.expectedClientID)
	}
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	code = base64.RawURLEncoding.EncodeToString(raw[:])

	m.mu.Lock()
	claims := m.nextClaims
	m.lastRedirectURI = q.Get("redirect_uri")
	m.codes[code] = mockAuthCode{
		clientID:      q.Get("client_id"),
		redirectURI:   q.Get("redirect_uri"),
		nonce:         q.Get("nonce"),
		codeChallenge: q.Get("code_challenge"),
		claims:        claims,
	}
	m.mu.Unlock()
	return code, q.Get("state"), q.Get("redirect_uri")
}

func (m *mockOIDCIdP) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	code, state, redirectURI := m.issueCodeFromAuthURL(m.t, r.URL.String())
	target, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	q := target.Query()
	q.Set("code", code)
	q.Set("state", state)
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (m *mockOIDCIdP) handleToken(w http.ResponseWriter, r *http.Request) {
	m.tokenRequests.Add(1)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.lastTokenQuery = r.URL.RawQuery
	expectedClientID := m.expectedClientID
	expectedSecret := m.expectedSecret
	forcedNonce := m.forceNonce
	m.mu.Unlock()

	// Authenticate confidential client via Basic or form params (oauth2 may use either).
	gotClientID, gotSecret, hasBasic := r.BasicAuth()
	if !hasBasic {
		gotClientID = r.Form.Get("client_id")
		gotSecret = r.Form.Get("client_secret")
	}
	if gotClientID != expectedClientID {
		http.Error(w, "invalid_client", http.StatusUnauthorized)
		return
	}
	if expectedSecret != "" && gotSecret != expectedSecret {
		http.Error(w, "invalid_client_secret", http.StatusUnauthorized)
		return
	}

	code := r.Form.Get("code")
	m.mu.Lock()
	entry, ok := m.codes[code]
	if ok {
		delete(m.codes, code)
	}
	m.mu.Unlock()
	if !ok {
		http.Error(w, "invalid_grant", http.StatusBadRequest)
		return
	}
	if r.Form.Get("redirect_uri") != entry.redirectURI {
		http.Error(w, "redirect_uri_mismatch", http.StatusBadRequest)
		return
	}
	verifier := r.Form.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if gotChallenge != entry.codeChallenge {
		http.Error(w, "invalid_pkce_verifier", http.StatusBadRequest)
		return
	}

	nonce := entry.nonce
	if forcedNonce != "" {
		nonce = forcedNonce
	}
	idToken := m.signIDToken(entry.claims, entry.clientID, nonce)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "mock-access-token",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

func (m *mockOIDCIdP) signIDToken(claims mockOIDCClaims, aud, nonce string) string {
	now := time.Now().UTC()
	headerJSON, _ := json.Marshal(map[string]any{
		"alg": "RS256",
		"typ": "JWT",
		"kid": m.kid,
	})
	payload := map[string]any{
		"iss":            strings.TrimRight(m.issuer(), "/"),
		"sub":            claims.Sub,
		"aud":            aud,
		"exp":            now.Add(10 * time.Minute).Unix(),
		"iat":            now.Unix(),
		"nonce":          nonce,
		"email_verified": claims.EmailVerified,
	}
	if claims.PreferredUsername != "" {
		payload["preferred_username"] = claims.PreferredUsername
	}
	if claims.Email != "" {
		payload["email"] = claims.Email
	}
	if len(claims.Groups) > 0 {
		payload["groups"] = claims.Groups
	}
	payloadJSON, _ := json.Marshal(payload)

	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(payloadJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, m.key, crypto.SHA256, digest[:])
	if err != nil {
		m.t.Fatal(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newOIDCHarness(t *testing.T, idp *mockOIDCIdP, change func(*config.Server), roomCfg *config.Room, rooms types.RoomManager, configureAPI func(*api.ApiManagerCtx)) *adminHarness {
	t.Helper()
	static := t.TempDir()
	for file, body := range map[string]string{
		"index.html":         "<!doctype html><title>Manager</title>",
		"app.js":             "window.manager = true;",
		"auth/oidc/login":    "wrong static oidc login",
		"auth/oidc/callback": "wrong static oidc callback",
		"auth/logged-out":    "wrong static logged-out",
	} {
		p := filepath.Join(static, file)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Server{
		Admin: config.Admin{
			PathPrefix: "/manage",
			Static:     static,
			AuthMode:   "oidc",
			Username:   testOwner,
			Password:   testPassword,
			OIDC: config.AdminOIDC{
				Issuer:           idp.issuer(),
				ClientID:         idp.expectedClientID,
				ClientSecret:     idp.expectedSecret,
				AllowedSubjects:  []string{"ylang"},
				AllowedEmails:    []string{"ylangylangcn@gmail.com"},
				AllowedUsernames: []string{"ylang"},
			},
		},
	}
	if change != nil {
		change(cfg)
	}
	if rooms == nil {
		rooms = agentTestRooms{}
	}
	if roomCfg == nil {
		roomCfg = &config.Room{PathPrefix: "/room/"}
	}
	agents, err := agent.New(rooms, "http://cdp.example.test/room/")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agents.Shutdown)
	apiMgr := api.New(rooms, nil, agents)
	if configureAPI != nil {
		configureAPI(apiMgr)
	}
	manager := New(apiMgr, roomCfg, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Room-Cookie", r.Header.Get("Cookie"))
		w.Header().Set("X-Room-Authorization", r.Header.Get("Authorization"))
		w.Header().Set("X-Room-Path", r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}), agents)
	srv := httptest.NewServer(manager.router)
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := strings.TrimSuffix(cfg.Admin.PathPrefix, "/")
	return &adminHarness{
		manager:   manager,
		server:    srv,
		client:    client,
		prefix:    base,
		apiURL:    base + "/api/agent/rooms/stable/keys",
		loginURL:  base + "/auth/login",
		logoutURL: base + "/auth/logout",
	}
}

func (h *adminHarness) oidcStart(t *testing.T, target string, headers http.Header) (authURL string, txCookie *http.Cookie) {
	t.Helper()
	res, body := h.request(t, http.MethodGet, target, "", headers, nil)
	expectStatus(t, res, http.StatusFound, body)
	authURL = res.Header.Get("Location")
	if authURL == "" {
		t.Fatal("OIDC login did not set Location redirect")
	}
	for _, c := range res.Cookies() {
		if c.Name == oidcTxCookie {
			txCookie = c
		}
	}
	if txCookie == nil {
		t.Fatal("OIDC login did not set neko_rooms_oidc_tx cookie")
	}
	return authURL, txCookie
}

func (h *adminHarness) oidcCompleteLogin(t *testing.T, idp *mockOIDCIdP, next string) (*http.Response, string, *http.Cookie) {
	t.Helper()
	startURL := h.prefix + "/auth/oidc/login"
	if next != "" {
		startURL += "?next=" + url.QueryEscape(next)
	}
	authURL, txCookie := h.oidcStart(t, startURL, nil)
	code, state, _ := idp.issueCodeFromAuthURL(t, authURL)
	cbURL := h.prefix + "/auth/oidc/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
	res, body := h.request(t, http.MethodGet, cbURL, "", nil, txCookie)
	var sessCookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == adminSessionCookie || c.Name == adminPlainSessionCookie {
			sessCookie = c
		}
	}
	return res, body, sessCookie
}

func TestOIDCHappyPathSessionPersistenceAndOwnerLogin(t *testing.T) {
	const secretRoomAdminPass = "room-admin-pass-oidc-test"
	const issuedRoomToken = "neko-v3-oidc-room-token"

	upstreamRoom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"` + issuedRoomToken + `"}`))
	}))
	defer upstreamRoom.Close()

	rooms := &ownerLoginRooms{
		entries: map[string]*types.RoomEntry{
			"aaaaaaaaaaaa": {ID: "aaaaaaaaaaaa", Name: "yahaha", Running: true},
		},
		settings: map[string]*types.RoomSettings{
			"aaaaaaaaaaaa": {Name: "yahaha", AdminPass: secretRoomAdminPass, UserPass: "user-pass"},
		},
	}

	dataDir := t.TempDir()
	roomCfg := &config.Room{PathPrefix: "/room/", StorageEnabled: true, StorageInternal: dataDir}
	idp := newMockOIDCIdP(t, "", "neko-rooms", "super-secret-client")
	h := newOIDCHarness(t, idp, nil, roomCfg, rooms, func(apiMgr *api.ApiManagerCtx) {
		apiMgr.SetRoomLoginEndpoint(upstreamRoom.Client(), func(entry *types.RoomEntry) (string, error) {
			return upstreamRoom.URL + "/api/login", nil
		})
	})

	// 1. Unauthenticated HTML GET to /manage/ redirects directly (303) to /manage/auth/oidc/login?next=...
	res, body := h.request(t, http.MethodGet, "/manage/?tab=rooms", "", http.Header{"Accept": {"text/html"}}, nil)
	expectStatus(t, res, http.StatusSeeOther, body)
	if got := res.Header.Get("Location"); got != "/manage/auth/oidc/login?next=%2Fmanage%2F%3Ftab%3Drooms" {
		t.Fatalf("unexpected redirect location: %q", got)
	}

	// 2. Unauthenticated /auth/status reports oidc mode and /manage/auth/oidc/login.
	res, body = h.request(t, http.MethodGet, "/manage/auth/status", "", nil, nil)
	expectStatus(t, res, http.StatusOK, body)
	var status map[string]any
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatal(err)
	}
	if status["mode"] != "oidc" || status["authenticated"] != false || status["login_url"] != "/manage/auth/oidc/login" || status["logout_url"] != "/manage/auth/logout" {
		t.Fatalf("unexpected unauthenticated oidc status: %s", body)
	}

	// 3. Complete Auth Code + PKCE S256 login.
	res, body, sessCookie := h.oidcCompleteLogin(t, idp, "/manage/?tab=rooms")
	expectStatus(t, res, http.StatusSeeOther, body)
	if res.Header.Get("Location") != "/manage/?tab=rooms" {
		t.Fatalf("callback did not redirect to safe next: %q", res.Header.Get("Location"))
	}
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteLaxMode || sessCookie.MaxAge != int(adminSessionLifetime.Seconds()) {
		t.Fatalf("unexpected 30-day session cookie: %+v", sessCookie)
	}
	// Tx cookie must be cleared on callback.
	clearedTx := false
	for _, c := range res.Cookies() {
		if c.Name == oidcTxCookie && c.MaxAge == -1 && c.Path == "/manage/auth/oidc" {
			clearedTx = true
		}
	}
	if !clearedTx {
		t.Fatalf("callback did not clear %s cookie: %+v", oidcTxCookie, res.Cookies())
	}

	// 4. Manager HTML & /auth/status now succeed with OIDC username "ylang".
	res, body = h.request(t, http.MethodGet, "/manage/", "", http.Header{"Accept": {"text/html"}}, sessCookie)
	expectStatus(t, res, http.StatusOK, body)
	if !strings.Contains(body, "<title>Manager</title>") {
		t.Fatalf("unexpected manager HTML body: %s", body)
	}
	res, body = h.request(t, http.MethodGet, "/manage/auth/status", "", nil, sessCookie)
	expectStatus(t, res, http.StatusOK, body)
	if !strings.Contains(body, `"authenticated":true`) || !strings.Contains(body, `"username":"ylang"`) {
		t.Fatalf("unexpected authenticated oidc status: %s", body)
	}

	// 5. owner-login works with OIDC-minted session cookie + same-origin CSRF check.
	res, body = h.request(t, http.MethodPost, "/manage/api/rooms/yahaha/owner-login", "", http.Header{"Origin": {h.server.URL}}, sessCookie)
	expectStatus(t, res, http.StatusOK, body)
	if !strings.Contains(body, issuedRoomToken) || strings.Contains(body, secretRoomAdminPass) {
		t.Fatalf("unexpected owner-login response: %s", body)
	}

	// 6. Session persisted to admin-sessions.json survives manager restart (even when local fallback username differs).
	hRestarted := newOIDCHarness(t, idp, nil, roomCfg, rooms, nil)
	res, body = hRestarted.request(t, http.MethodGet, "/manage/auth/status", "", nil, sessCookie)
	expectStatus(t, res, http.StatusOK, body)
	if !strings.Contains(body, `"authenticated":true`) || !strings.Contains(body, `"username":"ylang"`) {
		t.Fatalf("OIDC session did not survive restart: %s", body)
	}
}

func TestOIDCInternalBaseURLBackchannelRewrite(t *testing.T) {
	// Public issuer is unreachable over DNS/network; all backchannel calls MUST be
	// rewritten to internal mock server while browser authorize URL stays public
	// and ID token iss validation checks the public issuer.
	const publicIssuer = "https://auth.cn.csylang.cn"
	idp := newMockOIDCIdP(t, publicIssuer, "neko-rooms", "internal-secret")

	h := newOIDCHarness(t, idp, func(cfg *config.Server) {
		cfg.Proxy = true
		cfg.Admin.OIDC.Issuer = publicIssuer
		cfg.Admin.OIDC.InternalBaseURL = idp.server.URL
		cfg.Admin.OIDC.RedirectURL = "https://neko.cn.csylang.uk/manage/auth/oidc/callback"
	}, nil, nil, nil)

	authURL, txCookie := h.oidcStart(t, "/manage/auth/oidc/login?next=%2Fmanage%2F", http.Header{
		"X-Forwarded-Proto": {"https"},
		"X-Forwarded-Host":  {"neko.cn.csylang.uk"},
	})
	if !strings.HasPrefix(authURL, publicIssuer+"/authorize?") {
		t.Fatalf("browser authorize redirect did not use public issuer: %q", authURL)
	}
	if !txCookie.Secure || !txCookie.HttpOnly || txCookie.SameSite != http.SameSiteLaxMode || txCookie.Path != "/manage/auth/oidc" || txCookie.MaxAge != 600 {
		t.Fatalf("unexpected HTTPS tx cookie attributes: %+v", txCookie)
	}

	code, state, redirectURI := idp.issueCodeFromAuthURL(t, authURL)
	if redirectURI != "https://neko.cn.csylang.uk/manage/auth/oidc/callback" {
		t.Fatalf("unexpected redirect_uri: %q", redirectURI)
	}

	cbURL := "/manage/auth/oidc/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
	res, body := h.request(t, http.MethodGet, cbURL, "", http.Header{
		"X-Forwarded-Proto": {"https"},
		"X-Forwarded-Host":  {"neko.cn.csylang.uk"},
	}, txCookie)
	expectStatus(t, res, http.StatusSeeOther, body)
	if idp.discoveryRequests.Load() != 1 || idp.tokenRequests.Load() != 1 || idp.jwksRequests.Load() != 1 {
		t.Fatalf("expected discovery=1 token=1 jwks=1 on internal server, got discovery=%d token=%d jwks=%d",
			idp.discoveryRequests.Load(), idp.tokenRequests.Load(), idp.jwksRequests.Load())
	}
	idp.mu.Lock()
	gotTokenQuery := idp.lastTokenQuery
	idp.mu.Unlock()
	if gotTokenQuery != "src=discovery" {
		t.Fatalf("backchannel rewrite dropped query params: got %q, want %q", gotTokenQuery, "src=discovery")
	}

	var secureCookie *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == adminSessionCookie {
			secureCookie = c
		}
	}
	if secureCookie == nil || !secureCookie.Secure {
		t.Fatalf("trusted HTTPS callback did not set Secure %s cookie: %+v", adminSessionCookie, res.Cookies())
	}
}

func TestOIDCAllowlistEnforcement(t *testing.T) {
	tests := []struct {
		name       string
		oidcCfg    func(*config.AdminOIDC)
		claims     mockOIDCClaims
		wantStatus int
	}{
		{
			name: "allowed subject matches",
			oidcCfg: func(c *config.AdminOIDC) {
				c.AllowedSubjects = []string{"ylang"}
				c.AllowedEmails = nil
				c.AllowedUsernames = nil
			},
			claims:     mockOIDCClaims{Sub: "ylang", PreferredUsername: "other", Email: "x@test", EmailVerified: false},
			wantStatus: http.StatusSeeOther,
		},
		{
			name: "allowed subject mismatch rejected",
			oidcCfg: func(c *config.AdminOIDC) {
				c.AllowedSubjects = []string{"ylang"}
				c.AllowedEmails = nil
				c.AllowedUsernames = nil
			},
			claims:     mockOIDCClaims{Sub: "intruder", PreferredUsername: "ylang", Email: "ylangylangcn@gmail.com", EmailVerified: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "allowed email case-insensitive with verified true",
			oidcCfg: func(c *config.AdminOIDC) {
				c.AllowedSubjects = nil
				c.AllowedEmails = []string{"ylangylangcn@gmail.com"}
				c.AllowedUsernames = nil
			},
			claims:     mockOIDCClaims{Sub: "u1", Email: "YlangYlangCN@Gmail.com", EmailVerified: true},
			wantStatus: http.StatusSeeOther,
		},
		{
			name: "allowed email rejected when email_verified is false",
			oidcCfg: func(c *config.AdminOIDC) {
				c.AllowedSubjects = nil
				c.AllowedEmails = []string{"ylangylangcn@gmail.com"}
				c.AllowedUsernames = nil
			},
			claims:     mockOIDCClaims{Sub: "u1", Email: "ylangylangcn@gmail.com", EmailVerified: false},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "allowed username matches",
			oidcCfg: func(c *config.AdminOIDC) {
				c.AllowedSubjects = nil
				c.AllowedEmails = nil
				c.AllowedUsernames = []string{"ylang"}
			},
			claims:     mockOIDCClaims{Sub: "u2", PreferredUsername: "ylang"},
			wantStatus: http.StatusSeeOther,
		},
		{
			name: "multi-allowlist requires ALL configured allowlists to match",
			oidcCfg: func(c *config.AdminOIDC) {
				c.AllowedSubjects = []string{"ylang"}
				c.AllowedEmails = []string{"ylangylangcn@gmail.com"}
				c.AllowedUsernames = []string{"ylang"}
			},
			claims:     mockOIDCClaims{Sub: "ylang", PreferredUsername: "wrong-user", Email: "ylangylangcn@gmail.com", EmailVerified: true},
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idp := newMockOIDCIdP(t, "", "neko-rooms", "secret")
			idp.mu.Lock()
			idp.nextClaims = tc.claims
			idp.mu.Unlock()

			h := newOIDCHarness(t, idp, func(cfg *config.Server) {
				tc.oidcCfg(&cfg.Admin.OIDC)
			}, nil, nil, nil)

			res, body, sessCookie := h.oidcCompleteLogin(t, idp, "/manage/")
			expectStatus(t, res, tc.wantStatus, body)
			if tc.wantStatus == http.StatusSeeOther && sessCookie == nil {
				t.Fatal("expected session cookie on allowed login")
			}
			if tc.wantStatus != http.StatusSeeOther && sessCookie != nil {
				t.Fatalf("denied login issued a session cookie: %+v", sessCookie)
			}
		})
	}

	// Direct fail-closed unit check on adminOIDC.isAllowed when all allowlists are empty.
	empty := &adminOIDC{}
	if empty.isAllowed(oidcClaims{Subject: "ylang", PreferredUsername: "ylang", Email: "ylangylangcn@gmail.com", EmailVerified: true}) {
		t.Fatal("empty allowlists must fail closed")
	}
}

func TestOIDCSecurityChecksCSRFAndCredentialIsolation(t *testing.T) {
	idp := newMockOIDCIdP(t, "", "neko-rooms", "secret")
	h := newOIDCHarness(t, idp, func(cfg *config.Server) {
		cfg.CORS = true
	}, nil, nil, nil)

	// 1. Bare 401 with NO WWW-Authenticate header on API / non-HTML requests (even with Basic/Bearer).
	for _, target := range []string{h.apiURL, "/manage/api/rooms/yahaha/owner-login", "/manage/app.js"} {
		for _, authHeader := range []string{"", basicHeader(testOwner, testPassword), "Bearer agent-token"} {
			headers := http.Header{}
			if authHeader != "" {
				headers.Set("Authorization", authHeader)
			}
			res, body := h.request(t, http.MethodGet, target, "", headers, nil)
			expectStatus(t, res, http.StatusUnauthorized, body)
			if res.Header.Get("WWW-Authenticate") != "" || res.Header.Get("Location") != "" {
				t.Fatalf("API/non-HTML 401 emitted WWW-Authenticate or redirect: %v", res.Header)
			}
		}
	}

	// 2. Missing tx cookie rejected with 400 and clears cookie.
	res, body := h.request(t, http.MethodGet, "/manage/auth/oidc/callback?code=abc&state=xyz", "", nil, nil)
	expectStatus(t, res, http.StatusBadRequest, body)

	// 3. Mismatched state rejected with 400 and consumes tx (cannot replay with right state afterwards).
	authURL, txCookie := h.oidcStart(t, "/manage/auth/oidc/login", nil)
	code, state, _ := idp.issueCodeFromAuthURL(t, authURL)
	res, body = h.request(t, http.MethodGet, "/manage/auth/oidc/callback?code="+url.QueryEscape(code)+"&state=wrong-state", "", nil, txCookie)
	expectStatus(t, res, http.StatusBadRequest, body)
	// Replay with real state must also fail because tx was atomically popped.
	res, body = h.request(t, http.MethodGet, "/manage/auth/oidc/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), "", nil, txCookie)
	expectStatus(t, res, http.StatusBadRequest, body)

	// 4. Wrong nonce in ID token rejected with 401 and no session issued.
	idp.mu.Lock()
	idp.forceNonce = "tampered-nonce"
	idp.mu.Unlock()
	res, body, sessCookie := h.oidcCompleteLogin(t, idp, "/manage/")
	expectStatus(t, res, http.StatusUnauthorized, body)
	if sessCookie != nil {
		t.Fatal("tampered nonce issued a session cookie")
	}
	idp.mu.Lock()
	idp.forceNonce = ""
	idp.mu.Unlock()

	// 5. Replayed callback after a valid login fails with 400.
	authURL, txCookie = h.oidcStart(t, "/manage/auth/oidc/login", nil)
	code, state, _ = idp.issueCodeFromAuthURL(t, authURL)
	cbURL := "/manage/auth/oidc/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
	res, body = h.request(t, http.MethodGet, cbURL, "", nil, txCookie)
	expectStatus(t, res, http.StatusSeeOther, body)
	var validSess *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == adminPlainSessionCookie {
			validSess = c
		}
	}
	if validSess == nil {
		t.Fatal("missing session cookie")
	}
	res, body = h.request(t, http.MethodGet, cbURL, "", nil, txCookie)
	expectStatus(t, res, http.StatusBadRequest, body)

	// 6. checkOrigin() CSRF protection on POST /manage/api/* and POST /manage/auth/logout.
	pendingID, _ := h.createPendingAgentRequest(t)
	approveURL := "/manage/api/agent/rooms/stable/requests/" + pendingID + "/approve"
	for _, headers := range []http.Header{nil, {"Origin": {"http://evil.test"}}, {"Referer": {"http://evil.test/manage/"}}} {
		res, body = h.request(t, http.MethodPost, approveURL, `{}`, headers, validSess)
		expectStatus(t, res, http.StatusForbidden, body)
		res, body = h.request(t, http.MethodPost, h.logoutURL, "", headers, validSess)
		expectStatus(t, res, http.StatusForbidden, body)
	}
	res, body = h.request(t, http.MethodPost, approveURL, `{}`, http.Header{"Origin": {h.server.URL}}, validSess)
	expectStatus(t, res, http.StatusOK, body)

	// 7. CORS does not expose owner API to foreign origin in oidc mode.
	res, body = h.request(t, http.MethodGet, h.apiURL, "", http.Header{"Origin": {"http://evil.test"}}, validSess)
	expectStatus(t, res, http.StatusOK, body)
	if res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS exposed owner API to foreign origin in oidc mode")
	}

	// 8. withoutOwnerCredentials strips session cookies, neko_rooms_oidc_tx, and Basic Authorization.
	req, err := http.NewRequest(http.MethodGet, h.server.URL+"/room/stable/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", basicHeader(testOwner, testPassword))
	req.AddCookie(&http.Cookie{Name: "neko_viewer", Value: "keep-me"})
	req.AddCookie(validSess)
	req.AddCookie(&http.Cookie{Name: adminSessionCookie, Value: "secure-token"})
	req.AddCookie(&http.Cookie{Name: oidcTxCookie, Value: "tx-secret"})
	roomRes, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	roomRes.Body.Close()
	if roomRes.StatusCode != http.StatusTeapot {
		t.Fatalf("unexpected room status %d", roomRes.StatusCode)
	}
	if roomRes.Header.Get("X-Room-Cookie") != "neko_viewer=keep-me" || roomRes.Header.Get("X-Room-Authorization") != "" {
		t.Fatalf("room dispatch leaked owner/OIDC credentials: %v", roomRes.Header)
	}

	// 9. Bounded transaction store evicts oldest entries when exceeding oidcTxMaxEntries.
	for i := 0; i < oidcTxMaxEntries+20; i++ {
		if _, _, err := h.manager.auth.oidc.createTransaction("/manage/", h.server.URL+"/manage/auth/oidc/callback"); err != nil {
			t.Fatal(err)
		}
	}
	h.manager.auth.oidc.txMu.Lock()
	txCount := len(h.manager.auth.oidc.txs)
	h.manager.auth.oidc.txMu.Unlock()
	if txCount != oidcTxMaxEntries {
		t.Fatalf("tx store size = %d, want capped at %d", txCount, oidcTxMaxEntries)
	}
}

func TestOIDCLogoutAndLoggedOutPage(t *testing.T) {
	idp := newMockOIDCIdP(t, "", "neko-rooms", "secret")
	h := newOIDCHarness(t, idp, nil, nil, nil, nil)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	h.client.Jar = jar

	res, body, sessCookie := h.oidcCompleteLogin(t, idp, "/manage/")
	expectStatus(t, res, http.StatusSeeOther, body)
	if sessCookie == nil {
		t.Fatal("missing session cookie")
	}

	// POST /manage/auth/logout revokes session, clears cookie, redirects 303 to /manage/auth/logged-out.
	res, body = h.request(t, http.MethodPost, h.logoutURL, "", http.Header{"Origin": {h.server.URL}}, nil)
	expectStatus(t, res, http.StatusSeeOther, body)
	if got := res.Header.Get("Location"); got != "/manage/auth/logged-out" {
		t.Fatalf("oidc logout redirected to %q, want /manage/auth/logged-out", got)
	}

	// Old session cookie is revoked and no longer accepted.
	res, body = h.request(t, http.MethodGet, h.apiURL, "", nil, sessCookie)
	expectStatus(t, res, http.StatusUnauthorized, body)

	// GET /manage/auth/logged-out renders clean minimal HTML with SSO sign-in button and local fallback link, no redirect loop.
	res, body = h.request(t, http.MethodGet, "/manage/auth/logged-out", "", nil, nil)
	expectStatus(t, res, http.StatusOK, body)
	if !strings.Contains(body, `href="/manage/auth/oidc/login"`) || !strings.Contains(body, "Sign in with SSO") {
		t.Fatalf("logged-out page missing SSO sign-in CTA: %s", body)
	}
	if !strings.Contains(body, `href="/manage/auth/login?local=1"`) {
		t.Fatalf("logged-out page missing optional local fallback link: %s", body)
	}

	// When local fallback is disabled, logged-out page omits local fallback link.
	disabled := false
	hNoLocal := newOIDCHarness(t, idp, func(cfg *config.Server) {
		cfg.Admin.OIDC.LocalFallback = &disabled
	}, nil, nil, nil)
	res, body = hNoLocal.request(t, http.MethodGet, "/manage/auth/logged-out", "", nil, nil)
	expectStatus(t, res, http.StatusOK, body)
	if strings.Contains(body, "local=1") {
		t.Fatalf("logged-out page showed local login link when local_fallback=false: %s", body)
	}
}

func TestOIDCLazyDiscoveryRecoveryAndLocalFallback(t *testing.T) {
	idp := newMockOIDCIdP(t, "", "neko-rooms", "secret-from-file")
	idp.unavailable.Store(true)

	secretPath := filepath.Join(t.TempDir(), "oidc-client-secret")
	if err := os.WriteFile(secretPath, []byte("secret-from-file\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Server starts cleanly even while IdP is down (lazy discovery).
	h := newOIDCHarness(t, idp, func(cfg *config.Server) {
		cfg.Admin.OIDC.ClientSecret = ""
		cfg.Admin.OIDC.ClientSecretFile = secretPath
	}, nil, nil, nil)

	// 2. SSO login returns 503 with link to ?local=1 fallback.
	res, body := h.request(t, http.MethodGet, "/manage/auth/oidc/login?next=%2Fmanage%2F", "", nil, nil)
	expectStatus(t, res, http.StatusServiceUnavailable, body)
	if !strings.Contains(body, "/manage/auth/login?local=1") {
		t.Fatalf("503 SSO unavailable page missing local fallback link: %s", body)
	}

	// 3. GET /manage/auth/login without ?local=1 redirects to /manage/auth/oidc/login.
	res, body = h.request(t, http.MethodGet, "/manage/auth/login?next=%2Fmanage%2F", "", nil, nil)
	expectStatus(t, res, http.StatusSeeOther, body)
	if got := res.Header.Get("Location"); got != "/manage/auth/oidc/login?next=%2Fmanage%2F" {
		t.Fatalf("GET /auth/login without local=1 got %q", got)
	}

	// 4. Break-glass ?local=1 form login works while IdP is still down!
	res, body = h.request(t, http.MethodGet, "/manage/auth/login?local=1&next=%2Fmanage%2F", "", nil, nil)
	expectStatus(t, res, http.StatusOK, body)
	assertNativeForm(t, body, "/manage/auth/login?local=1")

	res, body = h.request(t, http.MethodPost, "/manage/auth/login?local=1", url.Values{
		"username": {testOwner}, "password": {testPassword}, "next": {"/manage/"},
	}.Encode(), http.Header{"Origin": {h.server.URL}, "Content-Type": {"application/x-www-form-urlencoded"}}, nil)
	expectStatus(t, res, http.StatusSeeOther, body)
	var localSess *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == adminPlainSessionCookie {
			localSess = c
		}
	}
	if localSess == nil {
		t.Fatal("break-glass local login did not issue session cookie")
	}
	res, body = h.request(t, http.MethodGet, h.apiURL, "", nil, localSess)
	expectStatus(t, res, http.StatusOK, body)

	// 5. Disabled local fallback rejects ?local=1 GET and POST with 404.
	disabled := false
	hDisabled := newOIDCHarness(t, idp, func(cfg *config.Server) {
		cfg.Admin.OIDC.LocalFallback = &disabled
	}, nil, nil, nil)
	res, body = hDisabled.request(t, http.MethodGet, "/manage/auth/login?local=1", "", nil, nil)
	expectStatus(t, res, http.StatusNotFound, body)
	res, body = hDisabled.request(t, http.MethodPost, "/manage/auth/login?local=1", url.Values{
		"username": {testOwner}, "password": {testPassword},
	}.Encode(), http.Header{"Origin": {hDisabled.server.URL}, "Content-Type": {"application/x-www-form-urlencoded"}}, nil)
	expectStatus(t, res, http.StatusNotFound, body)

	// 6. Once IdP comes online, lazy discovery automatically succeeds without restarting server,
	//    and client_secret loaded from ClientSecretFile authenticates token exchange!
	idp.unavailable.Store(false)
	res, body, oidcSess := h.oidcCompleteLogin(t, idp, "/manage/")
	expectStatus(t, res, http.StatusSeeOther, body)
	if oidcSess == nil {
		t.Fatal("OIDC login failed after IdP recovered")
	}
	res, body = h.request(t, http.MethodGet, h.apiURL, "", nil, oidcSess)
	expectStatus(t, res, http.StatusOK, body)
}

func TestOIDCRedirectURIFallbackDerivationFromTrustedProxy(t *testing.T) {
	idp := newMockOIDCIdP(t, "", "neko-rooms", "secret")
	h := newOIDCHarness(t, idp, func(cfg *config.Server) {
		cfg.Proxy = true
		cfg.Admin.OIDC.RedirectURL = ""
	}, nil, nil, nil)

	authURL, _ := h.oidcStart(t, "/manage/auth/oidc/login", http.Header{
		"X-Forwarded-Proto": {"https"},
		"X-Forwarded-Host":  {"neko.cn.csylang.uk"},
	})
	_, _, redirectURI := idp.issueCodeFromAuthURL(t, authURL)
	if redirectURI != "https://neko.cn.csylang.uk/manage/auth/oidc/callback" {
		t.Fatalf("derived redirect_uri = %q, want https://neko.cn.csylang.uk/manage/auth/oidc/callback", redirectURI)
	}
}
