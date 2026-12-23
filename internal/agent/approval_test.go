package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var userCodeRegex = regexp.MustCompile(`^[a-z]{3,8}(?:-[a-z]{3,8}){4}$`)
var userCodeWordRegex = regexp.MustCompile(`^[a-z]{3,8}$`)

func TestUserCodeWordlistAndGenerator(t *testing.T) {
	if len(userCodeWords) < 512 {
		t.Fatalf("expected at least 512 words in userCodeWords, got %d", len(userCodeWords))
	}
	wordSet := make(map[string]struct{}, len(userCodeWords))
	for i, w := range userCodeWords {
		if !userCodeWordRegex.MatchString(w) {
			t.Fatalf("userCodeWords[%d] = %q does not match ^[a-z]{3,8}$", i, w)
		}
		if _, dup := wordSet[w]; dup {
			t.Fatalf("duplicate word in userCodeWords: %q", w)
		}
		if i > 0 && userCodeWords[i-1] >= w {
			t.Fatalf("userCodeWords not strictly sorted at index %d: %q >= %q", i, userCodeWords[i-1], w)
		}
		wordSet[w] = struct{}{}
	}

	seenCodes := make(map[string]struct{}, 64)
	for i := 0; i < 64; i++ {
		code, err := generateUserCode()
		if err != nil {
			t.Fatalf("generateUserCode failed on iteration %d: %v", i, err)
		}
		if !userCodeRegex.MatchString(code) {
			t.Fatalf("unexpected user_code format: %q", code)
		}
		parts := strings.Split(code, "-")
		if len(parts) != userCodeWordCount {
			t.Fatalf("expected %d words in %q, got %d", userCodeWordCount, code, len(parts))
		}
		for _, p := range parts {
			if _, ok := wordSet[p]; !ok {
				t.Fatalf("generated word %q in %q is not in userCodeWords", p, code)
			}
		}
		seenCodes[code] = struct{}{}
	}
	if len(seenCodes) < 60 {
		t.Fatalf("expected high uniqueness across 64 generated codes, got only %d distinct codes", len(seenCodes))
	}
}

type createdApproval struct {
	RequestID           string    `json:"request_id"`
	UserCode            string    `json:"user_code"`
	ApprovalURL         string    `json:"approval_url"`
	PollToken           string    `json:"poll_token"`
	PollURL             string    `json:"poll_url"`
	PollIntervalSeconds int       `json:"poll_interval_seconds"`
	RequestedTTLSeconds int       `json:"requested_ttl_seconds"`
	RequestedSliding    bool      `json:"requested_sliding"`
	ExpiresAt           time.Time `json:"expires_at"`
	Instructions        string    `json:"instructions"`
}

func (h *harness) createApproval(t *testing.T, room, body string) createdApproval {
	t.Helper()
	req, err := http.NewRequest("POST", h.server.URL+"/rooms/"+room+"/agent/requests", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("POST /rooms/%s/agent/requests: status %d: %s", room, res.StatusCode, data)
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing Cache-Control: no-store, got %q", res.Header.Get("Cache-Control"))
	}
	var out createdApproval
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestShortZeroSecretOwnerPrompt(t *testing.T) {
	h := newHarness(t, nil)
	req, err := http.NewRequest("GET", h.server.URL+"/manage/api/agent/rooms/stable/prompt", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("prompt endpoint failed: %d cc=%q body=%s", res.StatusCode, res.Header.Get("Cache-Control"), data)
	}
	var out struct {
		RoomName   string `json:"room_name"`
		RequestURL string `json:"request_url"`
		Prompt     string `json:"prompt"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	wantURL := h.server.URL + "/rooms/stable/agent/requests"
	if out.RoomName != "stable" || out.RequestURL != wantURL {
		t.Fatalf("unexpected prompt response: %+v", out)
	}
	lines := strings.Split(strings.TrimSpace(out.Prompt), "\n")
	if len(lines) > 4 {
		t.Fatalf("prompt should stay short (~3 lines), got %d lines:\n%s", len(lines), out.Prompt)
	}
	for _, mustContain := range []string{wantURL, "user_code", "approval_url", "<agent-name>: <brief-task>", "stable", "ttl_seconds", "900/3600/28800/86400/604800", "sliding"} {
		if !strings.Contains(out.Prompt, mustContain) {
			t.Errorf("short prompt missing %q:\n%s", mustContain, out.Prompt)
		}
	}
	for _, mustNotContain := range []string{"Authorization: Bearer", "connectOverCDP", "connect_over_cdp"} {
		if strings.Contains(out.Prompt, mustNotContain) {
			t.Errorf("short prompt should not embed %q:\n%s", mustNotContain, out.Prompt)
		}
	}
}

func TestDeviceApprovalRequestValidationAntiEnumerationAndCaps(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	h.manager.approvals.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	// Method check
	res, err := h.client.Get(h.server.URL + "/rooms/stable/agent/requests")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET /agent/requests: status=%d allow=%q", res.StatusCode, res.Header.Get("Allow"))
	}

	// Invalid room names rejected without touching room lookup.
	for _, badRoom := range []string{"-bad", "_bad", ".bad", "bad$room", strings.Repeat("a", 129)} {
		h.request(t, "POST", "/rooms/"+badRoom+"/agent/requests", `{}`, "", http.StatusBadRequest)
	}

	// Malformed JSON and oversized body
	for _, badBody := range []string{"{", "null", "[]", `{"label": 123}`, "{} {}", "{} trailing"} {
		h.request(t, "POST", "/rooms/stable/agent/requests", badBody, "", http.StatusBadRequest)
	}
	oversized := `{"label":"` + strings.Repeat("x", maxRequestBodyBytes+10) + `"}`
	h.request(t, "POST", "/rooms/stable/agent/requests", oversized, "", http.StatusRequestEntityTooLarge)

	// Empty body and label trimming/capping
	empty := h.createApproval(t, "stable", "")
	if !userCodeRegex.MatchString(empty.UserCode) {
		t.Fatalf("unexpected user_code format: %q", empty.UserCode)
	}
	if len(empty.RequestID) != 32 {
		t.Fatalf("expected 32-char hex request_id, got %q", empty.RequestID)
	}
	rawToken, err := base64.RawURLEncoding.DecodeString(empty.PollToken)
	if err != nil || len(rawToken) != 32 {
		t.Fatalf("poll_token is not 32 random bytes: %v", err)
	}
	if empty.PollIntervalSeconds != 2 || empty.PollURL != h.server.URL+"/rooms/stable/agent/requests/"+empty.RequestID {
		t.Fatalf("unexpected poll metadata: %+v", empty)
	}
	wantApprovalURL := h.server.URL + "/manage/?agent=stable"
	if empty.ApprovalURL != wantApprovalURL {
		t.Fatalf("unexpected approval_url: got %q, want %q", empty.ApprovalURL, wantApprovalURL)
	}
	if defaultRequestTTL != 10*time.Minute {
		t.Fatalf("expected defaultRequestTTL == 10m, got %v", defaultRequestTTL)
	}
	if !empty.ExpiresAt.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("expected expires_at = created_at + 10m (%v), got %v", now.Add(10*time.Minute), empty.ExpiresAt)
	}
	if !strings.Contains(empty.Instructions, empty.UserCode) || !strings.Contains(empty.Instructions, wantApprovalURL) || !strings.Contains(empty.Instructions, empty.PollURL) || !strings.Contains(empty.Instructions, "NEVER share poll_token") {
		t.Fatalf("request instructions incomplete: %s", empty.Instructions)
	}
	// Verify poll_token stored only as sha256 hash.
	h.manager.approvals.mu.Lock()
	rec := h.manager.approvals.records[empty.RequestID]
	h.manager.approvals.mu.Unlock()
	if rec == nil || rec.pollTokenHash != sha256.Sum256([]byte(empty.PollToken)) {
		t.Fatal("poll_token hash not stored properly")
	}

	// Long label with control chars is sanitized and capped to 64 runes.
	longLabel := "  claude\n\t" + strings.Repeat("a", 80) + "  "
	labeled := h.createApproval(t, "stable", fmt.Sprintf(`{"label":%q}`, longLabel))
	listBody := h.request(t, "GET", "/manage/api/agent/rooms/stable/requests", "", "", http.StatusOK)
	if strings.Contains(string(listBody), empty.PollToken) || strings.Contains(string(listBody), labeled.PollToken) || strings.Contains(string(listBody), "poll_token") {
		t.Fatalf("owner list leaked poll_token: %s", listBody)
	}
	var listed struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(listBody, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Requests) != 2 {
		t.Fatalf("expected 2 pending requests, got %d", len(listed.Requests))
	}
	if len([]rune(listed.Requests[0].Label)) > maxLabelRunes || strings.ContainsAny(listed.Requests[0].Label, "\n\t") {
		t.Fatalf("label was not sanitized/capped: %q", listed.Requests[0].Label)
	}

	// Anti-enumeration: nonexistent room still returns 201 and never calls rooms.GetEntryByName.
	h.rooms.mu.Lock()
	callsBefore := len(h.rooms.calls)
	h.rooms.mu.Unlock()
	ghost := h.createApproval(t, "does-not-exist-room", `{"label":"probe"}`)
	if !userCodeRegex.MatchString(ghost.UserCode) {
		t.Fatalf("unexpected ghost user_code: %q", ghost.UserCode)
	}
	h.rooms.mu.Lock()
	callsAfter := len(h.rooms.calls)
	h.rooms.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatal("POST /rooms/{room}/agent/requests queried room existence (enumeration leak)")
	}

	// Per-room cap (already have 2 on stable; add 3 more -> 5, 6th gets 429 with Retry-After)
	for i := 0; i < maxPendingPerRoom-2; i++ {
		h.createApproval(t, "stable", `{}`)
	}
	req, _ := http.NewRequest("POST", h.server.URL+"/rooms/stable/agent/requests", strings.NewReader(`{}`))
	res, err = h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After on room cap, got %d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}

	// Global cap (32 total; currently 5 on stable + 1 on ghost = 6, add 26 more across other rooms)
	for i := 0; i < maxPendingGlobal-6; i++ {
		room := fmt.Sprintf("room-%d", i/maxPendingPerRoom)
		h.createApproval(t, room, `{}`)
	}
	req, _ = http.NewRequest("POST", h.server.URL+"/rooms/fresh-room/agent/requests", strings.NewReader(`{}`))
	res, err = h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After on global cap, got %d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}

	// Advancing clock past TTL prunes expired requests and frees capacity!
	mu.Lock()
	now = now.Add(defaultRequestTTL + time.Second)
	mu.Unlock()
	h.createApproval(t, "fresh-room", `{"label":"after-expiry"}`)
}

func TestDeviceApprovalPollAuthDenyExpireAndOneTimePickup(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	h.manager.approvals.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	created := h.createApproval(t, "stable", `{"label":"claude-code"}`)
	pollPath := "/rooms/stable/agent/requests/" + created.RequestID

	// Wrong HTTP method on poll endpoint
	h.request(t, "POST", pollPath, `{}`, created.PollToken, http.StatusMethodNotAllowed)

	// Strict Bearer auth checks: reject missing, wrong token, Basic, cookie, query param, multiple headers, wrong room
	for _, header := range []string{"", "Basic dXNlcjpwYXNz", "Bearer", "Bearer wrong", "Bearer " + created.PollToken + " extra"} {
		req, _ := http.NewRequest("GET", h.server.URL+pollPath+"?poll_token="+created.PollToken, nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		req.Header.Set("Cookie", "poll_token="+created.PollToken)
		res, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized || res.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("auth %q: status=%d www-auth=%q", header, res.StatusCode, res.Header.Get("WWW-Authenticate"))
		}
	}
	// Multiple Authorization headers rejected
	multiReq, _ := http.NewRequest("GET", h.server.URL+pollPath, nil)
	multiReq.Header.Add("Authorization", "Bearer "+created.PollToken)
	multiReq.Header.Add("Authorization", "Bearer "+created.PollToken)
	multiRes, err := h.client.Do(multiReq)
	if err != nil {
		t.Fatal(err)
	}
	multiRes.Body.Close()
	if multiRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("multiple Authorization headers accepted: %d", multiRes.StatusCode)
	}
	// Wrong room rejected
	h.request(t, "GET", "/rooms/other/agent/requests/"+created.RequestID, "", created.PollToken, http.StatusUnauthorized)

	// Pending poll returns 200 pending
	pendingBody := h.request(t, "GET", pollPath, "", created.PollToken, http.StatusOK)
	var pendingResp struct {
		Status              string    `json:"status"`
		RequestID           string    `json:"request_id"`
		UserCode            string    `json:"user_code"`
		ExpiresAt           time.Time `json:"expires_at"`
		PollIntervalSeconds int       `json:"poll_interval_seconds"`
	}
	if err := json.Unmarshal(pendingBody, &pendingResp); err != nil {
		t.Fatal(err)
	}
	if pendingResp.Status != "pending" || pendingResp.RequestID != created.RequestID || pendingResp.UserCode != created.UserCode || pendingResp.PollIntervalSeconds != 2 {
		t.Fatalf("unexpected pending poll response: %s", pendingBody)
	}

	// Owner approves -> returns KeyMetadata WITHOUT raw token or prompt
	approveBody := h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{"ttl_seconds":1800}`, "", http.StatusOK)
	if strings.Contains(string(approveBody), `"key":`) || strings.Contains(string(approveBody), `"token":`) || strings.Contains(string(approveBody), `"prompt":`) || strings.Contains(string(approveBody), `"instructions":`) {
		t.Fatalf("owner approve response leaked secret: %s", approveBody)
	}
	var approvedMeta KeyMetadata
	if err := json.Unmarshal(approveBody, &approvedMeta); err != nil {
		t.Fatal(err)
	}
	if approvedMeta.Label != "claude-code" || approvedMeta.RoomName != "stable" {
		t.Fatalf("unexpected approved metadata: %+v", approvedMeta)
	}
	// Double approve returns 409 Conflict
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{}`, "", http.StatusConflict)
	// Deny after approve returns 409 Conflict
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/deny", ``, "", http.StatusConflict)

	// First authenticated poll picks up the one-time token + full instructions
	pickupBody := h.request(t, "GET", pollPath, "", created.PollToken, http.StatusOK)
	var pickup struct {
		Status       string    `json:"status"`
		RequestID    string    `json:"request_id"`
		RoomName     string    `json:"room_name"`
		CDPURL       string    `json:"cdp_url"`
		Token        string    `json:"token"`
		ExpiresAt    time.Time `json:"expires_at"`
		Instructions string    `json:"instructions"`
	}
	if err := json.Unmarshal(pickupBody, &pickup); err != nil {
		t.Fatal(err)
	}
	if pickup.Status != "approved" || pickup.RoomName != "stable" || pickup.CDPURL != h.server.URL+"/rooms/stable/" || pickup.Token == "" {
		t.Fatalf("unexpected pickup response: %s", pickupBody)
	}
	for _, needle := range []string{"connectOverCDP", "connect_over_cdp", "Bearer " + pickup.Token, "NEVER echo, print, or paste", "Never send raw CDP Browser.close"} {
		if !strings.Contains(pickup.Instructions, needle) {
			t.Errorf("pickup instructions missing %q", needle)
		}
	}

	// Second poll returns 410 Gone consumed and NEVER replays raw token!
	secondBody := h.request(t, "GET", pollPath, "", created.PollToken, http.StatusGone)
	if !strings.Contains(string(secondBody), `"status":"consumed"`) || strings.Contains(string(secondBody), pickup.Token) {
		t.Fatalf("second poll did not return consumed or leaked token: %s", secondBody)
	}

	// Deny flow
	denied := h.createApproval(t, "stable", `{"label":"deny-me"}`)
	h.request(t, "POST", "/manage/api/agent/rooms/other/requests/"+denied.RequestID+"/deny", "", "", http.StatusNotFound)
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+denied.RequestID+"/deny", "", "", http.StatusNoContent)
	deniedPoll := h.request(t, "GET", "/rooms/stable/agent/requests/"+denied.RequestID, "", denied.PollToken, http.StatusOK)
	if !strings.Contains(string(deniedPoll), `"status":"denied"`) {
		t.Fatalf("expected denied status, got %s", deniedPoll)
	}
	// Subsequent poll after denied report -> 410 consumed
	deniedAgain := h.request(t, "GET", "/rooms/stable/agent/requests/"+denied.RequestID, "", denied.PollToken, http.StatusGone)
	if !strings.Contains(string(deniedAgain), `"status":"consumed"`) {
		t.Fatalf("expected consumed on second denied poll, got %s", deniedAgain)
	}

	// Revoke-before-pickup wipes pickup so agent gets 410 expired (never receives revoked token)
	revokedBeforePickup := h.createApproval(t, "stable", `{"label":"revoked-early"}`)
	earlyApprove := h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+revokedBeforePickup.RequestID+"/approve", `{}`, "", http.StatusOK)
	var earlyMeta KeyMetadata
	if err := json.Unmarshal(earlyApprove, &earlyMeta); err != nil {
		t.Fatal(err)
	}
	h.request(t, "DELETE", "/manage/api/agent/rooms/stable/keys/"+earlyMeta.KeyID, "", "", http.StatusNoContent)
	revokedPoll := h.request(t, "GET", "/rooms/stable/agent/requests/"+revokedBeforePickup.RequestID, "", revokedBeforePickup.PollToken, http.StatusGone)
	if !strings.Contains(string(revokedPoll), `"status":"expired"`) {
		t.Fatalf("expected expired after pre-pickup revocation, got %s", revokedPoll)
	}

	// Expiry flow (pending request expires before approval)
	expiring := h.createApproval(t, "stable", `{"label":"will-expire"}`)
	mu.Lock()
	now = now.Add(defaultRequestTTL + time.Second)
	mu.Unlock()
	expiredPoll := h.request(t, "GET", "/rooms/stable/agent/requests/"+expiring.RequestID, "", expiring.PollToken, http.StatusGone)
	if !strings.Contains(string(expiredPoll), `"status":"expired"`) {
		t.Fatalf("expected expired status, got %s", expiredPoll)
	}
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+expiring.RequestID+"/approve", `{}`, "", http.StatusGone)
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+expiring.RequestID+"/deny", ``, "", http.StatusGone)

	// Unclaimed approved pickup expires after maxPickupTTL (2m)
	unclaimed := h.createApproval(t, "stable", `{"label":"unclaimed"}`)
	h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+unclaimed.RequestID+"/approve", `{"ttl_seconds":3600}`, "", http.StatusOK)
	mu.Lock()
	now = now.Add(maxPickupTTL + time.Second)
	mu.Unlock()
	unclaimedPoll := h.request(t, "GET", "/rooms/stable/agent/requests/"+unclaimed.RequestID, "", unclaimed.PollToken, http.StatusGone)
	if !strings.Contains(string(unclaimedPoll), `"status":"expired"`) {
		t.Fatalf("expected expired unclaimed pickup, got %s", unclaimedPoll)
	}
}

func TestDeviceApprovalEndToEndCDPAndRevocation(t *testing.T) {
	f := newFakeChromium(t, "original")
	h := newHarness(t, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	// 1. Owner copies short zero-secret prompt
	promptBody := h.request(t, "GET", "/manage/api/agent/rooms/stable/prompt", "", "", http.StatusOK)
	var promptResp struct {
		RequestURL string `json:"request_url"`
		Prompt     string `json:"prompt"`
	}
	if err := json.Unmarshal(promptBody, &promptResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(promptResp.RequestURL, "/rooms/stable/agent/requests") {
		t.Fatalf("unexpected request_url: %s", promptResp.RequestURL)
	}

	// 2. Agent initiates Device Approval request
	created := h.createApproval(t, "stable", `{"label":"cursor-agent"}`)

	// 3. Owner sees pending request in UI list (newest first, zero poll_token)
	listBody := h.request(t, "GET", "/manage/api/agent/rooms/stable/requests", "", "", http.StatusOK)
	var pendingList struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(listBody, &pendingList); err != nil {
		t.Fatal(err)
	}
	if len(pendingList.Requests) != 1 || pendingList.Requests[0].UserCode != created.UserCode || pendingList.Requests[0].Label != "cursor-agent" {
		t.Fatalf("unexpected pending requests list: %s", listBody)
	}

	// 4. Owner approves with TTL and optional label override
	approveBody := h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{"ttl_seconds":900,"label":"approved-agent"}`, "", http.StatusOK)
	var keyMeta KeyMetadata
	if err := json.Unmarshal(approveBody, &keyMeta); err != nil {
		t.Fatal(err)
	}
	if keyMeta.Label != "approved-agent" {
		t.Fatalf("expected label override, got %q", keyMeta.Label)
	}

	// 5. Agent polls once and obtains CDP URL + Bearer token
	pickupBody := h.request(t, "GET", "/rooms/stable/agent/requests/"+created.RequestID, "", created.PollToken, http.StatusOK)
	var pickup struct {
		Status string `json:"status"`
		CDPURL string `json:"cdp_url"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(pickupBody, &pickup); err != nil {
		t.Fatal(err)
	}
	if pickup.Status != "approved" || pickup.Token == "" {
		t.Fatalf("unexpected pickup: %s", pickupBody)
	}

	// 6. Agent connects to CDP HTTP discovery & WebSocket using received Bearer token
	version := h.request(t, "GET", "/rooms/stable/json/version", "", pickup.Token, http.StatusOK)
	if !strings.Contains(string(version), "existing-chromium-original") {
		t.Fatalf("unexpected discovery: %s", version)
	}
	ws := h.socket(t, "/rooms/stable/devtools/browser/original", pickup.Token)
	command(t, ws, "original")

	// 7. Owner revokes key -> open WebSocket closes immediately
	h.request(t, "DELETE", "/manage/api/agent/rooms/stable/keys/"+keyMeta.KeyID, "", "", http.StatusNoContent)
	assertSocketClosed(t, ws)
	awaitUpstreamClosed(t, f)
	h.request(t, "GET", "/rooms/stable/json/version", "", pickup.Token, http.StatusUnauthorized)
}

func TestRequestTTLSlidingInheritOverrideAndPickupSync(t *testing.T) {
	h := newHarness(t, nil)

	// Invalid ttl_seconds, sliding, and unknown fields rejected with 400 (even for nonexistent room).
	for _, badBody := range []string{
		`{"ttl_seconds":0}`, `{"ttl_seconds":-1}`, `{"ttl_seconds":604801}`,
		`{"ttl_seconds":1.5}`, `{"ttl_seconds":"3600"}`, `{"ttl_seconds":null}`,
		`{"sliding":null}`, `{"sliding":"true"}`, `{"sliding":1}`,
		`{"unknown_field":true}`,
	} {
		h.request(t, "POST", "/rooms/stable/agent/requests", badBody, "", http.StatusBadRequest)
		h.request(t, "POST", "/rooms/nonexistent-room-check/agent/requests", badBody, "", http.StatusBadRequest)
	}

	// Anti-enumeration with valid max TTL and sliding on nonexistent room returns 201 without room lookup.
	h.rooms.mu.Lock()
	callsBefore := len(h.rooms.calls)
	h.rooms.mu.Unlock()
	ghost := h.createApproval(t, "nonexistent-room-check", `{"label":"probe","ttl_seconds":604800,"sliding":true}`)
	if ghost.RequestedTTLSeconds != 604800 || !ghost.RequestedSliding {
		t.Fatalf("unexpected ghost requested settings: %+v", ghost)
	}
	h.rooms.mu.Lock()
	callsAfter := len(h.rooms.calls)
	h.rooms.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatal("POST /rooms/{room}/agent/requests queried room existence")
	}

	// 1. Default request (omitted ttl_seconds/sliding) -> 3600, false
	defReq := h.createApproval(t, "stable", `{"label":"default-agent"}`)
	if defReq.RequestedTTLSeconds != 3600 || defReq.RequestedSliding {
		t.Fatalf("unexpected default request metadata: %+v", defReq)
	}

	// 2. Agent requests 8h + sliding=true; Owner approves with empty body -> inherits both!
	reqInherit := h.createApproval(t, "stable", `{"label":"inherit-agent","ttl_seconds":28800,"sliding":true}`)
	if reqInherit.RequestedTTLSeconds != 28800 || !reqInherit.RequestedSliding {
		t.Fatalf("unexpected requested values: %+v", reqInherit)
	}

	listBody := h.request(t, "GET", "/manage/api/agent/rooms/stable/requests", "", "", http.StatusOK)
	var listed struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(listBody, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Requests) != 2 {
		t.Fatalf("expected 2 pending requests, got %d", len(listed.Requests))
	}
	foundInherit := false
	for _, r := range listed.Requests {
		if r.RequestID == reqInherit.RequestID {
			foundInherit = true
			if r.RequestedTTLSeconds != 28800 || !r.RequestedSliding {
				t.Fatalf("pending list missing requested TTL/sliding: %+v", r)
			}
		}
	}
	if !foundInherit {
		t.Fatalf("inherit request not in pending list: %+v", listed.Requests)
	}

	approveInheritBody := h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+reqInherit.RequestID+"/approve", `{}`, "", http.StatusOK)
	var inheritedKey KeyMetadata
	if err := json.Unmarshal(approveInheritBody, &inheritedKey); err != nil {
		t.Fatal(err)
	}
	if inheritedKey.TTLSeconds != 28800 || !inheritedKey.Sliding {
		t.Fatalf("approve did not inherit requested TTL/sliding: %+v", inheritedKey)
	}
	if diff := inheritedKey.ExpiresAt.Sub(inheritedKey.CreatedAt); diff != 28800*time.Second {
		t.Fatalf("unexpected inherited expiry duration: %v", diff)
	}

	// Agent polls and sees ttl_seconds, sliding, and sliding renewal mention in instructions.
	pickupInheritBody := h.request(t, "GET", "/rooms/stable/agent/requests/"+reqInherit.RequestID, "", reqInherit.PollToken, http.StatusOK)
	var pickupInherit struct {
		Status       string    `json:"status"`
		TTLSeconds   int       `json:"ttl_seconds"`
		Sliding      bool      `json:"sliding"`
		ExpiresAt    time.Time `json:"expires_at"`
		Instructions string    `json:"instructions"`
	}
	if err := json.Unmarshal(pickupInheritBody, &pickupInherit); err != nil {
		t.Fatal(err)
	}
	if pickupInherit.Status != "approved" || pickupInherit.TTLSeconds != 28800 || !pickupInherit.Sliding {
		t.Fatalf("unexpected inherited pickup: %s", pickupInheritBody)
	}
	if !strings.Contains(pickupInherit.Instructions, "sliding renewal enabled") {
		t.Fatalf("pickup instructions did not mention sliding renewal: %s", pickupInherit.Instructions)
	}

	// 3. Owner overrides Agent's requested values on approve (900, false -> 604800, true).
	reqOverride := h.createApproval(t, "stable", `{"label":"override-agent","ttl_seconds":900,"sliding":false}`)
	approveOverrideBody := h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+reqOverride.RequestID+"/approve", `{"ttl_seconds":604800,"sliding":true}`, "", http.StatusOK)
	var overriddenKey KeyMetadata
	if err := json.Unmarshal(approveOverrideBody, &overriddenKey); err != nil {
		t.Fatal(err)
	}
	if overriddenKey.TTLSeconds != 604800 || !overriddenKey.Sliding {
		t.Fatalf("approve did not apply owner overrides: %+v", overriddenKey)
	}

	// 4. Before Agent picks up, Owner edits the active key via PATCH -> unconsumed pickup is synced!
	patchBody := h.request(t, "PATCH", "/manage/api/agent/rooms/stable/keys/"+overriddenKey.KeyID, `{"ttl_seconds":86400,"sliding":false}`, "", http.StatusOK)
	var patchedKey KeyMetadata
	if err := json.Unmarshal(patchBody, &patchedKey); err != nil {
		t.Fatal(err)
	}
	if patchedKey.TTLSeconds != 86400 || patchedKey.Sliding {
		t.Fatalf("unexpected patched key: %+v", patchedKey)
	}

	pickupSyncedBody := h.request(t, "GET", "/rooms/stable/agent/requests/"+reqOverride.RequestID, "", reqOverride.PollToken, http.StatusOK)
	var pickupSynced struct {
		Status       string    `json:"status"`
		TTLSeconds   int       `json:"ttl_seconds"`
		Sliding      bool      `json:"sliding"`
		ExpiresAt    time.Time `json:"expires_at"`
		Instructions string    `json:"instructions"`
	}
	if err := json.Unmarshal(pickupSyncedBody, &pickupSynced); err != nil {
		t.Fatal(err)
	}
	if pickupSynced.Status != "approved" || pickupSynced.TTLSeconds != 86400 || pickupSynced.Sliding || !pickupSynced.ExpiresAt.Equal(patchedKey.ExpiresAt) {
		t.Fatalf("unconsumed pickup was not synced after PATCH: pickup=%+v patched=%+v", pickupSynced, patchedKey)
	}
	if strings.Contains(pickupSynced.Instructions, "sliding renewal enabled") || !strings.Contains(pickupSynced.Instructions, "86400s, fixed") {
		t.Fatalf("pickup instructions were not regenerated after PATCH: %s", pickupSynced.Instructions)
	}
	if !strings.Contains(pickupSynced.Instructions, patchedKey.ExpiresAt.UTC().Format(time.RFC3339Nano)) {
		t.Fatalf("pickup instructions missing updated ExpiresAt: %s", pickupSynced.Instructions)
	}
}

func TestListAllPendingRequestsAcrossRoomsAndPruning(t *testing.T) {
	h := newHarness(t, nil)
	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	h.manager.approvals.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	first := h.createApproval(t, "stable", `{"label":"codex: check inbox"}`)
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	second := h.createApproval(t, "other", `{"label":"claude: review PR","ttl_seconds":28800,"sliding":true}`)

	// GET /manage/api/agent/requests returns both sorted by CreatedAt asc with Cache-Control: no-store and no poll_token.
	req, err := http.NewRequest("GET", h.server.URL+"/manage/api/agent/requests", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /manage/api/agent/requests failed: status=%d cc=%q body=%s", res.StatusCode, res.Header.Get("Cache-Control"), body)
	}
	if strings.Contains(string(body), first.PollToken) || strings.Contains(string(body), second.PollToken) || strings.Contains(string(body), "poll_token") {
		t.Fatalf("global pending list leaked poll_token: %s", body)
	}
	var listed struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Requests) != 2 {
		t.Fatalf("expected 2 global pending requests, got %d: %s", len(listed.Requests), body)
	}
	if listed.Requests[0].RequestID != first.RequestID || listed.Requests[0].RoomName != "stable" || listed.Requests[0].Label != "codex: check inbox" {
		t.Fatalf("unexpected first global pending request: %+v", listed.Requests[0])
	}
	if diff := listed.Requests[0].ExpiresAt.Sub(listed.Requests[0].CreatedAt); diff != 10*time.Minute {
		t.Fatalf("expected 10m pending TTL, got %v", diff)
	}
	if listed.Requests[1].RequestID != second.RequestID || listed.Requests[1].RoomName != "other" || listed.Requests[1].RequestedTTLSeconds != 28800 || !listed.Requests[1].RequestedSliding {
		t.Fatalf("unexpected second global pending request: %+v", listed.Requests[1])
	}

	// Advance clock by 8m30s (total 10m30s since first, 8m30s since second): first expires and is pruned, second remains!
	mu.Lock()
	now = now.Add(8*time.Minute + 30*time.Second)
	mu.Unlock()
	afterBody := h.request(t, "GET", "/manage/api/agent/requests", "", "", http.StatusOK)
	var after struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(afterBody, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Requests) != 1 || after.Requests[0].RequestID != second.RequestID {
		t.Fatalf("expected only second request to remain after 10m expiry of first, got %+v", after.Requests)
	}
}

func TestPollWaitDurationParsing(t *testing.T) {
	cases := []struct {
		query string
		want  time.Duration
	}{
		{"", 0},
		{"?wait=", 0},
		{"?wait=0", 0},
		{"?wait=-1", 0},
		{"?wait=-999", 0},
		{"?wait=abc", 0},
		{"?wait=1.5", 0},
		{"?wait=1", 1 * time.Second},
		{"?wait=25", 25 * time.Second},
		{"?wait=30", 30 * time.Second},
		{"?wait=31", 30 * time.Second},
		{"?wait=99999", 30 * time.Second},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "http://example.test/rooms/stable/agent/requests/req1"+tc.query, nil)
		if got := parsePollWaitDuration(req); got != tc.want {
			t.Errorf("parsePollWaitDuration(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}
}

func (h *harness) waitForWaiterCount(t *testing.T, requestID string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.manager.approvals.mu.Lock()
		rec := h.manager.approvals.records[requestID]
		got := 0
		if rec != nil {
			got = len(rec.waiters)
		}
		h.manager.approvals.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.manager.approvals.mu.Lock()
	rec := h.manager.approvals.records[requestID]
	got := 0
	if rec != nil {
		got = len(rec.waiters)
	}
	h.manager.approvals.mu.Unlock()
	t.Fatalf("timed out waiting for waiter count %d on %s (got %d)", want, requestID, got)
}

func TestPollLongPollingWakeupsLimitsAndClientCancel(t *testing.T) {
	h := newHarness(t, nil)
	// Use a dedicated HTTP client with a longer timeout than long-poll waits.
	longClient := &http.Client{Timeout: 35 * time.Second}

	doPoll := func(ctx context.Context, path, token string) (*http.Response, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.server.URL+path, nil)
		if err != nil {
			return nil, nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := longClient.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		return res, body, err
	}

	// 1. Immediate return for omitted, 0, negative, and non-integer wait + Cache-Control: no-store.
	created := h.createApproval(t, "stable", `{"label":"immediate-check"}`)
	pollBase := "/rooms/stable/agent/requests/" + created.RequestID
	for _, q := range []string{"", "?wait=", "?wait=0", "?wait=-5", "?wait=notanint"} {
		start := time.Now()
		res, body, err := doPoll(context.Background(), pollBase+q, created.PollToken)
		if err != nil {
			t.Fatalf("poll %q failed: %v", q, err)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("poll %q blocked unexpectedly for %v", q, elapsed)
		}
		if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), `"status":"pending"`) {
			t.Fatalf("poll %q unexpected response: status=%d cc=%q body=%s", q, res.StatusCode, res.Header.Get("Cache-Control"), body)
		}
	}

	// Unauthorized ?wait=25 fails immediately with 401 and Cache-Control: no-store.
	{
		start := time.Now()
		res, _, err := doPoll(context.Background(), pollBase+"?wait=25", "wrong-token")
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 200*time.Millisecond || res.StatusCode != http.StatusUnauthorized || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("unauthorized long-poll unexpected: status=%d cc=%q elapsed=%v", res.StatusCode, res.Header.Get("Cache-Control"), time.Since(start))
		}
	}

	// 2. Timeout (?wait=1) returns 200 pending with exact JSON and Cache-Control: no-store.
	{
		start := time.Now()
		res, body, err := doPoll(context.Background(), pollBase+"?wait=1", created.PollToken)
		if err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(start)
		if elapsed < 900*time.Millisecond || elapsed > 2500*time.Millisecond {
			t.Fatalf("?wait=1 elapsed %v, expected ~1s", elapsed)
		}
		if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("?wait=1 unexpected status=%d cc=%q body=%s", res.StatusCode, res.Header.Get("Cache-Control"), body)
		}
		var pendingResp struct {
			Status              string `json:"status"`
			RequestID           string `json:"request_id"`
			UserCode            string `json:"user_code"`
			PollIntervalSeconds int    `json:"poll_interval_seconds"`
		}
		if err := json.Unmarshal(body, &pendingResp); err != nil {
			t.Fatal(err)
		}
		if pendingResp.Status != "pending" || pendingResp.RequestID != created.RequestID || pendingResp.UserCode != created.UserCode || pendingResp.PollIntervalSeconds != pollIntervalSeconds {
			t.Fatalf("?wait=1 unexpected pending body: %s", body)
		}
	}

	// 3. Fast (<50ms) wakeup on approve + immediate return on already-consumed terminal state.
	{
		type pollOut struct {
			status int
			cc     string
			body   []byte
			doneAt time.Time
			err    error
		}
		outCh := make(chan pollOut, 1)
		go func() {
			res, body, err := doPoll(context.Background(), pollBase+"?wait=25", created.PollToken)
			o := pollOut{body: body, doneAt: time.Now(), err: err}
			if res != nil {
				o.status = res.StatusCode
				o.cc = res.Header.Get("Cache-Control")
			}
			outCh <- o
		}()
		h.waitForWaiterCount(t, created.RequestID, 1)

		approvedAt := time.Now()
		h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{}`, "", http.StatusOK)

		out := <-outCh
		if out.err != nil {
			t.Fatalf("approve long-poll failed: %v", out.err)
		}
		if latency := out.doneAt.Sub(approvedAt); latency > 50*time.Millisecond {
			t.Fatalf("approve wakeup latency %v exceeded 50ms", latency)
		}
		if out.status != http.StatusOK || out.cc != "no-store" || !strings.Contains(string(out.body), `"status":"approved"`) || !strings.Contains(string(out.body), `"token":"`) {
			t.Fatalf("unexpected approve wakeup response: status=%d cc=%q body=%s", out.status, out.cc, out.body)
		}

		// Already-consumed terminal state with ?wait=25 returns immediately with 410 consumed.
		start := time.Now()
		res, body, err := doPoll(context.Background(), pollBase+"?wait=25", created.PollToken)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 100*time.Millisecond || res.StatusCode != http.StatusGone || res.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), `"status":"consumed"`) {
			t.Fatalf("terminal consumed ?wait=25 unexpected: status=%d cc=%q elapsed=%v body=%s", res.StatusCode, res.Header.Get("Cache-Control"), time.Since(start), body)
		}
	}

	// 4. Already-approved terminal state with ?wait=25 returns immediately with one-time token pickup.
	{
		preApproved := h.createApproval(t, "stable", `{"label":"already-approved"}`)
		h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+preApproved.RequestID+"/approve", `{}`, "", http.StatusOK)
		start := time.Now()
		res, body, err := doPoll(context.Background(), "/rooms/stable/agent/requests/"+preApproved.RequestID+"?wait=25", preApproved.PollToken)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > 100*time.Millisecond || res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), `"status":"approved"`) || !strings.Contains(string(body), `"token":"`) {
			t.Fatalf("already-approved ?wait=25 unexpected: status=%d cc=%q elapsed=%v body=%s", res.StatusCode, res.Header.Get("Cache-Control"), time.Since(start), body)
		}
	}

	// 5. Fast (<50ms) wakeup on deny.
	{
		toDeny := h.createApproval(t, "stable", `{"label":"deny-waiter"}`)
		outCh := make(chan struct {
			status int
			cc     string
			body   []byte
			doneAt time.Time
			err    error
		}, 1)
		go func() {
			res, body, err := doPoll(context.Background(), "/rooms/stable/agent/requests/"+toDeny.RequestID+"?wait=25", toDeny.PollToken)
			o := struct {
				status int
				cc     string
				body   []byte
				doneAt time.Time
				err    error
			}{body: body, doneAt: time.Now(), err: err}
			if res != nil {
				o.status = res.StatusCode
				o.cc = res.Header.Get("Cache-Control")
			}
			outCh <- o
		}()
		h.waitForWaiterCount(t, toDeny.RequestID, 1)

		deniedAt := time.Now()
		h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+toDeny.RequestID+"/deny", "", "", http.StatusNoContent)

		out := <-outCh
		if out.err != nil {
			t.Fatalf("deny long-poll failed: %v", out.err)
		}
		if latency := out.doneAt.Sub(deniedAt); latency > 50*time.Millisecond {
			t.Fatalf("deny wakeup latency %v exceeded 50ms", latency)
		}
		if out.status != http.StatusOK || out.cc != "no-store" || !strings.Contains(string(out.body), `"status":"denied"`) {
			t.Fatalf("unexpected deny wakeup response: status=%d cc=%q body=%s", out.status, out.cc, out.body)
		}
	}

	// 6. Fast (<50ms) wakeup on cancel/withdraw (DELETE).
	{
		toCancel := h.createApproval(t, "stable", `{"label":"cancel-waiter"}`)
		outCh := make(chan struct {
			status int
			cc     string
			body   []byte
			doneAt time.Time
			err    error
		}, 1)
		go func() {
			res, body, err := doPoll(context.Background(), "/rooms/stable/agent/requests/"+toCancel.RequestID+"?wait=25", toCancel.PollToken)
			o := struct {
				status int
				cc     string
				body   []byte
				doneAt time.Time
				err    error
			}{body: body, doneAt: time.Now(), err: err}
			if res != nil {
				o.status = res.StatusCode
				o.cc = res.Header.Get("Cache-Control")
			}
			outCh <- o
		}()
		h.waitForWaiterCount(t, toCancel.RequestID, 1)

		cancelledAt := time.Now()
		h.request(t, "DELETE", "/rooms/stable/agent/requests/"+toCancel.RequestID, "", toCancel.PollToken, http.StatusOK)

		out := <-outCh
		if out.err != nil {
			t.Fatalf("cancel long-poll failed: %v", out.err)
		}
		if latency := out.doneAt.Sub(cancelledAt); latency > 50*time.Millisecond {
			t.Fatalf("cancel wakeup latency %v exceeded 50ms", latency)
		}
		if out.status != http.StatusGone || out.cc != "no-store" || !strings.Contains(string(out.body), `"status":"cancelled"`) {
			t.Fatalf("unexpected cancel wakeup response: status=%d cc=%q body=%s", out.status, out.cc, out.body)
		}
	}

	// 7. Fast wakeup on natural expiry while waiting in ?wait=25 (does NOT wait past expires_at).
	{
		h.manager.approvals.mu.Lock()
		origTTL := h.manager.approvals.requestTTL
		h.manager.approvals.requestTTL = 90 * time.Millisecond
		h.manager.approvals.mu.Unlock()

		toExpire := h.createApproval(t, "stable", `{"label":"expire-waiter"}`)

		h.manager.approvals.mu.Lock()
		h.manager.approvals.requestTTL = origTTL
		h.manager.approvals.mu.Unlock()

		res, body, err := doPoll(context.Background(), "/rooms/stable/agent/requests/"+toExpire.RequestID+"?wait=25", toExpire.PollToken)
		if err != nil {
			t.Fatalf("expire long-poll failed: %v", err)
		}
		if latency := time.Since(toExpire.ExpiresAt); latency > 50*time.Millisecond {
			t.Fatalf("expire wakeup latency past expires_at was %v, exceeded 50ms", latency)
		}
		if res.StatusCode != http.StatusGone || res.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body), `"status":"expired"`) {
			t.Fatalf("unexpected expire wakeup response: status=%d cc=%q body=%s", res.StatusCode, res.Header.Get("Cache-Control"), body)
		}
	}

	// 8. Max 2 concurrent waiters per request_id (3rd falls back immediately),
	//    client cancel frees slot, and 2 concurrent waiters on approve obey single-use pickup.
	{
		reqA := h.createApproval(t, "stable", `{"label":"concurrent-waiters"}`)
		reqB := h.createApproval(t, "stable", `{"label":"separate-request"}`)
		pathA := "/rooms/stable/agent/requests/" + reqA.RequestID + "?wait=25"
		pathB := "/rooms/stable/agent/requests/" + reqB.RequestID + "?wait=25"

		type waitResult struct {
			status int
			body   []byte
			err    error
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		res1Ch := make(chan waitResult, 1)
		go func() {
			res, body, err := doPoll(ctx1, pathA, reqA.PollToken)
			r := waitResult{body: body, err: err}
			if res != nil {
				r.status = res.StatusCode
			}
			res1Ch <- r
		}()
		h.waitForWaiterCount(t, reqA.RequestID, 1)

		res2Ch := make(chan waitResult, 1)
		go func() {
			res, body, err := doPoll(context.Background(), pathA, reqA.PollToken)
			r := waitResult{body: body, err: err}
			if res != nil {
				r.status = res.StatusCode
			}
			res2Ch <- r
		}()
		h.waitForWaiterCount(t, reqA.RequestID, 2)

		// 3rd concurrent waiter on reqA MUST fall back immediately to 200 pending!
		start3 := time.Now()
		res3, body3, err3 := doPoll(context.Background(), pathA, reqA.PollToken)
		if err3 != nil {
			t.Fatalf("3rd waiter failed: %v", err3)
		}
		if time.Since(start3) > 100*time.Millisecond || res3.StatusCode != http.StatusOK || res3.Header.Get("Cache-Control") != "no-store" || !strings.Contains(string(body3), `"status":"pending"`) {
			t.Fatalf("3rd waiter did not fall back immediately: status=%d cc=%q elapsed=%v body=%s", res3.StatusCode, res3.Header.Get("Cache-Control"), time.Since(start3), body3)
		}

		// A waiter on a different request_id (reqB) is unaffected by reqA's cap.
		ctxB, cancelB := context.WithCancel(context.Background())
		resBCh := make(chan waitResult, 1)
		go func() {
			res, body, err := doPoll(ctxB, pathB, reqB.PollToken)
			r := waitResult{body: body, err: err}
			if res != nil {
				r.status = res.StatusCode
			}
			resBCh <- r
		}()
		h.waitForWaiterCount(t, reqB.RequestID, 1)
		cancelB()
		<-resBCh
		h.waitForWaiterCount(t, reqB.RequestID, 0)

		// Cancelling waiter 1 frees its slot immediately!
		cancel1()
		<-res1Ch
		h.waitForWaiterCount(t, reqA.RequestID, 1)

		// Now a new waiter 4 CAN register and block in the freed slot.
		res4Ch := make(chan waitResult, 1)
		go func() {
			res, body, err := doPoll(context.Background(), pathA, reqA.PollToken)
			r := waitResult{body: body, err: err}
			if res != nil {
				r.status = res.StatusCode
			}
			res4Ch <- r
		}()
		h.waitForWaiterCount(t, reqA.RequestID, 2)

		// Approve reqA -> both waiter 2 and waiter 4 wake up; exactly ONE picks up token, the other gets 410 consumed!
		h.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+reqA.RequestID+"/approve", `{}`, "", http.StatusOK)
		r2 := <-res2Ch
		r4 := <-res4Ch
		if r2.err != nil || r4.err != nil {
			t.Fatalf("concurrent waiters returned errors: r2=%v r4=%v", r2.err, r4.err)
		}
		approvedCount, consumedCount := 0, 0
		for _, r := range []waitResult{r2, r4} {
			if r.status == http.StatusOK && strings.Contains(string(r.body), `"status":"approved"`) && strings.Contains(string(r.body), `"token":"`) {
				approvedCount++
			} else if r.status == http.StatusGone && strings.Contains(string(r.body), `"status":"consumed"`) && !strings.Contains(string(r.body), `"token":`) {
				consumedCount++
			} else {
				t.Fatalf("unexpected concurrent approve waiter result: status=%d body=%s", r.status, r.body)
			}
		}
		if approvedCount != 1 || consumedCount != 1 {
			t.Fatalf("expected exactly 1 approved pickup and 1 consumed, got approved=%d consumed=%d", approvedCount, consumedCount)
		}
		h.waitForWaiterCount(t, reqA.RequestID, 0)
	}
}

func TestRequestMetadataValidationAndSensitiveKeys(t *testing.T) {
	h := newHarness(t, nil)

	// 1. Non-object metadata values rejected with 400 (and anti-enumeration preserved on nonexistent rooms).
	h.rooms.mu.Lock()
	callsBefore := len(h.rooms.calls)
	h.rooms.mu.Unlock()
	for _, bad := range []string{
		`{"metadata":[]}`,
		`{"metadata":[1,2,3]}`,
		`{"metadata":"hello"}`,
		`{"metadata":123}`,
		`{"metadata":true}`,
		`{"metadata":false}`,
	} {
		h.request(t, "POST", "/rooms/stable/agent/requests", bad, "", http.StatusBadRequest)
		h.request(t, "POST", "/rooms/nonexistent-room-meta/agent/requests", bad, "", http.StatusBadRequest)
	}

	// 2. Forbidden sensitive keys rejected at top level, nested objects, and inside arrays.
	forbiddenKeys := []string{
		"poll_token", "POLL_TOKEN", "poll-token", "pollToken",
		"api_key", "API-KEY", "apiKey", "apikey",
		"token", "TOKEN",
		"secret", "SECRET",
		"password", "PASSWORD",
		"passwd", "PASSWD",
		"authorization", "Authorization",
		"cookie", "Cookie", "Set-Cookie",
		"access_token", "access-token", "accessToken",
		"refresh_token", "refresh-token", "refreshToken",
		"bearer", "Bearer",
		"private_key", "private-key", "privateKey",
		"client_secret", "client-secret", "clientSecret",
		"custom_token", "custom-token", "authToken",
		"webhook_secret", "webhook-secret", "mySecret",
		"signing_key", "signing-key", "sessionKey",
		"db_password", "db-password", "userPassword",
	}
	for _, key := range forbiddenKeys {
		topBody := fmt.Sprintf(`{"metadata":{%q:"x"}}`, key)
		h.request(t, "POST", "/rooms/stable/agent/requests", topBody, "", http.StatusBadRequest)

		nestedBody := fmt.Sprintf(`{"metadata":{"wake":{"nested":{%q:"x"}}}}`, key)
		h.request(t, "POST", "/rooms/stable/agent/requests", nestedBody, "", http.StatusBadRequest)

		arrayBody := fmt.Sprintf(`{"metadata":{"items":[{"ok":true},{%q:"x"}]}}`, key)
		h.request(t, "POST", "/rooms/stable/agent/requests", arrayBody, "", http.StatusBadRequest)
	}

	// 3. Size limit: 4097 bytes serialized metadata -> 400 Bad Request (NOT 413); exact 4096 bytes -> 201 Created.
	// Compact form of {"a":"<N x's>"} has length 8 + N bytes.
	over4K := `{"metadata":{"a":"` + strings.Repeat("x", maxMetadataBytes-8+1) + `"}}`
	h.request(t, "POST", "/rooms/stable/agent/requests", over4K, "", http.StatusBadRequest)

	h.rooms.mu.Lock()
	callsAfter := len(h.rooms.calls)
	h.rooms.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatal("invalid metadata requests queried room existence (enumeration leak)")
	}

	exact4K := `{"label":"exact-4k","metadata":{"a":"` + strings.Repeat("x", maxMetadataBytes-8) + `"}}`
	createdExact := h.createApproval(t, "stable", exact4K)
	if createdExact.RequestID == "" {
		t.Fatal("expected exact 4096-byte metadata to succeed")
	}

	// 4. Backward compatibility: omitted, null, and empty {} metadata all succeed and omit metadata in listing.
	rOmitted := h.createApproval(t, "stable", `{"label":"no-meta"}`)
	rNull := h.createApproval(t, "stable", `{"label":"null-meta","metadata":null}`)
	rEmpty := h.createApproval(t, "stable", `{"label":"empty-meta","metadata":{}}`)

	// 5. Innocent keys (including words like monkey and bare key) are allowed and stored intact.
	richMeta := `{
		"label":"rich-meta",
		"metadata":{
			"wake":{"kind":"callback","target":"room-1","channel":"ops","thread":"t-1","agent":"helper"},
			"sender":"user-1",
			"session_id":"sess-42",
			"callback":"https://example.test/cb",
			"source":"cli",
			"url":"https://example.test",
			"version":4,
			"ttl":300,
			"reason":"debugging",
			"label":"extra",
			"monkey":"allowed",
			"key":"routing-tag",
			"tags":["a","b"]
		}
	}`
	rRich := h.createApproval(t, "stable", richMeta)

	listBody := h.request(t, "GET", "/manage/api/agent/rooms/stable/requests", "", "", http.StatusOK)
	var listed struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}
	if err := json.Unmarshal(listBody, &listed); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]PendingRequestMetadata, len(listed.Requests))
	for _, item := range listed.Requests {
		byID[item.RequestID] = item
	}
	for _, id := range []string{rOmitted.RequestID, rNull.RequestID, rEmpty.RequestID} {
		if len(byID[id].Metadata) != 0 {
			t.Fatalf("expected empty/omitted metadata for %s, got %+v", id, byID[id].Metadata)
		}
	}
	if got := byID[rRich.RequestID].Metadata; got == nil || got["session_id"] != "sess-42" || got["monkey"] != "allowed" || got["key"] != "routing-tag" {
		t.Fatalf("rich metadata not stored intact: %+v", got)
	}
	wake, ok := byID[rRich.RequestID].Metadata["wake"].(map[string]any)
	if !ok || wake["kind"] != "callback" || wake["target"] != "room-1" {
		t.Fatalf("nested wake metadata missing: %+v", byID[rRich.RequestID].Metadata)
	}
}
