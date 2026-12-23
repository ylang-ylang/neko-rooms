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

		wPrompt := httptest.NewRecorder()
		manager.router.ServeHTTP(wPrompt, httptest.NewRequest(http.MethodGet, "/approval-adapter/v1/prompt", nil))
		if wPrompt.Code != http.StatusNotFound || !strings.Contains(wPrompt.Body.String(), `"NOT_FOUND"`) {
			t.Fatalf("expected JSON 404 for /approval-adapter/v1/prompt when unconfigured, got %d: %s", wPrompt.Code, wPrompt.Body.String())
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

		// Unsigned /approval-adapter/v1/prompt -> 401 JSON.
		wPromptUnsigned := httptest.NewRecorder()
		manager.router.ServeHTTP(wPromptUnsigned, httptest.NewRequest(http.MethodGet, "/approval-adapter/v1/prompt", nil))
		if wPromptUnsigned.Code != http.StatusUnauthorized || !strings.Contains(wPromptUnsigned.Body.String(), `"UNAUTHORIZED"`) {
			t.Fatalf("expected 401 UNAUTHORIZED for unsigned prompt request, got %d: %s", wPromptUnsigned.Code, wPromptUnsigned.Body.String())
		}

		// Properly signed GET /approval-adapter/v1/prompt -> 200 JSON without owner session cookie.
		promptReq := httptest.NewRequest(http.MethodGet, "/approval-adapter/v1/prompt", nil)
		promptID := "msg_server_prompt_test"
		promptTS := strconv.FormatInt(time.Now().UTC().Unix(), 10)
		promptMAC := hmac.New(sha256.New, secretBytes)
		promptMAC.Write([]byte(promptID + "." + promptTS + "."))
		promptReq.Header.Set("webhook-id", promptID)
		promptReq.Header.Set("webhook-timestamp", promptTS)
		promptReq.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(promptMAC.Sum(nil)))

		wPromptSigned := httptest.NewRecorder()
		manager.router.ServeHTTP(wPromptSigned, promptReq)
		if wPromptSigned.Code != http.StatusOK || !strings.Contains(wPromptSigned.Body.String(), `"ok":true`) || !strings.Contains(wPromptSigned.Body.String(), `"updated_at"`) {
			t.Fatalf("expected 200 OK for signed prompt request, got %d: %s", wPromptSigned.Code, wPromptSigned.Body.String())
		}
	})
}

func TestUnifiedRoomPathRoutingAndSilentLegacyCompat(t *testing.T) {
	rooms := agentTestRooms{}
	agentManager, err := agent.NewWithOptions(rooms, agent.Options{
		PublicURL:       "https://neko.cn.csylang.uk/room/",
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

	call := func(method, target, body, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if auth == "admin" {
			req.SetBasicAuth("native-admin", "native-password")
		} else if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if strings.HasSuffix(target, "/api/ws") {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		manager.router.ServeHTTP(w, req)
		return w
	}

	// 1. GET /manage/api/agent/rooms/stable/prompt emits canonical /room/stable/agent/requests.
	wPrompt := call(http.MethodGet, "/manage/api/agent/rooms/stable/prompt", "", "admin")
	if wPrompt.Code != http.StatusOK {
		t.Fatalf("GET prompt failed: %d %s", wPrompt.Code, wPrompt.Body.String())
	}
	var promptResp struct {
		RoomURL    string `json:"room_url"`
		RequestURL string `json:"request_url"`
		Prompt     string `json:"prompt"`
	}
	if err := json.Unmarshal(wPrompt.Body.Bytes(), &promptResp); err != nil {
		t.Fatal(err)
	}
	if promptResp.RoomURL != "https://neko.cn.csylang.uk/room/stable/" ||
		promptResp.RequestURL != "https://neko.cn.csylang.uk/room/stable/agent/requests" ||
		!strings.Contains(promptResp.Prompt, "https://neko.cn.csylang.uk/room/stable/agent/requests") {
		t.Fatalf("unexpected canonical prompt response: %+v", promptResp)
	}

	// 2. Full Agent flow works directly under canonical /room/stable/ (outside Owner auth).
	wCreate := call(http.MethodPost, "/room/stable/agent/requests", `{"label":"bot: canonical"}`, "")
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("POST /room/stable/agent/requests failed: %d %s", wCreate.Code, wCreate.Body.String())
	}
	var created struct {
		RequestID string `json:"request_id"`
		RoomURL   string `json:"room_url"`
		PollURL   string `json:"poll_url"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(wCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	wantReqURL := "https://neko.cn.csylang.uk/room/stable/agent/requests/" + created.RequestID
	if created.RoomURL != "https://neko.cn.csylang.uk/room/stable/" || created.PollURL != wantReqURL {
		t.Fatalf("unexpected canonical create URLs: %+v", created)
	}
	if got := wCreate.Header().Get("X-Agent-Edit-Url"); got != wantReqURL {
		t.Fatalf("X-Agent-Edit-Url = %q, want %q", got, wantReqURL)
	}

	// PATCH pending request under /room/stable/agent/requests/{id}
	if w := call(http.MethodPatch, "/room/stable/agent/requests/"+created.RequestID, `{"label":"bot: patched"}`, "Bearer "+created.PollToken); w.Code != http.StatusOK {
		t.Fatalf("PATCH canonical pending request failed: %d %s", w.Code, w.Body.String())
	}
	// Approve and pick up via GET /room/stable/agent/requests/{id}
	if w := call(http.MethodPost, "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{}`, "admin"); w.Code != http.StatusOK {
		t.Fatalf("approve failed: %d %s", w.Code, w.Body.String())
	}
	wPickup := call(http.MethodGet, "/room/stable/agent/requests/"+created.RequestID, "", "Bearer "+created.PollToken)
	if wPickup.Code != http.StatusOK {
		t.Fatalf("GET canonical pickup failed: %d %s", wPickup.Code, wPickup.Body.String())
	}
	var pickup struct {
		RoomURL string `json:"room_url"`
		CDPURL  string `json:"cdp_url"`
		Token   string `json:"token"`
	}
	if err := json.Unmarshal(wPickup.Body.Bytes(), &pickup); err != nil {
		t.Fatal(err)
	}
	if pickup.RoomURL != "https://neko.cn.csylang.uk/room/stable/" || pickup.CDPURL != "https://neko.cn.csylang.uk/room/stable/" {
		t.Fatalf("pickup URLs not unified: %+v", pickup)
	}

	// GET & PATCH /room/stable/agent/me work with the active key.
	if w := call(http.MethodGet, "/room/stable/agent/me", "", "Bearer "+pickup.Token); w.Code != http.StatusOK || w.Header().Get("X-Agent-Edit-Url") != "https://neko.cn.csylang.uk/room/stable/agent/me" {
		t.Fatalf("GET /room/stable/agent/me failed: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	if w := call(http.MethodPatch, "/room/stable/agent/me", `{"label":"bot: active"}`, "Bearer "+pickup.Token); w.Code != http.StatusOK {
		t.Fatalf("PATCH /room/stable/agent/me failed: %d %s", w.Code, w.Body.String())
	}

	// DELETE pending request under /room/stable/agent/requests/{id} works cleanly.
	wCreate2 := call(http.MethodPost, "/room/stable/agent/requests", `{"label":"bot: temp"}`, "")
	var created2 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(wCreate2.Body.Bytes(), &created2); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodDelete, "/room/stable/agent/requests/"+created2.RequestID, "", "Bearer "+created2.PollToken); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("DELETE canonical pending request failed: %d %s", w.Code, w.Body.String())
	}

	// Canonical /room/stable/json* and /room/stable/devtools/* route to agentHandler (401 Bearer without token, 403 wrong room).
	for _, p := range []string{"/room/stable/json", "/room/stable/json/", "/room/stable/json/version", "/room/stable/devtools/browser/abc", "/room/stable/devtools/page/xyz"} {
		w := call(http.MethodGet, p, "", "")
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("X-Room-Proxy-Path") != "" {
			t.Errorf("canonical Agent CDP %s: status=%d auth=%q proxy=%q", p, w.Code, w.Header().Get("WWW-Authenticate"), w.Header().Get("X-Room-Proxy-Path"))
		}
	}
	if w := call(http.MethodGet, "/room/other/json/version", "", "Bearer "+pickup.Token); w.Code != http.StatusForbidden {
		t.Errorf("canonical wrong-room CDP returned %d, want 403", w.Code)
	}

	// 3. Human viewer & room signaling under /room/stable/ still route normally to proxyHandler (zero collision).
	for _, p := range []string{
		"/room/stable", "/room/stable/", "/room/stable/index.html",
		"/room/stable/assets/app.js", "/room/stable/api/login", "/room/stable/api/ws",
		"/room/stable/json-assets.js",
	} {
		w := call(http.MethodGet, p, "", "")
		if w.Code != http.StatusTeapot || w.Header().Get("X-Room-Proxy-Path") != p {
			t.Errorf("human room route %s did not reach room proxy: status=%d proxy=%q", p, w.Code, w.Header().Get("X-Room-Proxy-Path"))
		}
	}

	// 4. Silent legacy /rooms/{room}/(agent|json|devtools)... still works for existing keys.
	if w := call(http.MethodGet, "/rooms/stable/agent/me", "", "Bearer "+pickup.Token); w.Code != http.StatusOK {
		t.Fatalf("legacy GET /rooms/stable/agent/me failed: %d %s", w.Code, w.Body.String())
	}
	for _, legacyPath := range []string{
		"/rooms/stable/agent/me",
		"/rooms/stable/json",
		"/rooms/stable/json/version",
		"/rooms/stable/devtools/browser/abc",
	} {
		w := call(http.MethodGet, legacyPath, "", "")
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("legacy %s: status=%d auth=%q, want 401 Bearer", legacyPath, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	wLegacyCreate := call(http.MethodPost, "/rooms/stable/agent/requests", `{"label":"bot: legacy"}`, "")
	if wLegacyCreate.Code != http.StatusCreated || !strings.Contains(wLegacyCreate.Body.String(), `"room_url":"https://neko.cn.csylang.uk/room/stable/"`) {
		t.Fatalf("legacy POST /rooms/stable/agent/requests failed: %d %s", wLegacyCreate.Code, wLegacyCreate.Body.String())
	}

	// 5. /rooms/{room}, /rooms/{room}/, /rooms, /rooms/, and non-agent /rooms subpaths return clean 404 Not Found
	// (NO 302 redirect, NO "Room not found!" wait page, never hits room proxy).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/rooms"},
		{http.MethodGet, "/rooms/"},
		{http.MethodGet, "/rooms/ylangs"},
		{http.MethodGet, "/rooms/ylangs/"},
		{http.MethodHead, "/rooms/ylangs"},
		{http.MethodHead, "/rooms/ylangs/"},
		{http.MethodGet, "/rooms/ylangs?wait=1"},
		{http.MethodGet, "/rooms/ylangs/?wait=1"},
		{http.MethodPost, "/rooms/ylangs"},
		{http.MethodPost, "/rooms/ylangs/"},
		{http.MethodGet, "/rooms/ylangs/index.html"},
		{http.MethodGet, "/rooms/ylangs/ws"},
		{http.MethodGet, "/rooms/-invalid"},
		{http.MethodGet, "/rooms/-invalid/"},
	} {
		w := call(tc.method, tc.path, "", "")
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s: status = %d, want 404 Not Found (Location=%q)", tc.method, tc.path, w.Code, w.Header().Get("Location"))
		}
		if w.Header().Get("Location") != "" {
			t.Errorf("%s %s: unexpected redirect Location=%q", tc.method, tc.path, w.Header().Get("Location"))
		}
		if w.Header().Get("X-Room-Proxy-Path") != "" || strings.Contains(w.Body.String(), "Room not found!") {
			t.Errorf("%s %s: unexpectedly hit room proxy or wait HTML: proxy=%q body=%q", tc.method, tc.path, w.Header().Get("X-Room-Proxy-Path"), w.Body.String())
		}
	}

	// 6. When Room PathPrefix is "/rooms", /rooms/{room} still serves human rooms via proxyHandler.
	samePrefixManager := New(api.New(rooms, nil, agentManager), &config.Room{PathPrefix: "/rooms"}, &config.Server{
		Admin: config.Admin{PathPrefix: "/manage", Username: "native-admin", Password: "native-password"},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}), agentManager)
	for _, p := range []string{"/rooms/stable", "/rooms/stable/"} {
		w := httptest.NewRecorder()
		samePrefixManager.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("PathPrefix=/rooms GET %s: status = %d, want 418", p, w.Code)
		}
	}

	// 7. When Room PathPrefix is "/", canonical /{room}/agent/* and /{room}/json* work alongside human /{room}/ UI.
	rootAgentManager, err := agent.NewWithOptions(rooms, agent.Options{
		AdminPathPrefix: "/manage",
		RoomPathPrefix:  "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rootAgentManager.Shutdown()
	rootPrefixManager := New(api.New(rooms, nil, rootAgentManager), &config.Room{PathPrefix: "/"}, &config.Server{
		Admin: config.Admin{PathPrefix: "/manage", Username: "native-admin", Password: "native-password"},
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Room-Proxy-Path", r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}), rootAgentManager)
	wRootReq := httptest.NewRecorder()
	rootPrefixManager.router.ServeHTTP(wRootReq, httptest.NewRequest(http.MethodPost, "https://neko.example/stable/agent/requests", strings.NewReader(`{"label":"root-bot"}`)))
	if wRootReq.Code != http.StatusCreated || !strings.Contains(wRootReq.Body.String(), `"room_url":"https://neko.example/stable/"`) {
		t.Fatalf("PathPrefix=/ POST /stable/agent/requests failed: %d %s", wRootReq.Code, wRootReq.Body.String())
	}
	wRootUI := httptest.NewRecorder()
	rootPrefixManager.router.ServeHTTP(wRootUI, httptest.NewRequest(http.MethodGet, "/stable/", nil))
	if wRootUI.Code != http.StatusTeapot || wRootUI.Header().Get("X-Room-Proxy-Path") != "/stable/" {
		t.Fatalf("PathPrefix=/ GET /stable/ failed: %d %q", wRootUI.Code, wRootUI.Header().Get("X-Room-Proxy-Path"))
	}
}

func TestLongPollAndMetadataOnCanonicalAndLegacyRoutes(t *testing.T) {
	rooms := agentTestRooms{}
	agentManager, err := agent.NewWithOptions(rooms, agent.Options{
		PublicURL:       "https://neko.example.test/room/",
		AdminPathPrefix: "/manage",
		RoomPathPrefix:  "/room/",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer agentManager.Shutdown()

	manager := New(api.New(rooms, nil, agentManager), &config.Room{PathPrefix: "/room"}, &config.Server{
		Admin: config.Admin{PathPrefix: "/manage", Username: "native-admin", Password: "native-password"},
	}, http.NotFoundHandler(), agentManager)

	srv := httptest.NewServer(manager.router)
	defer srv.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	for _, prefix := range []string{"/room/stable", "/rooms/stable"} {
		t.Run(prefix, func(t *testing.T) {
			createResp, err := client.Post(
				srv.URL+prefix+"/agent/requests",
				"application/json",
				strings.NewReader(`{"label":"bot: route-check","metadata":{"source":"test","wake":{"target":"chan"}}}`),
			)
			if err != nil {
				t.Fatal(err)
			}
			var created struct {
				RequestID string `json:"request_id"`
				PollToken string `json:"poll_token"`
			}
			if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
				t.Fatal(err)
			}
			createResp.Body.Close()
			if createResp.StatusCode != http.StatusCreated {
				t.Fatalf("POST %s/agent/requests failed: %d", prefix, createResp.StatusCode)
			}

			type pollResult struct {
				code int
				cc   string
				body string
				err  error
			}
			done := make(chan pollResult, 1)
			go func() {
				req, _ := http.NewRequest(http.MethodGet, srv.URL+prefix+"/agent/requests/"+created.RequestID+"?wait=25", nil)
				req.Header.Set("Authorization", "Bearer "+created.PollToken)
				resp, err := client.Do(req)
				if err != nil {
					done <- pollResult{err: err}
					return
				}
				defer resp.Body.Close()
				var raw map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&raw)
				b, _ := json.Marshal(raw)
				done <- pollResult{code: resp.StatusCode, cc: resp.Header.Get("Cache-Control"), body: string(b)}
			}()

			time.Sleep(25 * time.Millisecond)
			approveReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", strings.NewReader(`{}`))
			approveReq.SetBasicAuth("native-admin", "native-password")
			approveResp, err := client.Do(approveReq)
			if err != nil {
				t.Fatal(err)
			}
			approveResp.Body.Close()
			if approveResp.StatusCode != http.StatusOK {
				t.Fatalf("approve failed: %d", approveResp.StatusCode)
			}

			got := <-done
			if got.err != nil {
				t.Fatalf("long-poll failed: %v", got.err)
			}
			if got.code != http.StatusOK || got.cc != "no-store" || !strings.Contains(got.body, `"status":"approved"`) || !strings.Contains(got.body, `"token":"`) {
				t.Fatalf("unexpected long-poll response on %s: code=%d cc=%q body=%s", prefix, got.code, got.cc, got.body)
			}
		})
	}
}
