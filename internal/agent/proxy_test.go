package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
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
