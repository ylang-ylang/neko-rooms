package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
