package agent

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/m1k1o/neko-rooms/internal/types"
)

type recordedCDPRequest struct {
	Method        string
	Host          string
	Path          string
	RawQuery      string
	Authorization string
	Cookie        string
}

func TestCDPJsonNewPutAndQueryAndFrontendRewrite(t *testing.T) {
	seen := make(chan recordedCDPRequest, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- recordedCDPRequest{
			Method:        r.Method,
			Host:          r.Host,
			Path:          r.URL.Path,
			RawQuery:      r.URL.RawQuery,
			Authorization: r.Header.Get("Authorization"),
			Cookie:        r.Header.Get("Cookie"),
		}
		if r.URL.Path == "/json/new" {
			if r.Method != http.MethodPut {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusMethodNotAllowed)
				_, _ = io.WriteString(w, "Using unsafe HTTP verb GET to invoke /json/new. This action supports only PUT verb.")
				return
			}
			targetURL := "about:blank"
			if r.URL.RawQuery != "" {
				if decoded, err := url.QueryUnescape(r.URL.RawQuery); err == nil && decoded != "" {
					targetURL = decoded
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id":                   "NEW_TAB_01",
				"type":                 "page",
				"title":                "",
				"url":                  targetURL,
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/NEW_TAB_01",
				"devtoolsFrontendUrl":  "/devtools/inspector.html?ws=127.0.0.1:9222/devtools/page/NEW_TAB_01",
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)

	h := newHarness(t, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": {server: upstream}})
	key := h.issue(t, "stable", `{"label":"tinker: browser-test"}`)
	wantMeURL := h.server.URL + "/rooms/stable/agent/me"
	serverHost := strings.TrimPrefix(h.server.URL, "http://")

	// 1. PUT /rooms/stable/json/new (no query)
	res, body := h.doRequest(t, http.MethodPut, "/rooms/stable/json/new", "", key.Key, http.StatusOK)
	assertIdentityHeaders(t, res.Header, "active_key", key.KeyID, "stable", "tinker: browser-test", wantMeURL)
	if got := res.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("PUT /json/new Content-Type = %q, want application/json", got)
	}
	var target map[string]any
	if err := json.Unmarshal(body, &target); err != nil {
		t.Fatal(err)
	}
	wantWS := "ws://" + serverHost + "/rooms/stable/devtools/page/NEW_TAB_01"
	wantFrontend := "/devtools/inspector.html?ws=" + serverHost + "/rooms/stable/devtools/page/NEW_TAB_01"
	if target["id"] != "NEW_TAB_01" || target["url"] != "about:blank" ||
		target["webSocketDebuggerUrl"] != wantWS || target["devtoolsFrontendUrl"] != wantFrontend {
		t.Fatalf("unexpected PUT /json/new payload: %s", body)
	}
	req1 := <-seen
	if req1.Method != http.MethodPut || req1.Path != "/json/new" || req1.RawQuery != "" ||
		req1.Host != "127.0.0.1:9222" || req1.Authorization != "" || req1.Cookie != "" {
		t.Fatalf("unexpected upstream request for PUT /json/new: %+v", req1)
	}

	// 2. PUT /rooms/stable/json/new?https%3A%2F%2Fexample.com (forwards RawQuery verbatim & rewrites URLs)
	res2, body2 := h.doRequest(t, http.MethodPut, "/rooms/stable/json/new?https%3A%2F%2Fexample.com", "", key.Key, http.StatusOK)
	assertIdentityHeaders(t, res2.Header, "active_key", key.KeyID, "stable", "tinker: browser-test", wantMeURL)
	var target2 map[string]any
	if err := json.Unmarshal(body2, &target2); err != nil {
		t.Fatal(err)
	}
	if target2["url"] != "https://example.com" || target2["webSocketDebuggerUrl"] != wantWS || target2["devtoolsFrontendUrl"] != wantFrontend {
		t.Fatalf("unexpected PUT /json/new?url payload: %s", body2)
	}
	req2 := <-seen
	if req2.Method != http.MethodPut || req2.Path != "/json/new" || req2.RawQuery != "https%3A%2F%2Fexample.com" {
		t.Fatalf("RawQuery not preserved on PUT /json/new: %+v", req2)
	}

	// 3. GET /rooms/stable/json/new when Chromium 155 returns 405 plain text -> forwards 405 cleanly (not 502)
	res3, body3 := h.doRequest(t, http.MethodGet, "/rooms/stable/json/new", "", key.Key, http.StatusMethodNotAllowed)
	assertIdentityHeaders(t, res3.Header, "active_key", key.KeyID, "stable", "tinker: browser-test", wantMeURL)
	if got := res3.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("GET /json/new 405 Content-Type = %q, want text/plain", got)
	}
	if got := res3.Header.Get("Allow"); got != http.MethodPut {
		t.Fatalf("GET /json/new 405 Allow = %q, want PUT", got)
	}
	if !strings.Contains(string(body3), "This action supports only PUT verb.") {
		t.Fatalf("GET /json/new 405 body did not preserve Chromium error: %q", string(body3))
	}
	req3 := <-seen
	if req3.Method != http.MethodGet || req3.Path != "/json/new" {
		t.Fatalf("unexpected upstream request for GET /json/new: %+v", req3)
	}
}

func TestCDPPlainTextActionsAnd4xxErrors(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/activate/TAB1":
			// Chromium Send200 uses text/html MIME even for plain-text body; proxy must still
			// forward safe plain text as text/plain; charset=utf-8 with nosniff.
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "Target activated")
		case "/json/close/TAB1":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "Target is closing")
		case "/json/activate/missing":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "No such target id: missing")
		case "/json/close/html-leak":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<html><body>internal-login-page</body></html>")
		case "/json/activate/html-200":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "<html><body>login-form</body></html>")
		case "/json/new":
			// Malformed JSON on a JSON-only endpoint must still fail with 502.
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "not valid json")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	h := newHarness(t, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": {server: upstream}})
	key := h.issue(t, "stable", `{"label":"tinker: tabs"}`)
	wantMeURL := h.server.URL + "/rooms/stable/agent/me"

	// 200 plain text on /json/activate/<id>
	resAct, bodyAct := h.doRequest(t, http.MethodGet, "/rooms/stable/json/activate/TAB1", "", key.Key, http.StatusOK)
	assertIdentityHeaders(t, resAct.Header, "active_key", key.KeyID, "stable", "tinker: tabs", wantMeURL)
	if ct := resAct.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("/json/activate Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if nosniff := resAct.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("/json/activate X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if string(bodyAct) != "Target activated" {
		t.Fatalf("/json/activate body = %q, want %q", string(bodyAct), "Target activated")
	}

	// 200 plain text on /json/close/<id>
	resClose, bodyClose := h.doRequest(t, http.MethodGet, "/rooms/stable/json/close/TAB1", "", key.Key, http.StatusOK)
	assertIdentityHeaders(t, resClose.Header, "active_key", key.KeyID, "stable", "tinker: tabs", wantMeURL)
	if ct := resClose.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("/json/close Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if string(bodyClose) != "Target is closing" {
		t.Fatalf("/json/close body = %q, want %q", string(bodyClose), "Target is closing")
	}

	// 404 plain text for unknown target ID is forwarded cleanly (not 502)
	res404, body404 := h.doRequest(t, http.MethodGet, "/rooms/stable/json/activate/missing", "", key.Key, http.StatusNotFound)
	assertIdentityHeaders(t, res404.Header, "active_key", key.KeyID, "stable", "tinker: tabs", wantMeURL)
	if ct := res404.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("/json/activate/missing Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if string(body404) != "No such target id: missing" {
		t.Fatalf("/json/activate/missing body = %q", string(body404))
	}

	// HTML on 404 or 200 action endpoint is never leaked -> 502
	_, bodyLeak404 := h.doRequest(t, http.MethodGet, "/rooms/stable/json/close/html-leak", "", key.Key, http.StatusBadGateway)
	if strings.Contains(string(bodyLeak404), "<html>") || strings.Contains(string(bodyLeak404), "internal-login-page") {
		t.Fatalf("HTML leaked on 404: %s", bodyLeak404)
	}
	_, bodyLeak200 := h.doRequest(t, http.MethodGet, "/rooms/stable/json/activate/html-200", "", key.Key, http.StatusBadGateway)
	if strings.Contains(string(bodyLeak200), "<html>") || strings.Contains(string(bodyLeak200), "login-form") {
		t.Fatalf("HTML leaked on 200: %s", bodyLeak200)
	}

	// Non-JSON 200 on JSON-only /json/new still fails with 502
	h.doRequest(t, http.MethodPut, "/rooms/stable/json/new", "", key.Key, http.StatusBadGateway)
}

func TestCDPDisallowedMethodsReturn405WithoutReachingUpstream(t *testing.T) {
	f := newFakeChromium(t, "original")
	h := newHarness(t, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	key := h.issue(t, "stable", `{}`)

	cases := []struct {
		method    string
		path      string
		wantAllow string
	}{
		{http.MethodPost, "/rooms/stable/json/new", "GET, PUT"},
		{http.MethodDelete, "/rooms/stable/json/new", "GET, PUT"},
		{http.MethodPut, "/rooms/stable/json/version", "GET"},
		{http.MethodPut, "/rooms/stable/json/list", "GET"},
		{http.MethodDelete, "/rooms/stable/json", "GET"},
		{http.MethodPost, "/rooms/stable/json/version", "GET"},
	}
	for _, tc := range cases {
		res, _ := h.doRequest(t, tc.method, tc.path, "", key.Key, http.StatusMethodNotAllowed)
		if got := res.Header.Get("Allow"); got != tc.wantAllow {
			t.Fatalf("%s %s: Allow = %q, want %q", tc.method, tc.path, got, tc.wantAllow)
		}
	}
	if len(f.seen) != 0 {
		t.Fatalf("disallowed methods reached upstream Chromium: %d requests", len(f.seen))
	}
}

func TestRewriteDevToolsFrontendURL(t *testing.T) {
	httpsPublic, err := url.Parse("https://neko.example.test/rooms/ylangs/")
	if err != nil {
		t.Fatal(err)
	}
	httpPublic, err := url.Parse("http://192.168.1.10:22222/rooms/work/")
	if err != nil {
		t.Fatal(err)
	}

	doc := map[string]any{
		"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/PAGE1",
		"devtoolsFrontendUrl":  "/devtools/inspector.html?ws=127.0.0.1:9222/devtools/page/PAGE1&experiments=true",
	}
	if err := rewriteDebuggerURLs(doc, httpsPublic); err != nil {
		t.Fatal(err)
	}
	if doc["webSocketDebuggerUrl"] != "wss://neko.example.test/rooms/ylangs/devtools/page/PAGE1" {
		t.Fatalf("unexpected webSocketDebuggerUrl: %v", doc["webSocketDebuggerUrl"])
	}
	if doc["devtoolsFrontendUrl"] != "/devtools/inspector.html?wss=neko.example.test/rooms/ylangs/devtools/page/PAGE1&experiments=true" {
		t.Fatalf("unexpected devtoolsFrontendUrl: %v", doc["devtoolsFrontendUrl"])
	}

	extDoc := map[string]any{
		"devtoolsFrontendUrl": "https://chrome-devtools-frontend.appspot.com/serve_rev/@abc/inspector.html?ws=127.0.0.1:9222/devtools/page/PAGE2",
	}
	if err := rewriteDebuggerURLs(extDoc, httpPublic); err != nil {
		t.Fatal(err)
	}
	if extDoc["devtoolsFrontendUrl"] != "https://chrome-devtools-frontend.appspot.com/serve_rev/@abc/inspector.html?ws=192.168.1.10:22222/rooms/work/devtools/page/PAGE2" {
		t.Fatalf("unexpected external devtoolsFrontendUrl: %v", extDoc["devtoolsFrontendUrl"])
	}

	badDoc := map[string]any{
		"devtoolsFrontendUrl": "/devtools/inspector.html?ws=127.0.0.1:9222/evil/path",
	}
	if err := rewriteDebuggerURLs(badDoc, httpsPublic); err == nil {
		t.Fatal("expected error for unsupported devtoolsFrontendUrl path")
	}
}

func TestInstructionsIncludePrivate0600PersistenceAndPutJsonNewGuidance(t *testing.T) {
	h := newHarness(t, nil)

	promptBody := h.request(t, http.MethodGet, "/manage/api/agent/rooms/stable/prompt", "", "", http.StatusOK)
	var promptResp struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(promptBody, &promptResp); err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"chat messages, logs, public docs, or git",
		"private 0600 file",
		"reuse across restarts",
	} {
		if !strings.Contains(promptResp.Prompt, needle) {
			t.Errorf("shortDevicePrompt missing %q:\n%s", needle, promptResp.Prompt)
		}
	}

	created := h.createApproval(t, "stable", `{"label":"tinker: persist-check","ttl_seconds":604800,"sliding":true}`)
	for _, needle := range []string{
		"NEVER share poll_token",
		"chat messages, logs, public docs, or git",
		"0600",
		".secrets/",
		"gitignored",
		"multi-day or sliding-TTL",
		"reuse across",
	} {
		if !strings.Contains(created.Instructions, needle) {
			t.Errorf("requestPollingInstructions missing %q:\n%s", needle, created.Instructions)
		}
	}

	h.request(t, http.MethodPost, "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{}`, "", http.StatusOK)
	pickupBody := h.request(t, http.MethodGet, "/rooms/stable/agent/requests/"+created.RequestID, "", created.PollToken, http.StatusOK)
	var pickup struct {
		CDPURL       string `json:"cdp_url"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(pickupBody, &pickup); err != nil {
		t.Fatal(err)
	}
	wantNewTab := strings.TrimRight(pickup.CDPURL, "/") + "/json/new"
	for _, needle := range []string{
		"PUT " + wantNewTab,
		"Target.createTarget",
		"NEVER echo, print, or paste",
		"chat messages, logs, public docs, or git",
		"0600",
		".secrets/",
		"gitignored",
		"multi-day or sliding-TTL",
		"reuse across",
	} {
		if !strings.Contains(pickup.Instructions, needle) {
			t.Errorf("agentPrompt missing %q:\n%s", needle, pickup.Instructions)
		}
	}
}

func TestRoomURLReturnedAcrossAgentEndpointsAndInstructions(t *testing.T) {
	rooms := &fakeRooms{entries: map[string]types.RoomEntry{
		"ylangs": {Name: "ylangs", ID: "aaaaaaaaaaaa", Running: true},
	}}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer hub.Close()
	secretBytes := []byte("room-url-adapter-test-secret-32b")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(secretBytes)
	m, err := NewWithOptions(rooms, Options{
		PublicURL:            "https://neko.cn.csylang.uk/room/",
		AdminPathPrefix:      "/manage",
		RoomPathPrefix:       "/room/",
		ApprovalHubURL:       hub.URL,
		ApprovalHubServiceID: "neko",
		ApprovalHubSecret:    secret,
		ApprovalHubClient:    hub.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()

	router := chi.NewRouter()
	router.Route("/manage/api", m.Mount)
	router.Route("/approval-adapter/v1", m.MountApprovalAdapter)
	router.Handle("/room/{roomName}/*", m)
	router.Handle("/rooms/{roomName}/*", m)

	doJSON := func(method, target, body, bearer string, extraHeaders map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	const wantRoomURL = "https://neko.cn.csylang.uk/room/ylangs/"
	const wantCDPURL = wantRoomURL
	const wantRequestURL = wantRoomURL + "agent/requests"

	// 1. Prompt endpoint emits canonical /room/<room>/ URLs.
	wPrompt := doJSON(http.MethodGet, "/manage/api/agent/rooms/ylangs/prompt", "", "", nil)
	if wPrompt.Code != http.StatusOK {
		t.Fatalf("GET prompt failed: %d %s", wPrompt.Code, wPrompt.Body.String())
	}
	var promptOut struct {
		RoomURL    string `json:"room_url"`
		RequestURL string `json:"request_url"`
		Prompt     string `json:"prompt"`
	}
	if err := json.Unmarshal(wPrompt.Body.Bytes(), &promptOut); err != nil {
		t.Fatal(err)
	}
	if promptOut.RoomURL != wantRoomURL || promptOut.RequestURL != wantRequestURL || !strings.Contains(promptOut.Prompt, wantRequestURL) {
		t.Fatalf("prompt output = %+v, want room_url=%q request_url=%q", promptOut, wantRoomURL, wantRequestURL)
	}

	// 2. POST /room/ylangs/agent/requests returns unified room_url, canonical poll_url, headers, and instructions.
	wCreate := doJSON(http.MethodPost, "/room/ylangs/agent/requests", `{"label":"bot: check"}`, "", nil)
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("POST request failed: %d %s", wCreate.Code, wCreate.Body.String())
	}
	var created struct {
		RequestID    string `json:"request_id"`
		RoomURL      string `json:"room_url"`
		PollURL      string `json:"poll_url"`
		PollToken    string `json:"poll_token"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(wCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	wantPollURL := wantRoomURL + "agent/requests/" + created.RequestID
	if created.RoomURL != wantRoomURL || created.PollURL != wantPollURL {
		t.Fatalf("POST create urls: room_url=%q (want %q), poll_url=%q (want %q)", created.RoomURL, wantRoomURL, created.PollURL, wantPollURL)
	}
	if got := wCreate.Header().Get(HeaderUnifiedAgentEditURL); got != wantPollURL {
		t.Fatalf("X-Agent-Edit-Url = %q, want %q", got, wantPollURL)
	}
	if !strings.Contains(created.Instructions, wantRoomURL) || strings.Contains(created.Instructions, "/rooms/ylangs/") {
		t.Fatalf("POST create instructions unexpected:\n%s", created.Instructions)
	}

	// 3. Pending poll & pending PATCH both work on canonical /room/ and return unified room_url.
	wPending := doJSON(http.MethodGet, "/room/ylangs/agent/requests/"+created.RequestID, "", created.PollToken, nil)
	if wPending.Code != http.StatusOK {
		t.Fatalf("GET pending poll failed: %d %s", wPending.Code, wPending.Body.String())
	}
	var pendingOut struct {
		RoomURL string `json:"room_url"`
	}
	if err := json.Unmarshal(wPending.Body.Bytes(), &pendingOut); err != nil {
		t.Fatal(err)
	}
	if pendingOut.RoomURL != wantRoomURL {
		t.Fatalf("GET pending room_url = %q, want %q", pendingOut.RoomURL, wantRoomURL)
	}

	wPatchPending := doJSON(http.MethodPatch, "/room/ylangs/agent/requests/"+created.RequestID, `{"label":"bot: updated"}`, created.PollToken, nil)
	if wPatchPending.Code != http.StatusOK {
		t.Fatalf("PATCH pending failed: %d %s", wPatchPending.Code, wPatchPending.Body.String())
	}
	var patchPendingOut struct {
		RoomURL string `json:"room_url"`
	}
	if err := json.Unmarshal(wPatchPending.Body.Bytes(), &patchPendingOut); err != nil {
		t.Fatal(err)
	}
	if patchPendingOut.RoomURL != wantRoomURL {
		t.Fatalf("PATCH pending room_url = %q, want %q", patchPendingOut.RoomURL, wantRoomURL)
	}

	// 4. Owner UI approve -> approved pickup has room_url == cdp_url == canonical /room/ylangs/ and clear unified guidance.
	wApprove := doJSON(http.MethodPost, "/manage/api/agent/rooms/ylangs/requests/"+created.RequestID+"/approve", `{}`, "", nil)
	if wApprove.Code != http.StatusOK {
		t.Fatalf("approve failed: %d %s", wApprove.Code, wApprove.Body.String())
	}
	wPickup := doJSON(http.MethodGet, "/room/ylangs/agent/requests/"+created.RequestID, "", created.PollToken, nil)
	if wPickup.Code != http.StatusOK {
		t.Fatalf("GET approved pickup failed: %d %s", wPickup.Code, wPickup.Body.String())
	}
	var pickup struct {
		RoomURL      string `json:"room_url"`
		CDPURL       string `json:"cdp_url"`
		Token        string `json:"token"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(wPickup.Body.Bytes(), &pickup); err != nil {
		t.Fatal(err)
	}
	if pickup.RoomURL != wantRoomURL || pickup.CDPURL != wantCDPURL {
		t.Fatalf("approved pickup urls: room_url=%q (want %q), cdp_url=%q (want %q)", pickup.RoomURL, wantRoomURL, pickup.CDPURL, wantCDPURL)
	}
	for _, needle := range []string{
		"Room & CDP URL (room_url / cdp_url): " + wantRoomURL,
		"give them " + wantRoomURL,
		"exact same URL humans open in a browser",
		"GET " + wantRoomURL + "agent/me",
		"PATCH " + wantRoomURL + "agent/me",
		"PUT " + strings.TrimRight(wantRoomURL, "/") + "/json/new",
		"private 0600 file",
	} {
		if !strings.Contains(pickup.Instructions, needle) {
			t.Errorf("approved instructions missing %q:\n%s", needle, pickup.Instructions)
		}
	}
	if strings.Contains(pickup.Instructions, "/rooms/ylangs/") {
		t.Errorf("approved instructions still mention legacy /rooms/ylangs/:\n%s", pickup.Instructions)
	}

	// 5. GET and PATCH /room/ylangs/agent/me (and legacy /rooms/ylangs/agent/me) both work and emit canonical edit URL.
	for _, mePath := range []string{"/room/ylangs/agent/me", "/rooms/ylangs/agent/me"} {
		wMeGet := doJSON(http.MethodGet, mePath, "", pickup.Token, nil)
		if wMeGet.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", mePath, wMeGet.Code, wMeGet.Body.String())
		}
		var meOut struct {
			RoomURL string `json:"room_url"`
		}
		if err := json.Unmarshal(wMeGet.Body.Bytes(), &meOut); err != nil {
			t.Fatal(err)
		}
		if meOut.RoomURL != wantRoomURL {
			t.Fatalf("GET %s room_url = %q, want %q", mePath, meOut.RoomURL, wantRoomURL)
		}
		if got := wMeGet.Header().Get(HeaderUnifiedAgentEditURL); got != wantRoomURL+"agent/me" {
			t.Fatalf("GET %s X-Agent-Edit-Url = %q, want %q", mePath, got, wantRoomURL+"agent/me")
		}
	}

	wMePatch := doJSON(http.MethodPatch, "/room/ylangs/agent/me", `{"label":"bot: active"}`, pickup.Token, nil)
	if wMePatch.Code != http.StatusOK {
		t.Fatalf("PATCH /agent/me failed: %d %s", wMePatch.Code, wMePatch.Body.String())
	}
	var mePatchOut struct {
		RoomURL string `json:"room_url"`
	}
	if err := json.Unmarshal(wMePatch.Body.Bytes(), &mePatchOut); err != nil {
		t.Fatal(err)
	}
	if mePatchOut.RoomURL != wantRoomURL {
		t.Fatalf("PATCH /agent/me room_url = %q, want %q", mePatchOut.RoomURL, wantRoomURL)
	}

	// 6. Approval Adapter approve also populates unified room_url == cdp_url and instructions on pickup.
	wCreate2 := doJSON(http.MethodPost, "/room/ylangs/agent/requests", `{"label":"bot: adapter"}`, "", nil)
	if wCreate2.Code != http.StatusCreated {
		t.Fatalf("second POST request failed: %d %s", wCreate2.Code, wCreate2.Body.String())
	}
	var created2 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(wCreate2.Body.Bytes(), &created2); err != nil {
		t.Fatal(err)
	}
	adapterBody := `{"idempotency_key":"idem-room-url-1"}`
	msgID := "msg_room_url_approve"
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	sig := signWebhookPayload(secretBytes, msgID, ts, []byte(adapterBody))
	wAdapterApprove := doJSON(http.MethodPost, "/approval-adapter/v1/requests/"+created2.RequestID+"/approve", adapterBody, "", map[string]string{
		"webhook-id":        msgID,
		"webhook-timestamp": ts,
		"webhook-signature": sig,
	})
	if wAdapterApprove.Code != http.StatusOK {
		t.Fatalf("adapter approve failed: %d %s", wAdapterApprove.Code, wAdapterApprove.Body.String())
	}
	wPickup2 := doJSON(http.MethodGet, "/room/ylangs/agent/requests/"+created2.RequestID, "", created2.PollToken, nil)
	if wPickup2.Code != http.StatusOK {
		t.Fatalf("second approved pickup failed: %d %s", wPickup2.Code, wPickup2.Body.String())
	}
	var pickup2 struct {
		RoomURL      string `json:"room_url"`
		CDPURL       string `json:"cdp_url"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(wPickup2.Body.Bytes(), &pickup2); err != nil {
		t.Fatal(err)
	}
	if pickup2.RoomURL != wantRoomURL || pickup2.CDPURL != wantCDPURL {
		t.Fatalf("adapter approved pickup urls: room_url=%q (want %q), cdp_url=%q (want %q)", pickup2.RoomURL, wantRoomURL, pickup2.CDPURL, wantCDPURL)
	}
	if !strings.Contains(pickup2.Instructions, "Room & CDP URL (room_url / cdp_url): "+wantRoomURL) {
		t.Fatalf("adapter approved instructions missing canonical URL:\n%s", pickup2.Instructions)
	}
}
