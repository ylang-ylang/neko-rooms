package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/api"
	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/types"
)

type ownerLoginRooms struct {
	types.RoomManager
	entries  map[string]*types.RoomEntry
	settings map[string]*types.RoomSettings
}

func (r *ownerLoginRooms) GetEntryByName(_ context.Context, name string) (*types.RoomEntry, error) {
	for _, entry := range r.entries {
		if entry.Name == name {
			copied := *entry
			return &copied, nil
		}
	}
	return nil, types.ErrRoomNotFound
}

func (r *ownerLoginRooms) GetEntry(_ context.Context, id string) (*types.RoomEntry, error) {
	entry, ok := r.entries[id]
	if !ok {
		return nil, types.ErrRoomNotFound
	}
	copied := *entry
	return &copied, nil
}

func (r *ownerLoginRooms) GetSettings(_ context.Context, id string) (*types.RoomSettings, error) {
	settings, ok := r.settings[id]
	if !ok {
		return nil, types.ErrRoomNotFound
	}
	copied := *settings
	return &copied, nil
}

func TestFormSessionPersistenceAcrossRestartsAndRollingTTL(t *testing.T) {
	dataDir := t.TempDir()
	storePath := filepath.Join(dataDir, "admin-sessions.json")
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	buildHarness := func() *adminHarness {
		rooms := agentTestRooms{}
		agents, err := agent.New(rooms, "http://cdp.example.test/room/")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(agents.Shutdown)
		cfg := &config.Server{Admin: config.Admin{
			PathPrefix: "/manage",
			AuthMode:   "form",
			Username:   testOwner,
			Password:   testPassword,
		}}
		roomCfg := &config.Room{
			StorageEnabled:  true,
			StorageInternal: dataDir,
		}
		manager := New(api.New(rooms, nil, agents), roomCfg, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		}), agents)
		manager.auth.now = getNow
		srv := httptest.NewServer(manager.router)
		t.Cleanup(srv.Close)
		client := srv.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &adminHarness{
			manager:   manager,
			server:    srv,
			client:    client,
			prefix:    "/manage",
			apiURL:    "/manage/api/agent/rooms/stable/keys",
			loginURL:  "/manage/auth/login",
			logoutURL: "/manage/auth/logout",
		}
	}

	h1 := buildHarness()
	cookie := h1.login(t, "/manage/")
	if cookie.MaxAge != int((30*24*time.Hour).Seconds()) {
		t.Fatalf("expected 30-day session cookie MaxAge, got %d", cookie.MaxAge)
	}

	// Verify file permissions (0600) and hash-only storage (no plaintext token or password on disk).
	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("expected %s to exist: %v", storePath, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("admin-sessions.json permissions = %#o, want 0600", perm)
	}
	rawBytes, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	rawText := string(rawBytes)
	if strings.Contains(rawText, cookie.Value) || strings.Contains(rawText, testPassword) {
		t.Fatalf("admin-sessions.json leaked plaintext token or password: %s", rawText)
	}
	wantHash := sha256.Sum256([]byte(cookie.Value))
	var doc persistedAdminSessionStore
	if err := json.Unmarshal(rawBytes, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != adminSessionStoreVersion || len(doc.Sessions) != 1 {
		t.Fatalf("unexpected persisted store doc: %+v", doc)
	}
	if doc.Sessions[0].TokenHash != hex.EncodeToString(wantHash[:]) || doc.Sessions[0].Username != testOwner {
		t.Fatalf("unexpected persisted session entry: %+v", doc.Sessions[0])
	}
	initialExpiry := doc.Sessions[0].ExpiresAt

	// Simulate manager restart: a brand-new server instance reading the same dataDir keeps the session valid.
	h2 := buildHarness()
	res, body := h2.request(t, "GET", h2.apiURL, "", nil, cookie)
	expectStatus(t, res, http.StatusOK, body)
	if len(res.Cookies()) != 0 {
		t.Fatalf("expected no immediate Set-Cookie before renewInterval, got %+v", res.Cookies())
	}

	// Advance clock past 1h renewInterval and verify rolling/sliding renewal updates both Set-Cookie and disk.
	advance(2 * time.Hour)
	res, body = h2.request(t, "GET", h2.apiURL, "", nil, cookie)
	expectStatus(t, res, http.StatusOK, body)
	if len(res.Cookies()) != 1 {
		t.Fatalf("expected sliding renewal Set-Cookie after 2h, got %d cookies", len(res.Cookies()))
	}
	renewedCookie := res.Cookies()[0]
	if !renewedCookie.HttpOnly || renewedCookie.SameSite != http.SameSiteLaxMode || renewedCookie.Path != "/manage" || !renewedCookie.Expires.After(initialExpiry) {
		t.Fatalf("invalid renewed cookie: %+v", renewedCookie)
	}
	rawBytes, err = os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var renewedDoc persistedAdminSessionStore
	if err := json.Unmarshal(rawBytes, &renewedDoc); err != nil {
		t.Fatal(err)
	}
	if len(renewedDoc.Sessions) != 1 || !renewedDoc.Sessions[0].ExpiresAt.After(initialExpiry) {
		t.Fatalf("expected persisted expires_at to slide forward: before=%v after=%+v", initialExpiry, renewedDoc.Sessions)
	}

	// Logout persists removal so a restarted manager cannot resurrect the revoked session.
	res, body = h2.request(t, "POST", h2.logoutURL, "", http.Header{"Origin": {h2.server.URL}}, cookie)
	expectStatus(t, res, http.StatusSeeOther, body)
	h3 := buildHarness()
	res, body = h3.request(t, "GET", h3.apiURL, "", nil, cookie)
	expectStatus(t, res, http.StatusUnauthorized, body)
}

func TestOwnerRoomAutoLoginEndpointAndUXAssets(t *testing.T) {
	const secretRoomAdminPass = "super-secret-room-admin-pass-24ch"
	const issuedRoomToken = "neko-v3-session-token-xyz"

	var upstreamMu sync.Mutex
	var upstreamStatus = http.StatusOK
	var upstreamBody = `{"token":"` + issuedRoomToken + `"}`
	var receivedReq struct {
		Method   string
		Path     string
		Username string
		Password string
	}

	upstreamRoom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		upstreamMu.Lock()
		receivedReq.Method = r.Method
		receivedReq.Path = r.URL.Path
		receivedReq.Username = body.Username
		receivedReq.Password = body.Password
		status := upstreamStatus
		respBody := upstreamBody
		upstreamMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	defer upstreamRoom.Close()

	rooms := &ownerLoginRooms{
		entries: map[string]*types.RoomEntry{
			"aaaaaaaaaaaa": {ID: "aaaaaaaaaaaa", Name: "yahaha", Running: true},
			"bbbbbbbbbbbb": {ID: "bbbbbbbbbbbb", Name: "stopped-room", Running: false},
		},
		settings: map[string]*types.RoomSettings{
			"aaaaaaaaaaaa": {Name: "yahaha", AdminPass: secretRoomAdminPass, UserPass: "user-pass"},
			"bbbbbbbbbbbb": {Name: "stopped-room", AdminPass: secretRoomAdminPass, UserPass: "user-pass"},
		},
	}

	agents, err := agent.New(rooms, "http://cdp.example.test/room/")
	if err != nil {
		t.Fatal(err)
	}
	defer agents.Shutdown()

	apiMgr := api.New(rooms, nil, agents)
	apiMgr.SetRoomLoginEndpoint(upstreamRoom.Client(), func(entry *types.RoomEntry) (string, error) {
		return upstreamRoom.URL + "/api/login", nil
	})

	cfg := &config.Server{Admin: config.Admin{
		PathPrefix: "/manage",
		AuthMode:   "form",
		Username:   testOwner,
		Password:   testPassword,
	}}
	manager := New(apiMgr, &config.Room{PathPrefix: "/room/"}, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}), agents)
	srv := httptest.NewServer(manager.router)
	defer srv.Close()

	client := srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	h := &adminHarness{
		manager:   manager,
		server:    srv,
		client:    client,
		prefix:    "/manage",
		loginURL:  "/manage/auth/login",
		logoutURL: "/manage/auth/logout",
	}

	// 1. Unauthenticated guest receives 401 cleanly.
	res, body := h.request(t, "POST", "/manage/api/rooms/yahaha/owner-login", "", http.Header{"Origin": {h.server.URL}}, nil)
	expectStatus(t, res, http.StatusUnauthorized, body)
	if strings.Contains(body, secretRoomAdminPass) || strings.Contains(body, issuedRoomToken) {
		t.Fatalf("unauthenticated response leaked secrets: %s", body)
	}

	// 2. Authenticated Owner with bad or missing Origin receives 403 (same-origin CSRF protection).
	cookie := h.login(t, "/manage/")
	for _, headers := range []http.Header{nil, {"Origin": {"http://evil.test"}}} {
		res, body = h.request(t, "POST", "/manage/api/rooms/yahaha/owner-login", "", headers, cookie)
		expectStatus(t, res, http.StatusForbidden, body)
	}

	// 3. Authenticated Owner with same-origin Origin gets 200 {token, username:"admin"}, Cache-Control: no-store, and NEVER AdminPass.
	res, body = h.request(t, "POST", "/manage/api/rooms/yahaha/owner-login", "", http.Header{"Origin": {h.server.URL}}, cookie)
	expectStatus(t, res, http.StatusOK, body)
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", res.Header.Get("Cache-Control"))
	}
	if strings.Contains(body, secretRoomAdminPass) {
		t.Fatalf("owner-login response leaked AdminPass: %s", body)
	}
	var loginResp map[string]any
	if err := json.Unmarshal([]byte(body), &loginResp); err != nil {
		t.Fatal(err)
	}
	if len(loginResp) != 2 || loginResp["token"] != issuedRoomToken || loginResp["username"] != "admin" {
		t.Fatalf("unexpected owner-login response payload: %s", body)
	}
	upstreamMu.Lock()
	gotReq := receivedReq
	upstreamMu.Unlock()
	if gotReq.Method != http.MethodPost || gotReq.Path != "/api/login" || gotReq.Username != "admin" || gotReq.Password != secretRoomAdminPass {
		t.Fatalf("unexpected upstream /api/login request: %+v", gotReq)
	}

	// 4. Container ID lookup also works.
	res, body = h.request(t, "POST", "/manage/api/rooms/aaaaaaaaaaaa/owner-login", "", http.Header{"Origin": {h.server.URL}}, cookie)
	expectStatus(t, res, http.StatusOK, body)

	// 5. Stopped room returns 503; missing room returns 404.
	res, body = h.request(t, "POST", "/manage/api/rooms/stopped-room/owner-login", "", http.Header{"Origin": {h.server.URL}}, cookie)
	expectStatus(t, res, http.StatusServiceUnavailable, body)
	res, body = h.request(t, "POST", "/manage/api/rooms/nonexistent/owner-login", "", http.Header{"Origin": {h.server.URL}}, cookie)
	expectStatus(t, res, http.StatusNotFound, body)

	// 6. Upstream rejection returns 502 without leaking AdminPass or raw upstream payload.
	upstreamMu.Lock()
	upstreamStatus = http.StatusUnauthorized
	upstreamBody = `{"message":"invalid password ` + secretRoomAdminPass + `"}`
	upstreamMu.Unlock()
	res, body = h.request(t, "POST", "/manage/api/rooms/yahaha/owner-login", "", http.Header{"Origin": {h.server.URL}}, cookie)
	expectStatus(t, res, http.StatusBadGateway, body)
	if strings.Contains(body, secretRoomAdminPass) {
		t.Fatalf("owner-login error leaked AdminPass: %s", body)
	}

	// 7. Public reversible room-ux assets are served cleanly without Owner auth.
	for _, asset := range []struct {
		path string
		ct   string
		sub  string
	}{
		{"/.neko/room-ux.js", "application/javascript", "owner-login"},
		{"/.neko/room-ux.css", "text/css", "data-testid=\"room-bar\""},
	} {
		res, body = h.request(t, "GET", asset.path, "", nil, nil)
		expectStatus(t, res, http.StatusOK, body)
		if !strings.HasPrefix(res.Header.Get("Content-Type"), asset.ct) {
			t.Fatalf("%s Content-Type = %q, want prefix %q", asset.path, res.Header.Get("Content-Type"), asset.ct)
		}
		if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s missing security/cache headers: %v", asset.path, res.Header)
		}
		if !strings.Contains(body, asset.sub) {
			t.Fatalf("%s missing expected content %q", asset.path, asset.sub)
		}
	}
}
