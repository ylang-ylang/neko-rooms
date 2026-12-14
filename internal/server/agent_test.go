package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/api"
	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/types"
)

type agentTestRooms struct{ types.RoomManager }

func (agentTestRooms) GetEntryByName(_ context.Context, name string) (*types.RoomEntry, error) {
	if name != "stable" {
		return nil, types.ErrRoomNotFound
	}
	return &types.RoomEntry{Name: name, ID: "aaaaaaaaaaaa", Running: true}, nil
}

func TestAgentManagementUsesNativeAdminAuthButPublicCDPDoesNot(t *testing.T) {
	for _, prefix := range []string{"/manage", "/"} {
		t.Run(prefix, func(t *testing.T) {
			rooms := agentTestRooms{}
			agentManager, err := agent.New(rooms, "http://cdp.example.test/rooms/", prefix)
			if err != nil {
				t.Fatal(err)
			}
			defer agentManager.Shutdown()
			manager := New(api.New(rooms, nil, agentManager), &config.Room{}, &config.Server{
				Admin: config.Admin{PathPrefix: prefix, Username: "native-admin", Password: "native-password"},
			}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusTeapot)
			}), agentManager)
			agentAPIRoot := strings.TrimSuffix(prefix, "/") + "/api/agent"
			apiBase := agentAPIRoot + "/rooms/stable"
			keysAPI := apiBase + "/keys"
			call := func(method, path, body, auth string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				if auth == "admin" {
					r.SetBasicAuth("native-admin", "native-password")
				} else if auth != "" {
					r.Header.Set("Authorization", auth)
				}
				w := httptest.NewRecorder()
				manager.router.ServeHTTP(w, r)
				return w
			}
			for _, check := range []struct{ method, path string }{
				{"GET", agentAPIRoot + "/requests"},
				{"GET", agentAPIRoot + "/keys"},
				{"GET", apiBase + "/prompt"},
				{"GET", apiBase + "/requests"},
				{"POST", apiBase + "/requests/unknown/approve"},
				{"POST", apiBase + "/requests/unknown/deny"},
				{"GET", keysAPI},
				{"PATCH", keysAPI + "/unknown"},
				{"DELETE", keysAPI + "/unknown"},
			} {
				w := call(check.method, check.path, `{}`, "")
				if w.Code != 401 || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Basic") {
					t.Fatalf("unprotected management %s %s: %d", check.method, check.path, w.Code)
				}
			}
			// Legacy POST .../keys endpoint is removed (405 Method Not Allowed when authenticated).
			if w := call("POST", keysAPI, `{}`, "admin"); w.Code != http.StatusMethodNotAllowed {
				t.Fatalf("legacy POST keys should be removed, got %d", w.Code)
			}
			// Public Device Approval initiation does NOT require native admin auth.
			created := call("POST", "/rooms/stable/agent/requests", `{"label":"agent"}`, "")
			if created.Code != 201 {
				t.Fatalf("public agent request failed: %d %s", created.Code, created.Body.String())
			}
			var pending struct {
				RequestID   string `json:"request_id"`
				ApprovalURL string `json:"approval_url"`
				PollToken   string `json:"poll_token"`
			}
			if err := json.Unmarshal(created.Body.Bytes(), &pending); err != nil {
				t.Fatal(err)
			}
			wantApprovalURL := "http://cdp.example.test" + strings.TrimSuffix(prefix, "/") + "/?agent=stable"
			if pending.ApprovalURL != wantApprovalURL {
				t.Fatalf("unexpected approval_url: got %q, want %q", pending.ApprovalURL, wantApprovalURL)
			}
			// Global requests endpoint works with native admin auth.
			if w := call("GET", agentAPIRoot+"/requests", "", "admin"); w.Code != 200 || !strings.Contains(w.Body.String(), pending.RequestID) {
				t.Fatalf("native admin could not list global pending requests: %d %s", w.Code, w.Body.String())
			}
			// Owner approves via native admin auth.
			approved := call("POST", apiBase+"/requests/"+pending.RequestID+"/approve", `{}`, "admin")
			if approved.Code != 200 {
				t.Fatalf("native admin could not approve: %d %s", approved.Code, approved.Body.String())
			}
			var keyMeta struct {
				KeyID string `json:"key_id"`
			}
			if err := json.Unmarshal(approved.Body.Bytes(), &keyMeta); err != nil {
				t.Fatal(err)
			}
			// Agent polls with poll_token (no native admin auth) to retrieve ephemeral Bearer token.
			polled := call("GET", "/rooms/stable/agent/requests/"+pending.RequestID, "", "Bearer "+pending.PollToken)
			if polled.Code != 200 {
				t.Fatalf("public agent poll failed: %d %s", polled.Code, polled.Body.String())
			}
			var pickup struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(polled.Body.Bytes(), &pickup); err != nil {
				t.Fatal(err)
			}
			if w := call("GET", keysAPI, "", "Bearer "+pickup.Token); w.Code != 401 {
				t.Fatal("temporary key bypassed native admin authentication")
			}
			if w := call("GET", agentAPIRoot+"/requests", "", "Bearer "+pickup.Token); w.Code != 401 {
				t.Fatal("temporary key bypassed native admin authentication on global requests")
			}
			if w := call("GET", agentAPIRoot+"/keys", "", "Bearer "+pickup.Token); w.Code != 401 {
				t.Fatal("temporary key bypassed native admin authentication on global keys")
			}
			if w := call("GET", agentAPIRoot+"/keys", "", "admin"); w.Code != 200 || !strings.Contains(w.Body.String(), keyMeta.KeyID) {
				t.Fatalf("native admin could not list global keys: %d %s", w.Code, w.Body.String())
			}
			if w := call("PATCH", keysAPI+"/"+keyMeta.KeyID, `{"ttl_seconds":604800,"sliding":true}`, "Bearer "+pickup.Token); w.Code != 401 {
				t.Fatal("temporary key bypassed native admin authentication on PATCH")
			}
			if w := call("PATCH", keysAPI+"/"+keyMeta.KeyID, `{"ttl_seconds":604800,"sliding":true}`, "admin"); w.Code != 200 {
				t.Fatalf("native admin could not PATCH key: %d %s", w.Code, w.Body.String())
			}
			if w := call("GET", "/rooms/stable/json/version", "", "admin"); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("public CDP used Basic/native auth or fallback: %d", w.Code)
			}
			if w := call("GET", "/rooms/other/json/version", "", "Bearer "+pickup.Token); w.Code != 403 {
				t.Fatalf("public CDP did not use key's room identity: %d", w.Code)
			}
			if w := call("GET", "/legacy-room", "", ""); w.Code != http.StatusTeapot {
				t.Fatal("original room proxy fallback changed")
			}
			if w := call("DELETE", keysAPI+"/"+keyMeta.KeyID, "", "admin"); w.Code != 204 {
				t.Fatalf("native admin could not revoke: %d", w.Code)
			}
		})
	}
}

func TestAgentRoutesPreserveRoomUIAndSignalingFallback(t *testing.T) {
	for _, prefix := range []string{"/manage", "/"} {
		t.Run(prefix, func(t *testing.T) {
			rooms := agentTestRooms{}
			agentManager, err := agent.New(rooms, "")
			if err != nil {
				t.Fatal(err)
			}
			defer agentManager.Shutdown()
			manager := New(api.New(rooms, nil, agentManager), &config.Room{}, &config.Server{
				Admin: config.Admin{PathPrefix: prefix, Username: "native-admin", Password: "native-password"},
			}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Room-Proxy-Path", r.URL.Path)
				w.WriteHeader(http.StatusTeapot)
			}), agentManager)

			// Both a /rooms room prefix and a room named "rooms" under the
			// default prefix must keep their UI assets and signaling routes.
			for _, path := range []string{
				"/rooms", "/rooms/", "/rooms/index.html", "/rooms/ws",
				"/rooms/stable", "/rooms/stable/", "/rooms/stable/index.html",
				"/rooms/stable/ws", "/rooms/stable/json-assets.js",
			} {
				r := httptest.NewRequest("GET", path, nil)
				if strings.HasSuffix(path, "/ws") {
					r.Header.Set("Connection", "Upgrade")
					r.Header.Set("Upgrade", "websocket")
				}
				w := httptest.NewRecorder()
				manager.router.ServeHTTP(w, r)
				if w.Code != http.StatusTeapot || w.Header().Get("X-Room-Proxy-Path") != path {
					t.Errorf("room UI/signaling %s did not reach the unchanged proxy: HTTP %d", path, w.Code)
				}
			}

			for _, path := range []string{
				"/rooms/stable/json", "/rooms/stable/json/", "/rooms/stable/json/version",
				"/rooms/stable/devtools/browser/existing", "/rooms/stable/devtools/page/existing",
				"/rooms/stable/agent/me",
			} {
				w := httptest.NewRecorder()
				manager.router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
				if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("X-Room-Proxy-Path") != "" {
					t.Errorf("CDP/Agent %s bypassed temporary Bearer authentication: HTTP %d", path, w.Code)
				}
			}
		})
	}
}

func TestPublicCDPDoesNotCallNativeProxyAuthentication(t *testing.T) {
	var authCalls atomic.Int64
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCalls.Add(1)
		w.WriteHeader(401)
		w.Write([]byte("<html>native login</html>"))
	}))
	defer auth.Close()
	rooms := agentTestRooms{}
	agentManager, err := agent.New(rooms, "")
	if err != nil {
		t.Fatal(err)
	}
	defer agentManager.Shutdown()
	manager := New(api.New(rooms, nil, agentManager), &config.Room{}, &config.Server{
		Admin: config.Admin{PathPrefix: "/manage", ProxyAuth: auth.URL},
	}, http.NotFoundHandler(), agentManager)
	for _, path := range []string{"/rooms/stable/json/version", "/rooms/stable/devtools/browser/existing", "/rooms/stable/agent/requests/missing", "/rooms/stable/agent/me"} {
		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 401 || strings.Contains(w.Body.String(), "<html>") {
			t.Fatalf("agent got native login HTML: %d %s", w.Code, w.Body.String())
		}
	}
	wReq := httptest.NewRecorder()
	manager.router.ServeHTTP(wReq, httptest.NewRequest("POST", "/rooms/stable/agent/requests", strings.NewReader(`{}`)))
	if wReq.Code != 201 {
		t.Fatalf("public agent request failed with proxy auth configured: %d %s", wReq.Code, wReq.Body.String())
	}
	if authCalls.Load() != 0 {
		t.Fatal("public CDP or Device Approval invoked native proxy auth")
	}
	w := httptest.NewRecorder()
	manager.router.ServeHTTP(w, httptest.NewRequest("GET", "/manage/api/agent/rooms/stable/keys", nil))
	if w.Code != 401 || authCalls.Load() != 1 {
		t.Fatal("management no longer uses native proxy auth")
	}
}

func TestAgentMeAndPendingEditWithdrawRoutingAndCORS(t *testing.T) {
	rooms := agentTestRooms{}
	agentManager, err := agent.New(rooms, "https://neko.example.test/rooms/", "/manage")
	if err != nil {
		t.Fatal(err)
	}
	defer agentManager.Shutdown()
	manager := New(api.New(rooms, nil, agentManager), &config.Room{}, &config.Server{
		CORS:  true,
		Admin: config.Admin{PathPrefix: "/manage", Username: "native-admin", Password: "native-password"},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}), agentManager)

	call := func(method, path, body, auth string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth == "admin" {
			r.SetBasicAuth("native-admin", "native-password")
		} else if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, r)
		return w
	}

	// CORS preflight allows PATCH on /rooms/stable/agent/me
	preflight := call("OPTIONS", "/rooms/stable/agent/me", "", "", map[string]string{
		"Origin":                        "https://client.example.test",
		"Access-Control-Request-Method": "PATCH",
	})
	if preflight.Code != http.StatusOK && preflight.Code != http.StatusNoContent {
		t.Fatalf("CORS preflight failed: %d", preflight.Code)
	}
	if !strings.Contains(preflight.Header().Get("Access-Control-Allow-Methods"), "PATCH") {
		t.Fatalf("CORS did not allow PATCH: %q", preflight.Header().Get("Access-Control-Allow-Methods"))
	}

	// Create pending request, PATCH it, approve it, pick up key, GET & PATCH /agent/me with CORS Origin header
	created := call("POST", "/rooms/stable/agent/requests", `{"label":"bot-a"}`, "", map[string]string{
		"Origin": "https://client.example.test",
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("POST request failed: %d %s", created.Code, created.Body.String())
	}
	expose := created.Header().Get("Access-Control-Expose-Headers")
	for _, hdr := range []string{
		"X-Agent-Identity-Kind",
		"X-Agent-Id",
		"X-Agent-Scope",
		"X-Agent-Label",
		"X-Agent-Edit-Url",
		"X-Agent-Notice",
		"X-Neko-Agent-Identity-Kind",
		"X-Neko-Agent-Id",
		"X-Neko-Agent-Room",
		"X-Neko-Agent-Label",
		"X-Neko-Agent-Edit-Url",
		"X-Neko-Agent-Notice",
	} {
		if !strings.Contains(strings.ToLower(expose), strings.ToLower(hdr)) {
			t.Fatalf("CORS Access-Control-Expose-Headers missing %q: %q", hdr, expose)
		}
	}
	if created.Header().Get("X-Agent-Scope") != "stable" || created.Header().Get("X-Neko-Agent-Room") != "stable" {
		t.Fatalf("POST request missing scope/room headers: X-Agent-Scope=%q X-Neko-Agent-Room=%q", created.Header().Get("X-Agent-Scope"), created.Header().Get("X-Neko-Agent-Room"))
	}
	var pending struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &pending); err != nil {
		t.Fatal(err)
	}
	patchedReq := call("PATCH", "/rooms/stable/agent/requests/"+pending.RequestID, `{"label":"bot-b"}`, "Bearer "+pending.PollToken, nil)
	if patchedReq.Code != http.StatusOK || patchedReq.Header().Get("X-Neko-Agent-Label") != "bot-b" || patchedReq.Header().Get("X-Agent-Label") != "bot-b" || patchedReq.Header().Get("X-Agent-Scope") != "stable" {
		t.Fatalf("PATCH pending request failed: %d label=%q unified=%q scope=%q body=%s", patchedReq.Code, patchedReq.Header().Get("X-Neko-Agent-Label"), patchedReq.Header().Get("X-Agent-Label"), patchedReq.Header().Get("X-Agent-Scope"), patchedReq.Body.String())
	}
	if w := call("POST", "/manage/api/agent/rooms/stable/requests/"+pending.RequestID+"/approve", `{}`, "admin", nil); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d %s", w.Code, w.Body.String())
	}
	polled := call("GET", "/rooms/stable/agent/requests/"+pending.RequestID, "", "Bearer "+pending.PollToken, nil)
	var pickup struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(polled.Body.Bytes(), &pickup); err != nil {
		t.Fatal(err)
	}

	meGet := call("GET", "/rooms/stable/agent/me", "", "Bearer "+pickup.Token, nil)
	if meGet.Code != http.StatusOK ||
		meGet.Header().Get("X-Neko-Agent-Label") != "bot-b" ||
		meGet.Header().Get("X-Agent-Label") != "bot-b" ||
		meGet.Header().Get("X-Agent-Scope") != "stable" ||
		meGet.Header().Get("X-Neko-Agent-Edit-Url") != "https://neko.example.test/rooms/stable/agent/me" ||
		meGet.Header().Get("X-Agent-Edit-Url") != "https://neko.example.test/rooms/stable/agent/me" {
		t.Fatalf("GET /agent/me failed: %d headers=%v body=%s", meGet.Code, meGet.Header(), meGet.Body.String())
	}
	mePatch := call("PATCH", "/rooms/stable/agent/me", `{"label":"bot-c: final"}`, "Bearer "+pickup.Token, nil)
	if mePatch.Code != http.StatusOK || mePatch.Header().Get("X-Neko-Agent-Label") != "bot-c: final" || mePatch.Header().Get("X-Agent-Label") != "bot-c: final" {
		t.Fatalf("PATCH /agent/me failed: %d headers=%v body=%s", mePatch.Code, mePatch.Header(), mePatch.Body.String())
	}

	// Withdraw another pending request via DELETE (terminal state omits edit URL headers)
	created2 := call("POST", "/rooms/stable/agent/requests", `{"label":"temp-bot"}`, "", nil)
	var pending2 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(created2.Body.Bytes(), &pending2); err != nil {
		t.Fatal(err)
	}
	deleted := call("DELETE", "/rooms/stable/agent/requests/"+pending2.RequestID, "", "Bearer "+pending2.PollToken, nil)
	if deleted.Code != http.StatusOK || !strings.Contains(deleted.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("DELETE pending request failed: %d %s", deleted.Code, deleted.Body.String())
	}
	if _, hasLegacy := deleted.Header()["X-Neko-Agent-Edit-Url"]; hasLegacy {
		t.Fatalf("DELETE cancelled request should omit X-Neko-Agent-Edit-Url, got %v", deleted.Header()["X-Neko-Agent-Edit-Url"])
	}
	if _, hasUnified := deleted.Header()["X-Agent-Edit-Url"]; hasUnified {
		t.Fatalf("DELETE cancelled request should omit X-Agent-Edit-Url, got %v", deleted.Header()["X-Agent-Edit-Url"])
	}
	if deleted.Header().Get("X-Agent-Scope") != "stable" || deleted.Header().Get("X-Agent-Id") != pending2.RequestID {
		t.Fatalf("DELETE cancelled request missing unified headers: %v", deleted.Header())
	}
}

func TestApprovalAdapterRoutingAndAuthIsolation(t *testing.T) {
	t.Run("unconfigured adapter fails closed with 404 JSON and never hits proxy or owner auth", func(t *testing.T) {
		var authCalls atomic.Int64
		proxyAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer proxyAuth.Close()

		rooms := agentTestRooms{}
		agentManager, err := agent.New(rooms, "https://neko.example.test/rooms/", "/manage")
		if err != nil {
			t.Fatal(err)
		}
		defer agentManager.Shutdown()

		manager := New(api.New(rooms, nil, agentManager), &config.Room{}, &config.Server{
			Admin: config.Admin{PathPrefix: "/manage", ProxyAuth: proxyAuth.URL},
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		}), agentManager)

		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/approval-adapter/v1/requests?status=pending", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("expected 404 when unconfigured, got %d: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Header().Get("Content-Type"), "application/json") || !strings.Contains(w.Body.String(), `"NOT_FOUND"`) {
			t.Fatalf("expected JSON NOT_FOUND from manager (not proxy), got ct=%q body=%s", w.Header().Get("Content-Type"), w.Body.String())
		}
		if authCalls.Load() != 0 {
			t.Fatal("approval adapter route must not invoke native proxy auth")
		}
	})

	t.Run("configured adapter verifies HMAC outside owner auth", func(t *testing.T) {
		secretBytes := []byte("server-route-test-secret-32bytes")
		secret := "whsec_" + base64.StdEncoding.EncodeToString(secretBytes)
		rooms := agentTestRooms{}
		agentManager, err := agent.NewWithOptions(rooms, agent.Options{
			PublicURL:            "https://neko.example.test/rooms/",
			AdminPathPrefix:      "/manage",
			ApprovalHubURL:       "https://hub.example.test",
			ApprovalHubServiceID: "neko",
			ApprovalHubSecret:    secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer agentManager.Shutdown()

		manager := New(api.New(rooms, nil, agentManager), &config.Room{}, &config.Server{
			Admin: config.Admin{PathPrefix: "/manage", AuthMode: "form", Username: "native-admin", Password: "native-password"},
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTeapot)
		}), agentManager)

		// Unsigned request -> 401 JSON (never redirects to /manage/auth/login or hits proxy 418).
		wUnsigned := httptest.NewRecorder()
		manager.router.ServeHTTP(wUnsigned, httptest.NewRequest(http.MethodGet, "/approval-adapter/v1/requests?status=pending", nil))
		if wUnsigned.Code != http.StatusUnauthorized || !strings.Contains(wUnsigned.Body.String(), `"UNAUTHORIZED"`) {
			t.Fatalf("expected 401 UNAUTHORIZED for unsigned request, got %d: %s", wUnsigned.Code, wUnsigned.Body.String())
		}

		// Properly signed GET -> 200 JSON without any owner session cookie.
		req := httptest.NewRequest(http.MethodGet, "/approval-adapter/v1/requests?status=pending", nil)
		id := "msg_server_test"
		ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
		mac := hmac.New(sha256.New, secretBytes)
		mac.Write([]byte(id + "." + ts + "."))
		req.Header.Set("webhook-id", id)
		req.Header.Set("webhook-timestamp", ts)
		req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))

		wSigned := httptest.NewRecorder()
		manager.router.ServeHTTP(wSigned, req)
		if wSigned.Code != http.StatusOK || !strings.Contains(wSigned.Body.String(), `"requests":[]`) {
			t.Fatalf("expected 200 OK for signed request, got %d: %s", wSigned.Code, wSigned.Body.String())
		}
	})
}

func TestRoomsRootRedirectsToHumanViewerWhenRoomPathPrefixDistinct(t *testing.T) {
	rooms := agentTestRooms{}
	agentManager, err := agent.NewWithOptions(rooms, agent.Options{
		PublicURL:       "https://neko.cn.csylang.uk/rooms/",
		AdminPathPrefix: "/manage",
		RoomPathPrefix:  "/room/",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer agentManager.Shutdown()

	manager := New(api.New(rooms, nil, agentManager), &config.Room{PathPrefix: "/room"}, &config.Server{
		Admin: config.Admin{PathPrefix: "/manage", Username: "native-admin", Password: "native-password"},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Room-Proxy-Path", r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}), agentManager)

	// GET and HEAD on /rooms/{room} and /rooms/{room}/ redirect cleanly to /room/{room}/ without query forwarding.
	for _, tc := range []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/rooms/ylangs", "/room/ylangs/"},
		{http.MethodGet, "/rooms/ylangs/", "/room/ylangs/"},
		{http.MethodHead, "/rooms/ylangs", "/room/ylangs/"},
		{http.MethodHead, "/rooms/ylangs/", "/room/ylangs/"},
		{http.MethodGet, "/rooms/ylangs?wait=1&foo=bar", "/room/ylangs/"},
		{http.MethodGet, "/rooms/my.room-1/", "/room/my.room-1/"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Cookie", "neko_admin_session=secret")
		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, req)
		if w.Code != http.StatusFound {
			t.Errorf("%s %s: status = %d, want 302", tc.method, tc.path, w.Code)
			continue
		}
		if got := w.Header().Get("Location"); got != tc.want {
			t.Errorf("%s %s: Location = %q, want %q", tc.method, tc.path, got, tc.want)
		}
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s %s: Cache-Control = %q, want no-store", tc.method, tc.path, got)
		}
		if w.Header().Get("X-Room-Proxy-Path") != "" {
			t.Errorf("%s %s: unexpectedly hit proxy handler", tc.method, tc.path)
		}
		if w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s %s: leaked cookie/secret in redirect response", tc.method, tc.path)
		}
	}

	// Non-GET/HEAD, invalid room names, and non-root subpaths do NOT redirect.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/rooms/ylangs"},
		{http.MethodPost, "/rooms/ylangs/"},
		{http.MethodGet, "/rooms/-invalid"},
		{http.MethodGet, "/rooms/-invalid/"},
		{http.MethodGet, "/rooms/.invalid"},
		{http.MethodGet, "/rooms/ylangs/index.html"},
		{http.MethodGet, "/rooms/ylangs/ws"},
	} {
		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("%s %s: status = %d, want 418 proxy fallback", tc.method, tc.path, w.Code)
		}
	}

	// Agent & CDP routes under /rooms/{room}/ remain completely unaffected.
	wCreate := httptest.NewRecorder()
	manager.router.ServeHTTP(wCreate, httptest.NewRequest(http.MethodPost, "/rooms/stable/agent/requests", strings.NewReader(`{"label":"bot"}`)))
	if wCreate.Code != http.StatusCreated || !strings.Contains(wCreate.Body.String(), `"room_url":"https://neko.cn.csylang.uk/room/stable/"`) {
		t.Fatalf("POST /rooms/stable/agent/requests affected by redirect: %d %s", wCreate.Code, wCreate.Body.String())
	}
	for _, agentPath := range []string{
		"/rooms/stable/agent/me",
		"/rooms/stable/json/version",
		"/rooms/stable/devtools/browser/abc",
	} {
		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, agentPath, nil))
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("GET %s affected by redirect: status=%d auth=%q", agentPath, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}

	// When Room PathPrefix is "/rooms", never redirect (prevent redirect loop).
	samePrefixManager := New(api.New(rooms, nil, agentManager), &config.Room{PathPrefix: "/rooms"}, &config.Server{
		Admin: config.Admin{PathPrefix: "/manage", Username: "native-admin", Password: "native-password"},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}), agentManager)
	for _, p := range []string{"/rooms/stable", "/rooms/stable/"} {
		w := httptest.NewRecorder()
		samePrefixManager.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("PathPrefix=/rooms GET %s: status = %d, want 418 (no redirect loop)", p, w.Code)
		}
	}
}
