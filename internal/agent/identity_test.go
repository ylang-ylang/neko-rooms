package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/m1k1o/neko-rooms/internal/types"
)

func assertIdentityHeaders(t *testing.T, h http.Header, wantKind, wantID, wantRoom, wantLabel, wantEditURL string) {
	t.Helper()
	for _, hdr := range []string{HeaderAgentIdentityKind, HeaderUnifiedAgentIdentityKind} {
		if got := h.Get(hdr); got != wantKind {
			t.Fatalf("%s = %q, want %q", hdr, got, wantKind)
		}
	}
	for _, hdr := range []string{HeaderAgentID, HeaderUnifiedAgentID} {
		if got := h.Get(hdr); got != wantID {
			t.Fatalf("%s = %q, want %q", hdr, got, wantID)
		}
	}
	for _, hdr := range []string{HeaderAgentRoom, HeaderUnifiedAgentScope} {
		if got := h.Get(hdr); got != wantRoom {
			t.Fatalf("%s = %q, want %q", hdr, got, wantRoom)
		}
	}
	rawLegacyLabel := h.Get(HeaderAgentLabel)
	rawUnifiedLabel := h.Get(HeaderUnifiedAgentLabel)
	if rawLegacyLabel != rawUnifiedLabel {
		t.Fatalf("%s = %q != %s = %q", HeaderAgentLabel, rawLegacyLabel, HeaderUnifiedAgentLabel, rawUnifiedLabel)
	}
	for i := 0; i < len(rawLegacyLabel); i++ {
		if rawLegacyLabel[i] < 0x20 || rawLegacyLabel[i] > 0x7E {
			t.Fatalf("%s contains non-ASCII or control byte 0x%02x: %q", HeaderAgentLabel, rawLegacyLabel[i], rawLegacyLabel)
		}
	}
	decoded, err := url.PathUnescape(rawLegacyLabel)
	if err != nil {
		t.Fatalf("unable to unescape %s=%q: %v", HeaderAgentLabel, rawLegacyLabel, err)
	}
	if decoded != wantLabel {
		t.Fatalf("decoded %s = %q (raw %q), want %q", HeaderAgentLabel, decoded, rawLegacyLabel, wantLabel)
	}
	for _, hdr := range []string{HeaderAgentEditURL, HeaderUnifiedAgentEditURL} {
		vals, present := h[http.CanonicalHeaderKey(hdr)]
		if wantEditURL == "" {
			if present || len(vals) > 0 {
				t.Fatalf("%s should be omitted when empty, got %v", hdr, vals)
			}
		} else if got := h.Get(hdr); got != wantEditURL {
			t.Fatalf("%s = %q, want %q", hdr, got, wantEditURL)
		}
	}
	notice := h.Get(HeaderAgentNotice)
	unifiedNotice := h.Get(HeaderUnifiedAgentNotice)
	if notice == "" {
		t.Fatalf("missing %s header", HeaderAgentNotice)
	}
	if notice != unifiedNotice {
		t.Fatalf("%s = %q != %s = %q", HeaderAgentNotice, notice, HeaderUnifiedAgentNotice, unifiedNotice)
	}
	for i := 0; i < len(notice); i++ {
		if notice[i] < 0x20 || notice[i] > 0x7E {
			t.Fatalf("%s contains non-ASCII or control byte 0x%02x: %q", HeaderAgentNotice, notice[i], notice)
		}
	}
}

func (h *harness) doRequest(t *testing.T, method, path, body, token string, wantStatus int) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, h.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != wantStatus {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, res.StatusCode, wantStatus, data)
	}
	return res, data
}

func TestEncodeHeaderValueSafetyAndRoundTrip(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Neko-bot: check login", "Neko-bot: check login"},
		{"", ""},
		{"50% done", "50%25 done"},
		{"助手: 登录检查 100%", "%E5%8A%A9%E6%89%8B: %E7%99%BB%E5%BD%95%E6%A3%80%E6%9F%A5 100%25"},
		{"line1\r\nX-Injected: bad\t!", "line1%0D%0AX-Injected: bad%09!"},
	}
	for _, tc := range cases {
		got := encodeHeaderValue(tc.in)
		if got != tc.want {
			t.Fatalf("encodeHeaderValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for i := 0; i < len(got); i++ {
			if got[i] < 0x20 || got[i] > 0x7E {
				t.Fatalf("encodeHeaderValue(%q) produced unsafe byte 0x%02x", tc.in, got[i])
			}
		}
		roundTrip, err := url.PathUnescape(got)
		if err != nil || roundTrip != tc.in {
			t.Fatalf("round-trip failed for %q -> %q -> %q (%v)", tc.in, got, roundTrip, err)
		}
	}
}

func TestPendingRequestEditWithdrawAndIdentityResponses(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	h.manager.approvals.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	// 1. POST /rooms/stable/agent/requests returns label, agent_identity, X-Neko-Agent-* headers, and PATCH/DELETE instructions.
	createRes, createData := h.doRequest(t, "POST", "/rooms/stable/agent/requests", `{"label":"Neko-bot: initial task","ttl_seconds":900,"sliding":false}`, "", http.StatusCreated)
	var created struct {
		RequestID           string        `json:"request_id"`
		UserCode            string        `json:"user_code"`
		Label               string        `json:"label"`
		PollToken           string        `json:"poll_token"`
		PollURL             string        `json:"poll_url"`
		RequestedTTLSeconds int           `json:"requested_ttl_seconds"`
		RequestedSliding    bool          `json:"requested_sliding"`
		ExpiresAt           time.Time     `json:"expires_at"`
		Instructions        string        `json:"instructions"`
		AgentIdentity       AgentIdentity `json:"agent_identity"`
	}
	if err := json.Unmarshal(createData, &created); err != nil {
		t.Fatal(err)
	}
	reqPath := "/rooms/stable/agent/requests/" + created.RequestID
	wantReqURL := h.server.URL + reqPath
	if created.Label != "Neko-bot: initial task" ||
		created.AgentIdentity.Kind != "pending_request" ||
		created.AgentIdentity.ID != created.RequestID ||
		created.AgentIdentity.RoomName != "stable" ||
		created.AgentIdentity.Label != "Neko-bot: initial task" ||
		created.AgentIdentity.EditURL != wantReqURL ||
		created.AgentIdentity.CancelURL != wantReqURL ||
		created.AgentIdentity.Notice == "" {
		t.Fatalf("unexpected create identity response: %+v", created)
	}
	assertIdentityHeaders(t, createRes.Header, "pending_request", created.RequestID, "stable", "Neko-bot: initial task", wantReqURL)
	for _, needle := range []string{"PATCH " + wantReqURL, "DELETE " + wantReqURL, "agent_identity", "X-Agent-*", "X-Neko-Agent-*"} {
		if !strings.Contains(created.Instructions, needle) {
			t.Errorf("request instructions missing %q:\n%s", needle, created.Instructions)
		}
	}

	// Method check on /agent/requests/<id>
	methodRes, _ := h.doRequest(t, "PUT", reqPath, `{}`, created.PollToken, http.StatusMethodNotAllowed)
	if allow := methodRes.Header.Get("Allow"); allow != "GET, PATCH, DELETE" {
		t.Fatalf("Allow header = %q, want GET, PATCH, DELETE", allow)
	}

	// Anti-enumeration auth checks on PATCH and DELETE (missing/wrong token, unknown ID, wrong room -> 401 with WWW-Authenticate)
	for _, method := range []string{"PATCH", "DELETE"} {
		for _, tc := range []struct {
			path, body, token string
		}{
			{reqPath, `{"label":"x"}`, ""},
			{reqPath, `{"label":"x"}`, "wrong-token"},
			{reqPath, `{invalid-json`, "wrong-token"},
			{"/rooms/stable/agent/requests/does-not-exist", `{"label":"x"}`, created.PollToken},
			{"/rooms/other/agent/requests/" + created.RequestID, `{"label":"x"}`, created.PollToken},
		} {
			res, _ := h.doRequest(t, method, tc.path, tc.body, tc.token, http.StatusUnauthorized)
			if res.Header.Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("%s %s missing WWW-Authenticate: Bearer", method, tc.path)
			}
		}
	}

	// PATCH validation checks
	for _, badBody := range []string{
		"", "   ", "{}", "null", "[]", "{} {}", `{"label":"ok"} trailing`,
		`{"unknown":true}`,
		`{"label":null}`, `{"label":""}`, `{"label":"   \t\n  "}`, `{"label":123}`, `{"label":true}`,
		`{"ttl_seconds":0}`, `{"ttl_seconds":-1}`, `{"ttl_seconds":604801}`, `{"ttl_seconds":1.5}`, `{"ttl_seconds":"900"}`, `{"ttl_seconds":null}`,
		`{"sliding":null}`, `{"sliding":"true"}`, `{"sliding":1}`,
	} {
		h.doRequest(t, "PATCH", reqPath, badBody, created.PollToken, http.StatusBadRequest)
	}
	oversized := `{"label":"` + strings.Repeat("a", maxRequestBodyBytes+10) + `"}`
	h.doRequest(t, "PATCH", reqPath, oversized, created.PollToken, http.StatusRequestEntityTooLarge)

	// 2. PATCH in place (partial: label only with Chinese UTF-8, then ttl+sliding) -> NO duplicate request, user_code & expires_at unchanged!
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	patchRes, patchData := h.doRequest(t, "PATCH", reqPath, `{"label":"小助手: 检查登录"}`, created.PollToken, http.StatusOK)
	var patched struct {
		Status              string        `json:"status"`
		RequestID           string        `json:"request_id"`
		UserCode            string        `json:"user_code"`
		Label               string        `json:"label"`
		RequestedTTLSeconds int           `json:"requested_ttl_seconds"`
		RequestedSliding    bool          `json:"requested_sliding"`
		ExpiresAt           time.Time     `json:"expires_at"`
		PollIntervalSeconds int           `json:"poll_interval_seconds"`
		AgentIdentity       AgentIdentity `json:"agent_identity"`
	}
	if err := json.Unmarshal(patchData, &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Status != "pending" || patched.RequestID != created.RequestID || patched.UserCode != created.UserCode ||
		patched.Label != "小助手: 检查登录" || patched.RequestedTTLSeconds != 900 || patched.RequestedSliding ||
		!patched.ExpiresAt.Equal(created.ExpiresAt) || patched.PollIntervalSeconds != 2 ||
		patched.AgentIdentity.Label != "小助手: 检查登录" || patched.AgentIdentity.EditURL != wantReqURL {
		t.Fatalf("unexpected PATCH label response: %+v", patched)
	}
	assertIdentityHeaders(t, patchRes.Header, "pending_request", created.RequestID, "stable", "小助手: 检查登录", wantReqURL)

	// PATCH ttl_seconds & sliding without touching label
	patchRes2, patchData2 := h.doRequest(t, "PATCH", reqPath, `{"ttl_seconds":28800,"sliding":true}`, created.PollToken, http.StatusOK)
	if err := json.Unmarshal(patchData2, &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Label != "小助手: 检查登录" || patched.RequestedTTLSeconds != 28800 || !patched.RequestedSliding || !patched.ExpiresAt.Equal(created.ExpiresAt) {
		t.Fatalf("unexpected PATCH ttl/sliding response: %+v", patched)
	}
	assertIdentityHeaders(t, patchRes2.Header, "pending_request", created.RequestID, "stable", "小助手: 检查登录", wantReqURL)

	// Owner pending list still has EXACTLY 1 request with updated values (no duplicate!)
	listBody := h.request(t, "GET", "/manage/api/agent/rooms/stable/requests", "", "", http.StatusOK)
	var ownerList struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(listBody, &ownerList); err != nil {
		t.Fatal(err)
	}
	if len(ownerList.Requests) != 1 || ownerList.Requests[0].RequestID != created.RequestID ||
		ownerList.Requests[0].UserCode != created.UserCode || ownerList.Requests[0].Label != "小助手: 检查登录" ||
		ownerList.Requests[0].RequestedTTLSeconds != 28800 || !ownerList.Requests[0].RequestedSliding {
		t.Fatalf("owner pending list did not update in place: %+v", ownerList.Requests)
	}

	// GET pending poll also returns updated label + agent_identity + headers
	pollRes, pollData := h.doRequest(t, "GET", reqPath, "", created.PollToken, http.StatusOK)
	var pollPending struct {
		Status        string        `json:"status"`
		Label         string        `json:"label"`
		AgentIdentity AgentIdentity `json:"agent_identity"`
	}
	if err := json.Unmarshal(pollData, &pollPending); err != nil {
		t.Fatal(err)
	}
	if pollPending.Status != "pending" || pollPending.Label != "小助手: 检查登录" || pollPending.AgentIdentity.Label != "小助手: 检查登录" {
		t.Fatalf("unexpected GET pending response: %s", pollData)
	}
	assertIdentityHeaders(t, pollRes.Header, "pending_request", created.RequestID, "stable", "小助手: 检查登录", wantReqURL)

	// 3. Approve edited request -> inherits updated label/TTL/sliding; subsequent PATCH & DELETE return 409 Conflict with active_key identity!
	approveBody := h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{}`, "", http.StatusOK)
	var approvedKey KeyMetadata
	if err := json.Unmarshal(approveBody, &approvedKey); err != nil {
		t.Fatal(err)
	}
	if approvedKey.Label != "小助手: 检查登录" || approvedKey.TTLSeconds != 28800 || !approvedKey.Sliding {
		t.Fatalf("approve did not inherit patched pending values: %+v", approvedKey)
	}
	wantMeURL := h.server.URL + "/rooms/stable/agent/me"

	for _, method := range []string{"PATCH", "DELETE"} {
		body := ""
		if method == "PATCH" {
			body = `{"label":"too-late"}`
		}
		conflictRes, conflictData := h.doRequest(t, method, reqPath, body, created.PollToken, http.StatusConflict)
		var conflict struct {
			Error         string        `json:"error"`
			Status        string        `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}
		if err := json.Unmarshal(conflictData, &conflict); err != nil {
			t.Fatal(err)
		}
		if conflict.Status != "approved" || conflict.RequestID != created.RequestID || !strings.Contains(conflict.Error, "/rooms/stable/agent/me") ||
			conflict.AgentIdentity.Kind != "active_key" || conflict.AgentIdentity.ID != approvedKey.KeyID ||
			conflict.AgentIdentity.Label != "小助手: 检查登录" || conflict.AgentIdentity.EditURL != wantMeURL {
			t.Fatalf("%s on approved request unexpected response: %s", method, conflictData)
		}
		assertIdentityHeaders(t, conflictRes.Header, "active_key", approvedKey.KeyID, "stable", "小助手: 检查登录", wantMeURL)
	}

	// Pickup GET returns key_id, label, active_key agent_identity, X-Neko-Agent-* headers, and /agent/me instructions.
	pickupRes, pickupData := h.doRequest(t, "GET", reqPath, "", created.PollToken, http.StatusOK)
	var pickup struct {
		Status        string        `json:"status"`
		KeyID         string        `json:"key_id"`
		Label         string        `json:"label"`
		Token         string        `json:"token"`
		Instructions  string        `json:"instructions"`
		AgentIdentity AgentIdentity `json:"agent_identity"`
	}
	if err := json.Unmarshal(pickupData, &pickup); err != nil {
		t.Fatal(err)
	}
	if pickup.Status != "approved" || pickup.KeyID != approvedKey.KeyID || pickup.Label != "小助手: 检查登录" ||
		pickup.AgentIdentity.Kind != "active_key" || pickup.AgentIdentity.ID != approvedKey.KeyID ||
		pickup.AgentIdentity.EditURL != wantMeURL {
		t.Fatalf("unexpected approved pickup identity: %s", pickupData)
	}
	assertIdentityHeaders(t, pickupRes.Header, "active_key", approvedKey.KeyID, "stable", "小助手: 检查登录", wantMeURL)
	for _, needle := range []string{"GET " + wantMeURL, "PATCH " + wantMeURL, "Current identity label: 小助手: 检查登录", "agent_identity", "X-Agent-*", "X-Neko-Agent-*"} {
		if !strings.Contains(pickup.Instructions, needle) {
			t.Errorf("approved instructions missing %q:\n%s", needle, pickup.Instructions)
		}
	}

	// After pickup (consumed), GET/PATCH/DELETE all return 410 Gone with status=consumed & agent_identity
	for _, tc := range []struct{ method, body string }{
		{"GET", ""},
		{"PATCH", `{"label":"x"}`},
		{"DELETE", ""},
	} {
		goneRes, goneData := h.doRequest(t, tc.method, reqPath, tc.body, created.PollToken, http.StatusGone)
		var gone struct {
			Status        string        `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}
		if err := json.Unmarshal(goneData, &gone); err != nil {
			t.Fatal(err)
		}
		if gone.Status != "consumed" || gone.RequestID != created.RequestID || gone.AgentIdentity.Kind != "pending_request" || gone.AgentIdentity.EditURL != "" {
			t.Fatalf("%s on consumed request unexpected response: %s", tc.method, goneData)
		}
		assertIdentityHeaders(t, goneRes.Header, "pending_request", created.RequestID, "stable", "小助手: 检查登录", "")
	}

	// 4. DELETE withdrawal lifecycle: cancels immediately, disappears from Owner lists, frees capacity, subsequent GET/DELETE/PATCH -> 410 cancelled.
	var toCancel createdApproval
	for i := 0; i < maxPendingPerRoom; i++ {
		item := h.createApproval(t, "stable", `{"label":"slot-agent"}`)
		if i == 0 {
			toCancel = item
		}
	}
	// Room cap is full (429)
	h.doRequest(t, "POST", "/rooms/stable/agent/requests", `{"label":"overflow"}`, "", http.StatusTooManyRequests)

	cancelPath := "/rooms/stable/agent/requests/" + toCancel.RequestID
	delRes, delData := h.doRequest(t, "DELETE", cancelPath, "", toCancel.PollToken, http.StatusOK)
	var cancelled struct {
		Status        string        `json:"status"`
		RequestID     string        `json:"request_id"`
		AgentIdentity AgentIdentity `json:"agent_identity"`
	}
	if err := json.Unmarshal(delData, &cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled.Status != "cancelled" || cancelled.RequestID != toCancel.RequestID ||
		cancelled.AgentIdentity.Kind != "pending_request" || cancelled.AgentIdentity.ID != toCancel.RequestID ||
		cancelled.AgentIdentity.Label != "slot-agent" || cancelled.AgentIdentity.EditURL != "" || cancelled.AgentIdentity.CancelURL != "" {
		t.Fatalf("unexpected DELETE response: %s", delData)
	}
	assertIdentityHeaders(t, delRes.Header, "pending_request", toCancel.RequestID, "stable", "slot-agent", "")

	// Immediately gone from both room and global Owner pending lists
	for _, listPath := range []string{"/manage/api/agent/rooms/stable/requests", "/manage/api/agent/requests"} {
		body := h.request(t, "GET", listPath, "", "", http.StatusOK)
		if strings.Contains(string(body), toCancel.RequestID) {
			t.Fatalf("cancelled request still appeared in %s: %s", listPath, body)
		}
	}
	// Owner approve/deny on cancelled -> 409 Conflict
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+toCancel.RequestID+"/approve", `{}`, "", http.StatusConflict)
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+toCancel.RequestID+"/deny", "", "", http.StatusConflict)

	// Subsequent GET, DELETE, PATCH all return 410 Gone with status=cancelled
	for _, tc := range []struct{ method, body string }{
		{"GET", ""},
		{"DELETE", ""},
		{"PATCH", `{"label":"after-cancel"}`},
	} {
		res, data := h.doRequest(t, tc.method, cancelPath, tc.body, toCancel.PollToken, http.StatusGone)
		var gone struct {
			Status        string        `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}
		if err := json.Unmarshal(data, &gone); err != nil {
			t.Fatal(err)
		}
		if gone.Status != "cancelled" || gone.RequestID != toCancel.RequestID || gone.AgentIdentity.Kind != "pending_request" {
			t.Fatalf("%s after cancel unexpected: %s", tc.method, data)
		}
		assertIdentityHeaders(t, res.Header, "pending_request", toCancel.RequestID, "stable", "slot-agent", "")
	}

	// Capacity was freed by DELETE -> can create a new pending request immediately!
	h.createApproval(t, "stable", `{"label":"replacement"}`)

	// 5. Denied and expired requests return 410 on DELETE/PATCH and include agent_identity on GET.
	deniedReq := h.createApproval(t, "other", `{"label":"will-deny"}`)
	h.request(t, "POST", "/manage/api/agent/rooms/other/requests/"+deniedReq.RequestID+"/deny", "", "", http.StatusNoContent)
	_, delDeniedData := h.doRequest(t, "DELETE", "/rooms/other/agent/requests/"+deniedReq.RequestID, "", deniedReq.PollToken, http.StatusGone)
	if !strings.Contains(string(delDeniedData), `"status":"denied"`) || !strings.Contains(string(delDeniedData), `"agent_identity"`) {
		t.Fatalf("DELETE denied unexpected: %s", delDeniedData)
	}
	deniedGetRes, deniedGetData := h.doRequest(t, "GET", "/rooms/other/agent/requests/"+deniedReq.RequestID, "", deniedReq.PollToken, http.StatusOK)
	if !strings.Contains(string(deniedGetData), `"status":"denied"`) || !strings.Contains(string(deniedGetData), `"agent_identity"`) {
		t.Fatalf("GET denied unexpected: %s", deniedGetData)
	}
	assertIdentityHeaders(t, deniedGetRes.Header, "pending_request", deniedReq.RequestID, "other", "will-deny", "")

	// Revoked-before-pickup approved request -> DELETE/PATCH returns 410 expired (not 409)
	revokedReq := h.createApproval(t, "other", `{"label":"revoked-pre-pickup"}`)
	revApprove := h.request(t, "POST", "/manage/api/agent/rooms/other/requests/"+revokedReq.RequestID+"/approve", `{}`, "", http.StatusOK)
	var revKey KeyMetadata
	if err := json.Unmarshal(revApprove, &revKey); err != nil {
		t.Fatal(err)
	}
	h.request(t, "DELETE", "/manage/api/agent/rooms/other/keys/"+revKey.KeyID, "", "", http.StatusNoContent)
	_, delRevData := h.doRequest(t, "DELETE", "/rooms/other/agent/requests/"+revokedReq.RequestID, "", revokedReq.PollToken, http.StatusGone)
	if !strings.Contains(string(delRevData), `"status":"expired"`) {
		t.Fatalf("DELETE revoked-before-pickup unexpected: %s", delRevData)
	}

	// Expired pending request -> DELETE returns 410 expired
	expReq := h.createApproval(t, "other", `{"label":"will-expire"}`)
	mu.Lock()
	now = now.Add(defaultRequestTTL + time.Second)
	mu.Unlock()
	_, delExpData := h.doRequest(t, "DELETE", "/rooms/other/agent/requests/"+expReq.RequestID, "", expReq.PollToken, http.StatusGone)
	if !strings.Contains(string(delExpData), `"status":"expired"`) {
		t.Fatalf("DELETE expired unexpected: %s", delExpData)
	}
}

func TestAgentMeInspectEditStoppedRoomAndNoSlidingRenewal(t *testing.T) {
	h := newHarness(t, nil)
	key := h.issue(t, "stable", `{"label":"Neko-bot: initial","ttl_seconds":3600,"sliding":true}`)
	mePath := "/rooms/stable/agent/me"
	wantMeURL := h.server.URL + mePath

	// Method check
	mRes, _ := h.doRequest(t, "DELETE", mePath, "", key.Key, http.StatusMethodNotAllowed)
	if mRes.Header.Get("Allow") != "GET, PATCH" {
		t.Fatalf("Allow = %q, want GET, PATCH", mRes.Header.Get("Allow"))
	}

	// Auth checks
	unauthRes, _ := h.doRequest(t, "GET", mePath, "", "", http.StatusUnauthorized)
	if unauthRes.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("missing WWW-Authenticate on /agent/me")
	}
	h.doRequest(t, "GET", mePath, "", "bogus", http.StatusUnauthorized)
	h.doRequest(t, "PATCH", mePath, `{bad`, "bogus", http.StatusUnauthorized)
	h.doRequest(t, "GET", "/rooms/other/agent/me", "", key.Key, http.StatusForbidden)
	h.doRequest(t, "PATCH", "/rooms/other/agent/me", `{"label":"x"}`, key.Key, http.StatusForbidden)

	// Stop the room container (and even remove it): /agent/me MUST STILL WORK without a running container!
	h.rooms.put(types.RoomEntry{Name: "stable", ID: "aaaaaaaaaaaa", Running: false})

	getRes, getData := h.doRequest(t, "GET", mePath, "", key.Key, http.StatusOK)
	if getRes.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control: no-store on GET /agent/me")
	}
	var meResp struct {
		KeyID         string        `json:"key_id"`
		RoomName      string        `json:"room_name"`
		Label         string        `json:"label"`
		ExpiresAt     time.Time     `json:"expires_at"`
		TTLSeconds    int           `json:"ttl_seconds"`
		Sliding       bool          `json:"sliding"`
		AgentIdentity AgentIdentity `json:"agent_identity"`
	}
	if err := json.Unmarshal(getData, &meResp); err != nil {
		t.Fatal(err)
	}
	if meResp.KeyID != key.KeyID || meResp.RoomName != "stable" || meResp.Label != "Neko-bot: initial" ||
		meResp.TTLSeconds != 3600 || !meResp.Sliding || !meResp.ExpiresAt.Equal(key.ExpiresAt) ||
		meResp.AgentIdentity.Kind != "active_key" || meResp.AgentIdentity.ID != key.KeyID ||
		meResp.AgentIdentity.Label != "Neko-bot: initial" || meResp.AgentIdentity.EditURL != wantMeURL ||
		meResp.AgentIdentity.CancelURL != "" {
		t.Fatalf("unexpected GET /agent/me response: %s", getData)
	}
	assertIdentityHeaders(t, getRes.Header, "active_key", key.KeyID, "stable", "Neko-bot: initial", wantMeURL)

	// PATCH validation: reject TTL/sliding attempts, empty/null/non-string label, unknown fields, oversized body.
	for _, badBody := range []string{
		"", "   ", "{}", "null", "[]", "{} {}", `{"label":"ok"} trailing`,
		`{"label":null}`, `{"label":""}`, `{"label":"  \n\t "}`, `{"label":123}`,
		`{"ttl_seconds":604800}`, `{"sliding":false}`,
		`{"label":"ok","ttl_seconds":604800}`, `{"label":"ok","sliding":false}`,
		`{"label":"ok","extra":1}`,
	} {
		badRes, _ := h.doRequest(t, "PATCH", mePath, badBody, key.Key, http.StatusBadRequest)
		assertIdentityHeaders(t, badRes.Header, "active_key", key.KeyID, "stable", "Neko-bot: initial", wantMeURL)
	}
	h.doRequest(t, "PATCH", mePath, `{"label":"`+strings.Repeat("z", maxRequestBodyBytes+10)+`"}`, key.Key, http.StatusRequestEntityTooLarge)

	// Valid PATCH on stopped room updates label (including Chinese characters) and reflects in Owner key list!
	patchRes, patchData := h.doRequest(t, "PATCH", mePath, `{"label":"Neko助手: 抓取报表"}`, key.Key, http.StatusOK)
	if err := json.Unmarshal(patchData, &meResp); err != nil {
		t.Fatal(err)
	}
	if meResp.Label != "Neko助手: 抓取报表" || meResp.AgentIdentity.Label != "Neko助手: 抓取报表" ||
		!meResp.ExpiresAt.Equal(key.ExpiresAt) || meResp.TTLSeconds != 3600 || !meResp.Sliding {
		t.Fatalf("unexpected PATCH /agent/me response: %s", patchData)
	}
	assertIdentityHeaders(t, patchRes.Header, "active_key", key.KeyID, "stable", "Neko助手: 抓取报表", wantMeURL)

	// Verify Owner key list shows updated label AND access_count == 0, last_used_at == nil, ExpiresAt unchanged!
	listData := h.request(t, "GET", "/manage/api/agent/keys", "", "", http.StatusOK)
	var listed struct {
		Keys []KeyMetadata `json:"keys"`
	}
	if err := json.Unmarshal(listData, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Keys) != 1 || listed.Keys[0].Label != "Neko助手: 抓取报表" ||
		listed.Keys[0].AccessCount != 0 || listed.Keys[0].LastUsedAt != nil ||
		!listed.Keys[0].ExpiresAt.Equal(key.ExpiresAt) {
		t.Fatalf("Owner key metadata unexpected after /agent/me: %+v", listed.Keys)
	}

	// Prove /agent/me CANNOT game a 1s sliding key into staying alive past expiry!
	shortKey := h.issue(t, "stable", `{"label":"short-sliding","ttl_seconds":1,"sliding":true}`)
	for i := 0; i < 3; i++ {
		time.Sleep(200 * time.Millisecond)
		h.doRequest(t, "GET", mePath, "", shortKey.Key, http.StatusOK)
		h.doRequest(t, "PATCH", mePath, `{"label":"short-sliding-edited"}`, shortKey.Key, http.StatusOK)
	}
	// After waiting past original 1s expiry, key MUST be expired (401)!
	time.Sleep(600 * time.Millisecond)
	h.doRequest(t, "GET", mePath, "", shortKey.Key, http.StatusUnauthorized)
}

func TestUniversalIdentityHeadersOnCDPWebSocketAndPostAuthErrors(t *testing.T) {
	f := newFakeChromium(t, "original")
	h := newHarness(t, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	key := h.issue(t, "stable", `{"label":"Neko助手: check login"}`)
	wantMeURL := h.server.URL + "/rooms/stable/agent/me"

	// 1. /json/version: strict CDP JSON body (no extra agent_identity key) + X-Neko-Agent-* headers!
	verRes, verBody := h.doRequest(t, "GET", "/rooms/stable/json/version", "", key.Key, http.StatusOK)
	assertIdentityHeaders(t, verRes.Header, "active_key", key.KeyID, "stable", "Neko助手: check login", wantMeURL)
	var verMap map[string]any
	if err := json.Unmarshal(verBody, &verMap); err != nil {
		t.Fatal(err)
	}
	if _, injected := verMap["agent_identity"]; injected {
		t.Fatalf("CDP /json/version body must remain standard CDP without agent_identity: %s", verBody)
	}

	// 2. /json and /json/list: strict CDP JSON array + X-Neko-Agent-* headers!
	for _, p := range []string{"/rooms/stable/json", "/rooms/stable/json/list"} {
		res, body := h.doRequest(t, "GET", p, "", key.Key, http.StatusOK)
		assertIdentityHeaders(t, res.Header, "active_key", key.KeyID, "stable", "Neko助手: check login", wantMeURL)
		var arr []map[string]any
		if err := json.Unmarshal(body, &arr); err != nil || len(arr) != 1 {
			t.Fatalf("CDP %s body is not standard CDP array: %s (%v)", p, body, err)
		}
	}

	// 3. WebSocket 101 Switching Protocols carries ALL X-Neko-Agent-* headers!
	wsURL := "ws" + strings.TrimPrefix(h.server.URL, "http") + "/rooms/stable/devtools/browser/original"
	conn, wsRes, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + key.Key}})
	if err != nil {
		t.Fatalf("WS dial failed: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if wsRes.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", wsRes.StatusCode)
	}
	assertIdentityHeaders(t, wsRes.Header, "active_key", key.KeyID, "stable", "Neko助手: check login", wantMeURL)
	command(t, conn, "original")

	// 4. Update label via PATCH /agent/me -> subsequent CDP HTTP & WS 101 immediately reflect the new label!
	h.doRequest(t, "PATCH", "/rooms/stable/agent/me", `{"label":"Neko-bot: switched task"}`, key.Key, http.StatusOK)
	verRes2, _ := h.doRequest(t, "GET", "/rooms/stable/json/version", "", key.Key, http.StatusOK)
	assertIdentityHeaders(t, verRes2.Header, "active_key", key.KeyID, "stable", "Neko-bot: switched task", wantMeURL)

	conn2, wsRes2, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + key.Key}})
	if err != nil {
		t.Fatalf("second WS dial failed: %v", err)
	}
	t.Cleanup(func() { conn2.Close() })
	assertIdentityHeaders(t, wsRes2.Header, "active_key", key.KeyID, "stable", "Neko-bot: switched task", wantMeURL)

	// 5. Post-auth error responses (404 unknown CDP path, 405 wrong method, 503 stopped room, 404 missing room) all carry X-Neko-Agent-* headers!
	res404, _ := h.doRequest(t, "GET", "/rooms/stable/not-a-cdp-path", "", key.Key, http.StatusNotFound)
	assertIdentityHeaders(t, res404.Header, "active_key", key.KeyID, "stable", "Neko-bot: switched task", wantMeURL)

	res405, _ := h.doRequest(t, "POST", "/rooms/stable/json/version", "", key.Key, http.StatusMethodNotAllowed)
	assertIdentityHeaders(t, res405.Header, "active_key", key.KeyID, "stable", "Neko-bot: switched task", wantMeURL)

	h.rooms.put(types.RoomEntry{Name: "stable", ID: "aaaaaaaaaaaa", Running: false})
	res503, _ := h.doRequest(t, "GET", "/rooms/stable/json/version", "", key.Key, http.StatusServiceUnavailable)
	assertIdentityHeaders(t, res503.Header, "active_key", key.KeyID, "stable", "Neko-bot: switched task", wantMeURL)

	h.rooms.remove("stable")
	resMissing, _ := h.doRequest(t, "GET", "/rooms/stable/json/version", "", key.Key, http.StatusNotFound)
	assertIdentityHeaders(t, resMissing.Header, "active_key", key.KeyID, "stable", "Neko-bot: switched task", wantMeURL)
}
