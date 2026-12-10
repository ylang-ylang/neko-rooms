package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
			} {
				w := httptest.NewRecorder()
				manager.router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
				if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" || w.Header().Get("X-Room-Proxy-Path") != "" {
					t.Errorf("CDP %s bypassed temporary Bearer authentication: HTTP %d", path, w.Code)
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
	for _, path := range []string{"/rooms/stable/json/version", "/rooms/stable/devtools/browser/existing", "/rooms/stable/agent/requests/missing"} {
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
