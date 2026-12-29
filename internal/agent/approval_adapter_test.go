package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/m1k1o/neko-rooms/internal/types"
)

type capturedHubEvent struct {
	Headers http.Header
	RawBody []byte
	Event   approvalEventEnvelope
}

type fakeApprovalHub struct {
	server    *httptest.Server
	secretKey []byte
	serviceID string
	mu        sync.Mutex
	events    []capturedHubEvent
	notify    chan capturedHubEvent
	delay     time.Duration
}

func newFakeApprovalHub(t *testing.T, secret, serviceID string) *fakeApprovalHub {
	t.Helper()
	key, err := decodeWebhookSecret(secret)
	if err != nil {
		t.Fatalf("decode test secret: %v", err)
	}
	hub := &fakeApprovalHub{
		secretKey: key,
		serviceID: serviceID,
		notify:    make(chan capturedHubEvent, 64),
	}
	hub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.mu.Lock()
		delay := hub.delay
		hub.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/events" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		if err := verifyWebhookRequest(
			hub.secretKey,
			time.Now().UTC(),
			r.Header.Get("webhook-id"),
			r.Header.Get("webhook-timestamp"),
			r.Header.Get("webhook-signature"),
			raw,
		); err != nil {
			http.Error(w, "invalid signature: "+err.Error(), http.StatusUnauthorized)
			return
		}
		var evt approvalEventEnvelope
		if err := json.Unmarshal(raw, &evt); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		rec := capturedHubEvent{
			Headers: r.Header.Clone(),
			RawBody: raw,
			Event:   evt,
		}
		hub.mu.Lock()
		hub.events = append(hub.events, rec)
		hub.mu.Unlock()
		select {
		case hub.notify <- rec:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true,"hub_request_id":"hub_req_test"}`))
	}))
	t.Cleanup(hub.server.Close)
	return hub
}

func (h *fakeApprovalHub) waitEvent(t *testing.T, wantType string, timeout time.Duration) capturedHubEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case evt := <-h.notify:
			if evt.Event.EventType == wantType {
				return evt
			}
		case <-deadline:
			h.mu.Lock()
			got := make([]string, 0, len(h.events))
			for _, e := range h.events {
				got = append(got, e.Event.EventType)
			}
			h.mu.Unlock()
			t.Fatalf("timed out waiting for hub event %q (received: %v)", wantType, got)
		}
	}
}

func (h *fakeApprovalHub) assertNoEvent(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case evt := <-h.notify:
		t.Fatalf("expected no hub event, but received %q: %s", evt.Event.EventType, string(evt.RawBody))
	case <-time.After(wait):
	}
}

type adapterHarness struct {
	manager   *Manager
	rooms     *fakeRooms
	server    *httptest.Server
	client    *http.Client
	hub       *fakeApprovalHub
	secretKey []byte
}

func newAdapterHarness(t *testing.T, publicURL, hubURL, serviceID, secret string) *adapterHarness {
	t.Helper()
	rooms := &fakeRooms{entries: map[string]types.RoomEntry{
		"stable": {Name: "stable", ID: "aaaaaaaaaaaa", Running: true},
		"other":  {Name: "other", ID: "cccccccccccc", Running: true},
	}}
	mgr, err := NewWithOptions(rooms, Options{
		PublicURL:            publicURL,
		AdminPathPrefix:      "/manage",
		ApprovalHubURL:       hubURL,
		ApprovalHubServiceID: serviceID,
		ApprovalHubSecret:    secret,
	})
	if err != nil {
		t.Fatalf("NewWithOptions failed: %v", err)
	}
	router := chi.NewRouter()
	router.Route("/manage/api", mgr.Mount)
	router.Route("/approval-adapter/v1", mgr.MountApprovalAdapter)
	router.Handle("/rooms/{roomName}/*", mgr)
	router.Handle("/rooms/{roomName}", mgr)
	srv := httptest.NewServer(router)
	t.Cleanup(func() {
		mgr.Shutdown()
		srv.Close()
	})
	var key []byte
	if secret != "" {
		key, _ = decodeWebhookSecret(secret)
	}
	return &adapterHarness{
		manager:   mgr,
		rooms:     rooms,
		server:    srv,
		client:    &http.Client{Timeout: 5 * time.Second},
		secretKey: key,
	}
}

func (h *adapterHarness) signedRequest(t *testing.T, method, path, body string, ts time.Time, extraSigPrefix string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, h.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	webhookID := randomPrefixedID("msg_")
	tsStr := strconv.FormatInt(ts.Unix(), 10)
	sig := signWebhookPayload(h.secretKey, webhookID, tsStr, []byte(body))
	if extraSigPrefix != "" {
		sig = extraSigPrefix + " " + sig
	}
	req.Header.Set("webhook-id", webhookID)
	req.Header.Set("webhook-timestamp", tsStr)
	req.Header.Set("webhook-signature", sig)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSplitRequesterAndPurpose(t *testing.T) {
	cases := []struct {
		label         string
		wantRequester string
		wantPurpose   string
	}{
		{"Bough-YlangsBot: 排查腾讯云", "Bough-YlangsBot", "排查腾讯云"},
		{"Bough-YlangsBot：排查腾讯云", "Bough-YlangsBot", "排查腾讯云"},
		{"Agent: task: detail", "Agent", "task: detail"},
		{"Codex Agent", "Codex Agent", "Browser room CDP access"},
		{"", "Agent", "Browser room CDP access"},
		{"   ", "Agent", "Browser room CDP access"},
		{": only purpose", "Agent", "only purpose"},
		{"OnlyAgent:", "OnlyAgent", "Browser room CDP access"},
	}
	for _, tc := range cases {
		req, purp := splitRequesterAndPurpose(tc.label)
		if req != tc.wantRequester || purp != tc.wantPurpose {
			t.Errorf("splitRequesterAndPurpose(%q) = (%q, %q), want (%q, %q)", tc.label, req, purp, tc.wantRequester, tc.wantPurpose)
		}
	}
}

func TestApprovalAdapterStartupValidationAndUnconfiguredFailClosed(t *testing.T) {
	rooms := &fakeRooms{entries: map[string]types.RoomEntry{
		"stable": {Name: "stable", ID: "aaaaaaaaaaaa", Running: true},
	}}

	// Invalid whsec_ base64 fails fast.
	if _, err := NewWithOptions(rooms, Options{
		ApprovalHubURL:    "https://hub.example.test",
		ApprovalHubSecret: "whsec_!!!invalid-base64!!!",
	}); err == nil {
		t.Fatal("expected error for invalid whsec_ base64")
	}

	// Empty whsec_ payload fails fast.
	if _, err := NewWithOptions(rooms, Options{
		ApprovalHubURL:    "https://hub.example.test",
		ApprovalHubSecret: "whsec_",
	}); err == nil {
		t.Fatal("expected error for empty whsec_ payload")
	}

	// Invalid hub URL fails fast.
	if _, err := NewWithOptions(rooms, Options{
		ApprovalHubURL:    "ftp://hub.example.test",
		ApprovalHubSecret: "raw-secret",
	}); err == nil {
		t.Fatal("expected error for non-http(s) hub URL")
	}

	// Unconfigured (missing secret or missing URL) fails closed with 404 JSON.
	for _, tc := range []struct {
		name   string
		url    string
		secret string
	}{
		{"both empty", "", ""},
		{"secret empty", "https://hub.example.test", ""},
		{"url empty", "", "whsec_" + base64.StdEncoding.EncodeToString([]byte("secret-bytes-1234"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdapterHarness(t, "https://neko.example.test/rooms/", tc.url, "neko", tc.secret)
			if h.manager.ApprovalAdapterEnabled() {
				t.Fatal("expected adapter disabled when unconfigured")
			}
			resp, err := h.client.Get(h.server.URL + "/approval-adapter/v1/requests?status=pending")
			if err != nil {
				t.Fatal(err)
			}
			raw := readBody(t, resp)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("expected 404 when unconfigured, got %d: %s", resp.StatusCode, raw)
			}
			if !strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
				t.Fatalf("expected JSON 404, got Content-Type=%q", resp.Header.Get("Content-Type"))
			}
			var body adapterErrorResponse
			if err := json.Unmarshal(raw, &body); err != nil || body.OK || body.Error != "NOT_FOUND" {
				t.Fatalf("unexpected 404 payload: %s", raw)
			}
		})
	}
}

func TestStandardWebhooksSignatureVerification(t *testing.T) {
	whsec := "whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	for _, tc := range []struct {
		name   string
		secret string
	}{
		{"whsec_base64", whsec},
		{"raw_utf8", "plain-utf8-shared-secret-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := newFakeApprovalHub(t, tc.secret, "neko")
			h := newAdapterHarness(t, "https://neko.example.test/rooms/", hub.server.URL, "neko", tc.secret)

			// Valid GET with empty body and multiple space-separated signatures.
			resp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "v1,bm90LWEtdmFsaWQtc2ln v2,ignored")
			raw := readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 with valid multi-sig GET, got %d: %s", resp.StatusCode, raw)
			}

			// Boundary ±300s accepted.
			resp = h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC().Add(-299*time.Second), "")
			readBody(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 within 300s window, got %d", resp.StatusCode)
			}

			// Stale timestamp (-301s) and future (+301s) rejected with 401.
			for _, offset := range []time.Duration{-305 * time.Second, 305 * time.Second} {
				resp = h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC().Add(offset), "")
				raw = readBody(t, resp)
				if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(raw), `"UNAUTHORIZED"`) {
					t.Fatalf("expected 401 UNAUTHORIZED for offset %v, got %d: %s", offset, resp.StatusCode, raw)
				}
			}

			// Missing headers -> 401.
			resp, err := h.client.Get(h.server.URL + "/approval-adapter/v1/requests?status=pending")
			if err != nil {
				t.Fatal(err)
			}
			raw = readBody(t, resp)
			if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(raw), `"UNAUTHORIZED"`) {
				t.Fatalf("expected 401 for missing headers, got %d: %s", resp.StatusCode, raw)
			}

			// Tampered invalid JSON body MUST fail with 401 BEFORE JSON parsing (never 400).
			req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/approval-adapter/v1/requests/req1/approve", strings.NewReader("{invalid-json-tampered"))
			webhookID := "msg_tamper"
			tsStr := strconv.FormatInt(time.Now().UTC().Unix(), 10)
			// Sign different body than sent.
			req.Header.Set("webhook-id", webhookID)
			req.Header.Set("webhook-timestamp", tsStr)
			req.Header.Set("webhook-signature", signWebhookPayload(h.secretKey, webhookID, tsStr, []byte(`{}`)))
			resp, err = h.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw = readBody(t, resp)
			if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(raw), `"UNAUTHORIZED"`) {
				t.Fatalf("expected 401 BEFORE JSON parse on tampered body, got %d: %s", resp.StatusCode, raw)
			}

			// Oversized body (> 16384 bytes) -> 413.
			bigBody := strings.Repeat("a", approvalAdapterMaxBodyBytes+100)
			resp = h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/req1/approve", bigBody, time.Now().UTC(), "")
			raw = readBody(t, resp)
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413 for oversized body, got %d: %s", resp.StatusCode, raw)
			}
		})
	}
}

func TestInboundAdapterEndpointsAndIdempotency(t *testing.T) {
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("adapter-endpoints-test-key-32byt"))
	hub := newFakeApprovalHub(t, secret, "neko")
	h := newAdapterHarness(t, "https://neko.example.test/rooms/", hub.server.URL, "neko", secret)

	// 1. Agent creates a pending request -> Hub receives request.created without poll_token.
	createResp, err := h.client.Post(
		h.server.URL+"/rooms/stable/agent/requests",
		"application/json",
		strings.NewReader(`{"label":"Bough-YlangsBot: 排查腾讯云","ttl_seconds":1800,"sliding":false}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	createRaw := readBody(t, createResp)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create request failed: %d %s", createResp.StatusCode, createRaw)
	}
	var created struct {
		RequestID string `json:"request_id"`
		UserCode  string `json:"user_code"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(createRaw, &created); err != nil {
		t.Fatal(err)
	}
	if !userCodeRegex.MatchString(created.UserCode) {
		t.Fatalf("unexpected user_code format: %q", created.UserCode)
	}

	createdEvt := hub.waitEvent(t, "request.created", 2*time.Second)
	if createdEvt.Headers.Get("x-approval-service") != "neko" {
		t.Fatalf("unexpected x-approval-service: %q", createdEvt.Headers.Get("x-approval-service"))
	}
	if strings.Contains(string(createdEvt.RawBody), created.PollToken) {
		t.Fatal("CRITICAL: poll_token leaked in request.created event")
	}
	if createdEvt.Event.Request == nil ||
		createdEvt.Event.Request.RequestID != created.RequestID ||
		createdEvt.Event.Request.RequesterLabel != "Bough-YlangsBot" ||
		createdEvt.Event.Request.Purpose != "排查腾讯云" ||
		createdEvt.Event.Request.ResourceLabel != "neko/stable" ||
		createdEvt.Event.Request.UserCode != created.UserCode ||
		len(createdEvt.Event.Request.Scopes) != 1 || createdEvt.Event.Request.Scopes[0] != "cdp" ||
		createdEvt.Event.Request.ServiceWebURL != "https://neko.example.test/manage/?agent=stable" {
		t.Fatalf("unexpected request.created payload: %s", createdEvt.RawBody)
	}

	// 2. GET /approval-adapter/v1/requests?status=pending lists the pending request without poll_token.
	listReqResp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "")
	listReqRaw := readBody(t, listReqResp)
	if listReqResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /requests failed: %d %s", listReqResp.StatusCode, listReqRaw)
	}
	if strings.Contains(string(listReqRaw), created.PollToken) {
		t.Fatal("CRITICAL: poll_token leaked in GET /requests")
	}
	var listedReqs struct {
		OK       bool                         `json:"ok"`
		Requests []adapterRequestEventPayload `json:"requests"`
	}
	if err := json.Unmarshal(listReqRaw, &listedReqs); err != nil || !listedReqs.OK || len(listedReqs.Requests) != 1 {
		t.Fatalf("unexpected GET /requests payload: %s", listReqRaw)
	}
	if listedReqs.Requests[0].Status != "pending" || listedReqs.Requests[0].RequesterLabel != "Bough-YlangsBot" || listedReqs.Requests[0].UserCode != created.UserCode {
		t.Fatalf("unexpected pending request item: %+v", listedReqs.Requests[0])
	}

	// 3. Invalid policy_override.ttl_seconds (null, 0, > max) -> 400 INVALID_POLICY.
	for _, badBody := range []string{
		`{"idempotency_key":"op:bad1","policy_override":{"ttl_seconds":null}}`,
		`{"idempotency_key":"op:bad2","policy_override":{"ttl_seconds":0}}`,
		`{"idempotency_key":"op:bad3","policy_override":{"ttl_seconds":604801}}`,
	} {
		resp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created.RequestID+"/approve", badBody, time.Now().UTC(), "")
		raw := readBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), `"INVALID_POLICY"`) {
			t.Fatalf("expected 400 INVALID_POLICY for %s, got %d: %s", badBody, resp.StatusCode, raw)
		}
	}

	// 4. Approve via Hub callback with policy_override -> 200 OK, NO echo event, NO secret token.
	approveBody := `{"actor":{"id":"u_1","label":"@owner","source":"hub_action"},"idempotency_key":"op:approve-1","policy_override":{"ttl_seconds":7200,"sliding":true}}`
	approveResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created.RequestID+"/approve", approveBody, time.Now().UTC(), "")
	approveRaw := readBody(t, approveResp)
	if approveResp.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: %d %s", approveResp.StatusCode, approveRaw)
	}
	var approved struct {
		OK        bool                `json:"ok"`
		Status    string              `json:"status"`
		RequestID string              `json:"request_id"`
		Grant     adapterGrantPayload `json:"grant"`
	}
	if err := json.Unmarshal(approveRaw, &approved); err != nil {
		t.Fatal(err)
	}
	if !approved.OK || approved.Status != "approved" || approved.RequestID != created.RequestID ||
		approved.Grant.GrantID == "" || approved.Grant.RequestID != created.RequestID ||
		approved.Grant.ResourceLabel != "neko/stable" || approved.Grant.RequesterLabel != "Bough-YlangsBot" ||
		approved.Grant.Purpose != "排查腾讯云" || approved.Grant.TTLSeconds != 7200 ||
		approved.Grant.Sliding == nil || !*approved.Grant.Sliding ||
		approved.Grant.Revocable == nil || !*approved.Grant.Revocable {
		t.Fatalf("unexpected approve response: %s", approveRaw)
	}
	// Hub-initiated approve must NOT echo request.resolved back to Hub.
	hub.assertNoEvent(t, 120*time.Millisecond)

	// 5. Retry approve with SAME idempotency_key -> returns EXACT cached 200 response!
	replayResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created.RequestID+"/approve", approveBody, time.Now().UTC(), "")
	replayRaw := readBody(t, replayResp)
	if replayResp.StatusCode != http.StatusOK || !bytes.Equal(replayRaw, approveRaw) {
		t.Fatalf("idempotency replay mismatch: status=%d got=%s want=%s", replayResp.StatusCode, replayRaw, approveRaw)
	}

	// 6. Approve again with DIFFERENT idempotency_key -> 409 ALREADY_RESOLVED.
	conflictResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created.RequestID+"/approve",
		`{"idempotency_key":"op:approve-2"}`, time.Now().UTC(), "")
	conflictRaw := readBody(t, conflictResp)
	if conflictResp.StatusCode != http.StatusConflict || !strings.Contains(string(conflictRaw), `"ALREADY_RESOLVED"`) {
		t.Fatalf("expected 409 ALREADY_RESOLVED, got %d: %s", conflictResp.StatusCode, conflictRaw)
	}

	// 7. Agent polls and picks up the bearer token; verify it was NOT leaked in approve response.
	pollReq, _ := http.NewRequest(http.MethodGet, h.server.URL+"/rooms/stable/agent/requests/"+created.RequestID, nil)
	pollReq.Header.Set("Authorization", "Bearer "+created.PollToken)
	pollResp, err := h.client.Do(pollReq)
	if err != nil {
		t.Fatal(err)
	}
	pollRaw := readBody(t, pollResp)
	if pollResp.StatusCode != http.StatusOK {
		t.Fatalf("agent poll failed: %d %s", pollResp.StatusCode, pollRaw)
	}
	var pickup struct {
		Status     string `json:"status"`
		KeyID      string `json:"key_id"`
		CDPURL     string `json:"cdp_url"`
		Token      string `json:"token"`
		TTLSeconds int    `json:"ttl_seconds"`
		Sliding    bool   `json:"sliding"`
	}
	if err := json.Unmarshal(pollRaw, &pickup); err != nil {
		t.Fatal(err)
	}
	if pickup.Status != "approved" || pickup.KeyID != approved.Grant.GrantID || pickup.Token == "" ||
		pickup.CDPURL != "https://neko.example.test/rooms/stable/" || pickup.TTLSeconds != 7200 || !pickup.Sliding {
		t.Fatalf("unexpected pickup response: %+v", pickup)
	}
	if strings.Contains(string(approveRaw), pickup.Token) {
		t.Fatal("CRITICAL: bearer token leaked in adapter approve response")
	}

	// 8. GET /approval-adapter/v1/grants?status=active lists the active grant with usage fields and NO token.
	listGrantsResp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/grants?status=active", "", time.Now().UTC(), "")
	listGrantsRaw := readBody(t, listGrantsResp)
	if listGrantsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /grants failed: %d %s", listGrantsResp.StatusCode, listGrantsRaw)
	}
	if strings.Contains(string(listGrantsRaw), pickup.Token) {
		t.Fatal("CRITICAL: bearer token leaked in GET /grants")
	}
	var listedGrants struct {
		OK     bool                  `json:"ok"`
		Grants []adapterGrantPayload `json:"grants"`
	}
	if err := json.Unmarshal(listGrantsRaw, &listedGrants); err != nil || !listedGrants.OK || len(listedGrants.Grants) != 1 {
		t.Fatalf("unexpected GET /grants payload: %s", listGrantsRaw)
	}
	if listedGrants.Grants[0].GrantID != approved.Grant.GrantID ||
		listedGrants.Grants[0].RequestID != created.RequestID ||
		listedGrants.Grants[0].AccessCount == nil || listedGrants.Grants[0].ActiveConnections == nil {
		t.Fatalf("unexpected grant item: %+v", listedGrants.Grants[0])
	}

	// 9. PATCH /approval-adapter/v1/grants/{grant_id}: invalid bodies -> 400 INVALID_POLICY.
	for _, badPatch := range []string{
		`{"idempotency_key":"op:p0"}`,
		`{"idempotency_key":"op:p1","ttl_seconds":null}`,
		`{"idempotency_key":"op:p2","ttl_seconds":0}`,
		`{"idempotency_key":"op:p3","ttl_seconds":604801}`,
	} {
		resp := h.signedRequest(t, http.MethodPatch, "/approval-adapter/v1/grants/"+approved.Grant.GrantID, badPatch, time.Now().UTC(), "")
		raw := readBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), `"INVALID_POLICY"`) {
			t.Fatalf("expected 400 INVALID_POLICY for PATCH %s, got %d: %s", badPatch, resp.StatusCode, raw)
		}
	}

	// 10. PATCH /approval-adapter/v1/grants/{grant_id} succeeds, replays identically, and does NOT echo grant.updated.
	patchBody := `{"actor":{"id":"u_1","label":"@owner","source":"hub_action"},"idempotency_key":"op:patch-1","ttl_seconds":86400,"sliding":false}`
	patchResp := h.signedRequest(t, http.MethodPatch, "/approval-adapter/v1/grants/"+approved.Grant.GrantID, patchBody, time.Now().UTC(), "")
	patchRaw := readBody(t, patchResp)
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH grant failed: %d %s", patchResp.StatusCode, patchRaw)
	}
	var patched struct {
		OK    bool                `json:"ok"`
		Grant adapterGrantPayload `json:"grant"`
	}
	if err := json.Unmarshal(patchRaw, &patched); err != nil || !patched.OK ||
		patched.Grant.TTLSeconds != 86400 || patched.Grant.Sliding == nil || *patched.Grant.Sliding {
		t.Fatalf("unexpected PATCH grant response: %s", patchRaw)
	}
	hub.assertNoEvent(t, 120*time.Millisecond)

	patchReplay := h.signedRequest(t, http.MethodPatch, "/approval-adapter/v1/grants/"+approved.Grant.GrantID, patchBody, time.Now().UTC(), "")
	patchReplayRaw := readBody(t, patchReplay)
	if patchReplay.StatusCode != http.StatusOK || !bytes.Equal(patchReplayRaw, patchRaw) {
		t.Fatalf("PATCH idempotency replay mismatch: status=%d got=%s want=%s", patchReplay.StatusCode, patchReplayRaw, patchRaw)
	}

	// 11. POST /approval-adapter/v1/grants/{grant_id}/revoke succeeds, replays identically, does NOT echo grant.revoked.
	revokeBody := `{"actor":{"id":"u_1","label":"@owner","source":"hub_action"},"idempotency_key":"op:revoke-1","reason":"done"}`
	revokeResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/grants/"+approved.Grant.GrantID+"/revoke", revokeBody, time.Now().UTC(), "")
	revokeRaw := readBody(t, revokeResp)
	if revokeResp.StatusCode != http.StatusOK || !strings.Contains(string(revokeRaw), `"status":"revoked"`) {
		t.Fatalf("revoke grant failed: %d %s", revokeResp.StatusCode, revokeRaw)
	}
	hub.assertNoEvent(t, 120*time.Millisecond)

	// Replay revoke -> cached 200.
	revokeReplay := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/grants/"+approved.Grant.GrantID+"/revoke", revokeBody, time.Now().UTC(), "")
	revokeReplayRaw := readBody(t, revokeReplay)
	if revokeReplay.StatusCode != http.StatusOK || !bytes.Equal(revokeReplayRaw, revokeRaw) {
		t.Fatalf("revoke idempotency replay mismatch: status=%d got=%s want=%s", revokeReplay.StatusCode, revokeReplayRaw, revokeRaw)
	}

	// Different idempotency_key on revoked grant -> 404 NOT_FOUND.
	revokeAgain := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/grants/"+approved.Grant.GrantID+"/revoke",
		`{"idempotency_key":"op:revoke-2"}`, time.Now().UTC(), "")
	revokeAgainRaw := readBody(t, revokeAgain)
	if revokeAgain.StatusCode != http.StatusNotFound || !strings.Contains(string(revokeAgainRaw), `"NOT_FOUND"`) {
		t.Fatalf("expected 404 NOT_FOUND on second revoke, got %d: %s", revokeAgain.StatusCode, revokeAgainRaw)
	}

	// Token is immediately rejected on /agent/me.
	meReq, _ := http.NewRequest(http.MethodGet, h.server.URL+"/rooms/stable/agent/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+pickup.Token)
	meResp, err := h.client.Do(meReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, meResp)
	if meResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected revoked token to get 401, got %d", meResp.StatusCode)
	}

	// 12. Deny flow + idempotency + 409/410/404.
	create2Resp, err := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"bot2: check"}`))
	if err != nil {
		t.Fatal(err)
	}
	var created2 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(readBody(t, create2Resp), &created2); err != nil {
		t.Fatal(err)
	}
	hub.waitEvent(t, "request.created", 2*time.Second)

	denyBody := `{"actor":{"id":"u_1","label":"@owner","source":"hub_action"},"idempotency_key":"op:deny-1","reason":"nope"}`
	denyResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created2.RequestID+"/deny", denyBody, time.Now().UTC(), "")
	denyRaw := readBody(t, denyResp)
	if denyResp.StatusCode != http.StatusOK || !strings.Contains(string(denyRaw), `"status":"denied"`) {
		t.Fatalf("deny failed: %d %s", denyResp.StatusCode, denyRaw)
	}
	hub.assertNoEvent(t, 120*time.Millisecond)

	// Replay deny -> cached 200.
	denyReplay := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created2.RequestID+"/deny", denyBody, time.Now().UTC(), "")
	denyReplayRaw := readBody(t, denyReplay)
	if denyReplay.StatusCode != http.StatusOK || !bytes.Equal(denyReplayRaw, denyRaw) {
		t.Fatalf("deny replay mismatch: status=%d got=%s want=%s", denyReplay.StatusCode, denyReplayRaw, denyRaw)
	}
	// Different idempotency_key -> 409.
	denyConflict := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created2.RequestID+"/deny", `{"idempotency_key":"op:deny-2"}`, time.Now().UTC(), "")
	readBody(t, denyConflict)
	if denyConflict.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on already-denied request, got %d", denyConflict.StatusCode)
	}
	// Unknown request -> 404.
	notFound := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/does-not-exist/deny", `{"idempotency_key":"op:nf"}`, time.Now().UTC(), "")
	readBody(t, notFound)
	if notFound.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown request, got %d", notFound.StatusCode)
	}
}

func TestOutboundEventsLifecycleAndTimers(t *testing.T) {
	secret := "outbound-events-test-secret"
	hub := newFakeApprovalHub(t, secret, "neko-svc")
	h := newAdapterHarness(t, "https://neko.example.test/rooms/", hub.server.URL, "neko-svc", secret)

	// 1. Create -> PATCH (request.updated) -> Local Web UI Approve (request.resolved) -> Web UI PATCH (grant.updated) -> Agent PATCH /agent/me (grant.updated) -> Web UI DELETE (grant.revoked).
	createResp, err := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"botA: initial","ttl_seconds":3600,"sliding":false}`))
	if err != nil {
		t.Fatal(err)
	}
	var req1 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(readBody(t, createResp), &req1); err != nil {
		t.Fatal(err)
	}
	evt := hub.waitEvent(t, "request.created", 2*time.Second)
	if evt.Headers.Get("x-approval-service") != "neko-svc" {
		t.Fatalf("unexpected service header: %q", evt.Headers.Get("x-approval-service"))
	}

	patchReq, _ := http.NewRequest(http.MethodPatch, h.server.URL+"/rooms/stable/agent/requests/"+req1.RequestID,
		strings.NewReader(`{"label":"botA: updated purpose","ttl_seconds":7200,"sliding":true}`))
	patchReq.Header.Set("Authorization", "Bearer "+req1.PollToken)
	patchResp, err := h.client.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, patchResp)
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH pending request failed: %d", patchResp.StatusCode)
	}
	updEvt := hub.waitEvent(t, "request.updated", 2*time.Second)
	if updEvt.Event.Request == nil || updEvt.Event.Request.Purpose != "updated purpose" || updEvt.Event.Request.RequestedTTLSeconds != 7200 {
		t.Fatalf("unexpected request.updated event: %s", updEvt.RawBody)
	}
	if strings.Contains(string(updEvt.RawBody), req1.PollToken) {
		t.Fatal("poll_token leaked in request.updated")
	}

	// Local Web UI Approve -> request.resolved (approved, web-admin, includes grant without token).
	webApproveResp, err := h.client.Post(h.server.URL+"/manage/api/agent/rooms/stable/requests/"+req1.RequestID+"/approve", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var keyMeta KeyMetadata
	if err := json.Unmarshal(readBody(t, webApproveResp), &keyMeta); err != nil {
		t.Fatal(err)
	}
	resEvt := hub.waitEvent(t, "request.resolved", 2*time.Second)
	if resEvt.Event.Request == nil || resEvt.Event.Request.Status != "approved" || resEvt.Event.Request.ResolvedBy != "web-admin" ||
		resEvt.Event.Grant == nil || resEvt.Event.Grant.GrantID != keyMeta.KeyID || resEvt.Event.Grant.RequestID != req1.RequestID {
		t.Fatalf("unexpected web-approve request.resolved event: %s", resEvt.RawBody)
	}

	// Pick up token to verify zero secret leak and test PATCH /agent/me.
	pollReq, _ := http.NewRequest(http.MethodGet, h.server.URL+"/rooms/stable/agent/requests/"+req1.RequestID, nil)
	pollReq.Header.Set("Authorization", "Bearer "+req1.PollToken)
	pollResp, _ := h.client.Do(pollReq)
	var pickup struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(readBody(t, pollResp), &pickup)
	if strings.Contains(string(resEvt.RawBody), pickup.Token) {
		t.Fatal("CRITICAL: bearer token leaked in request.resolved event")
	}

	// Local Web UI PATCH key -> grant.updated.
	webPatchReq, _ := http.NewRequest(http.MethodPatch, h.server.URL+"/manage/api/agent/rooms/stable/keys/"+keyMeta.KeyID, strings.NewReader(`{"ttl_seconds":28800,"sliding":false}`))
	webPatchResp, err := h.client.Do(webPatchReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, webPatchResp)
	if webPatchResp.StatusCode != http.StatusOK {
		t.Fatalf("web PATCH key failed: %d", webPatchResp.StatusCode)
	}
	grantUpd1 := hub.waitEvent(t, "grant.updated", 2*time.Second)
	if grantUpd1.Event.Grant == nil || grantUpd1.Event.Grant.TTLSeconds != 28800 || grantUpd1.Event.Grant.RequestID != req1.RequestID {
		t.Fatalf("unexpected web grant.updated event: %s", grantUpd1.RawBody)
	}

	// Agent PATCH /rooms/stable/agent/me -> grant.updated.
	mePatchReq, _ := http.NewRequest(http.MethodPatch, h.server.URL+"/rooms/stable/agent/me", strings.NewReader(`{"label":"botA: new task"}`))
	mePatchReq.Header.Set("Authorization", "Bearer "+pickup.Token)
	mePatchResp, err := h.client.Do(mePatchReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, mePatchResp)
	if mePatchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /agent/me failed: %d", mePatchResp.StatusCode)
	}
	grantUpd2 := hub.waitEvent(t, "grant.updated", 2*time.Second)
	if grantUpd2.Event.Grant == nil || grantUpd2.Event.Grant.Purpose != "new task" {
		t.Fatalf("unexpected agent/me grant.updated event: %s", grantUpd2.RawBody)
	}
	if strings.Contains(string(grantUpd2.RawBody), pickup.Token) {
		t.Fatal("CRITICAL: bearer token leaked in grant.updated event")
	}

	// Local Web UI DELETE key -> grant.revoked (revoked, web-admin).
	webDelReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/manage/api/agent/rooms/stable/keys/"+keyMeta.KeyID, nil)
	webDelResp, err := h.client.Do(webDelReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, webDelResp)
	if webDelResp.StatusCode != http.StatusNoContent {
		t.Fatalf("web DELETE key failed: %d", webDelResp.StatusCode)
	}
	revEvt := hub.waitEvent(t, "grant.revoked", 2*time.Second)
	if revEvt.Event.Grant == nil || revEvt.Event.Grant.Status != "revoked" || revEvt.Event.Grant.RevokedBy != "web-admin" {
		t.Fatalf("unexpected grant.revoked event: %s", revEvt.RawBody)
	}

	// 2. Local Web UI Deny -> request.resolved (denied, web-admin).
	c2, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"botB: deny me"}`))
	var req2 struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(readBody(t, c2), &req2)
	hub.waitEvent(t, "request.created", 2*time.Second)
	d2, _ := h.client.Post(h.server.URL+"/manage/api/agent/rooms/stable/requests/"+req2.RequestID+"/deny", "application/json", nil)
	readBody(t, d2)
	denyEvt := hub.waitEvent(t, "request.resolved", 2*time.Second)
	if denyEvt.Event.Request == nil || denyEvt.Event.Request.Status != "denied" || denyEvt.Event.Request.ResolvedBy != "web-admin" {
		t.Fatalf("unexpected web-deny event: %s", denyEvt.RawBody)
	}

	// 3. Agent withdraw DELETE -> request.resolved (cancelled, requester).
	c3, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"botC: cancel me"}`))
	var req3 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	_ = json.Unmarshal(readBody(t, c3), &req3)
	hub.waitEvent(t, "request.created", 2*time.Second)
	delReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/rooms/stable/agent/requests/"+req3.RequestID, nil)
	delReq.Header.Set("Authorization", "Bearer "+req3.PollToken)
	delResp, _ := h.client.Do(delReq)
	readBody(t, delResp)
	cancelEvt := hub.waitEvent(t, "request.resolved", 2*time.Second)
	if cancelEvt.Event.Request == nil || cancelEvt.Event.Request.Status != "cancelled" || cancelEvt.Event.Request.ResolvedBy != "requester" {
		t.Fatalf("unexpected cancel event: %s", cancelEvt.RawBody)
	}

	// 4. Pending request expiry timer fires promptly -> request.resolved (expired, system), AND Hub approve returns 410 EXPIRED!
	h.manager.approvals.mu.Lock()
	h.manager.approvals.requestTTL = 120 * time.Millisecond
	h.manager.approvals.mu.Unlock()
	c4, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"botD: expire me"}`))
	var req4 struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(readBody(t, c4), &req4)
	hub.waitEvent(t, "request.created", 2*time.Second)
	expReqEvt := hub.waitEvent(t, "request.resolved", 2*time.Second)
	if expReqEvt.Event.Request == nil || expReqEvt.Event.Request.RequestID != req4.RequestID ||
		expReqEvt.Event.Request.Status != "expired" || expReqEvt.Event.Request.ResolvedBy != "system" {
		t.Fatalf("unexpected pending-expiry event: %s", expReqEvt.RawBody)
	}
	goneResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+req4.RequestID+"/approve", `{"idempotency_key":"op:gone"}`, time.Now().UTC(), "")
	goneRaw := readBody(t, goneResp)
	if goneResp.StatusCode != http.StatusGone || !strings.Contains(string(goneRaw), `"EXPIRED"`) {
		t.Fatalf("expected 410 EXPIRED on expired request, got %d: %s", goneResp.StatusCode, goneRaw)
	}

	// 5. Grant expiry timer fires promptly -> grant.revoked (expired, system).
	h.manager.approvals.mu.Lock()
	h.manager.approvals.requestTTL = defaultRequestTTL
	h.manager.approvals.mu.Unlock()
	c5, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"botE: short grant","ttl_seconds":1}`))
	var req5 struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(readBody(t, c5), &req5)
	hub.waitEvent(t, "request.created", 2*time.Second)
	app5 := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+req5.RequestID+"/approve", `{"idempotency_key":"op:short"}`, time.Now().UTC(), "")
	var app5Body struct {
		Grant adapterGrantPayload `json:"grant"`
	}
	_ = json.Unmarshal(readBody(t, app5), &app5Body)
	expGrantEvt := hub.waitEvent(t, "grant.revoked", 3*time.Second)
	if expGrantEvt.Event.Grant == nil || expGrantEvt.Event.Grant.GrantID != app5Body.Grant.GrantID ||
		expGrantEvt.Event.Grant.Status != "expired" || expGrantEvt.Event.Grant.RevokedBy != "system" {
		t.Fatalf("unexpected grant-expiry event: %s", expGrantEvt.RawBody)
	}
}

func TestOutboundPusherNonBlockingWhenHubSlowAndNoEventsOnShutdown(t *testing.T) {
	secret := "slow-hub-secret"
	hub := newFakeApprovalHub(t, secret, "neko")
	hub.mu.Lock()
	hub.delay = 1500 * time.Millisecond
	hub.mu.Unlock()

	h := newAdapterHarness(t, "", hub.server.URL, "neko", secret)

	// Request creation must return immediately even when Hub is slow, and GET /requests must not panic when publicURL == nil!
	start := time.Now()
	resp, err := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"fast-agent: task"}`))
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	var created struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(readBody(t, resp), &created); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.StatusCode)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("request creation blocked on slow Hub (%v)", elapsed)
	}

	// GET /requests with nil publicURL must succeed and use captured approvalURL without panicking.
	listResp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "")
	listRaw := readBody(t, listResp)
	if listResp.StatusCode != http.StatusOK || !strings.Contains(string(listRaw), "/manage/?agent=stable") {
		t.Fatalf("GET /requests without publicURL failed: %d %s", listResp.StatusCode, listRaw)
	}

	// Approve via Hub so an active grant exists, then shut down gracefully:
	// Shutdown must NOT emit grant.revoked for the active grant!
	appResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+created.RequestID+"/approve", `{"idempotency_key":"op:s1"}`, time.Now().UTC(), "")
	readBody(t, appResp)
	if appResp.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: %d", appResp.StatusCode)
	}

	hub.mu.Lock()
	hub.delay = 0
	hub.mu.Unlock()
	h.manager.Shutdown()

	hub.mu.Lock()
	defer hub.mu.Unlock()
	for _, evt := range hub.events {
		if evt.Event.EventType == "grant.revoked" {
			t.Fatalf("graceful shutdown must not emit grant.revoked: %s", evt.RawBody)
		}
	}
}

type recordedOutboundAttempt struct {
	WebhookID        string
	WebhookTimestamp string
	WebhookSignature string
	ServiceHeader    string
	RawBody          []byte
	Event            approvalEventEnvelope
}

func TestOutboundPusherRetryOnTimeout5xxAnd429PreservesEventID(t *testing.T) {
	if approvalEventHTTPTimeout != 10*time.Second {
		t.Fatalf("expected default approvalEventHTTPTimeout=10s, got %v", approvalEventHTTPTimeout)
	}
	if approvalEventMaxAttempts != 3 {
		t.Fatalf("expected default approvalEventMaxAttempts=3, got %d", approvalEventMaxAttempts)
	}

	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("retry-test-webhook-secret-32byte"))
	secretKey, err := decodeWebhookSecret(secret)
	if err != nil {
		t.Fatalf("decode test secret: %v", err)
	}

	t.Run("timeout_then_202", func(t *testing.T) {
		var mu sync.Mutex
		var attempts []recordedOutboundAttempt
		delivered := make(chan struct{}, 1)

		var clockMu sync.Mutex
		baseTime := time.Now().UTC().Truncate(time.Second)
		tick := int64(0)
		advancingNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			tVal := baseTime.Add(time.Duration(tick) * time.Second)
			tick++
			return tVal
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read error", http.StatusBadRequest)
				return
			}
			var evt approvalEventEnvelope
			if err := json.Unmarshal(raw, &evt); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			rec := recordedOutboundAttempt{
				WebhookID:        r.Header.Get("webhook-id"),
				WebhookTimestamp: r.Header.Get("webhook-timestamp"),
				WebhookSignature: r.Header.Get("webhook-signature"),
				ServiceHeader:    r.Header.Get("x-approval-service"),
				RawBody:          raw,
				Event:            evt,
			}
			mu.Lock()
			attempts = append(attempts, rec)
			attemptNum := len(attempts)
			mu.Unlock()

			if attemptNum == 1 {
				// Exceed pusher per-attempt timeout on attempt 1.
				select {
				case <-time.After(250 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}

			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true}`))
			select {
			case delivered <- struct{}{}:
			default:
			}
		}))
		defer srv.Close()

		pusher := newApprovalEventPusher(approvalAdapterConfig{
			hubBaseURL: srv.URL,
			eventsURL:  srv.URL + "/v1/events",
			serviceID:  "neko",
			secretKey:  secretKey,
			httpClient: &http.Client{},
		}, advancingNow)
		pusher.setDeliveryPolicy(50*time.Millisecond, 3, []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}, time.Second)
		defer pusher.shutdown()

		eventID := randomPrefixedID("evt_")
		pusher.enqueue(approvalEventEnvelope{
			EventID:    eventID,
			EventType:  "request.created",
			OccurredAt: baseTime.Format(time.RFC3339),
			Request:    &adapterRequestEventPayload{RequestID: "req_timeout_1"},
		})

		select {
		case <-delivered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for retry delivery after timeout")
		}
		pusher.shutdown()

		mu.Lock()
		defer mu.Unlock()
		if len(attempts) != 2 {
			t.Fatalf("expected 2 attempts (timeout + retry), got %d", len(attempts))
		}
		if attempts[0].Event.EventID != eventID || attempts[1].Event.EventID != eventID {
			t.Fatalf("event_id changed across retry: got %q and %q, want %q", attempts[0].Event.EventID, attempts[1].Event.EventID, eventID)
		}
		if !bytes.Equal(attempts[0].RawBody, attempts[1].RawBody) {
			t.Fatalf("raw JSON body changed across retry:\n  attempt 1: %s\n  attempt 2: %s", attempts[0].RawBody, attempts[1].RawBody)
		}
		if attempts[0].WebhookID == attempts[1].WebhookID {
			t.Fatalf("expected fresh webhook-id on retry, both were %q", attempts[0].WebhookID)
		}
		if attempts[0].WebhookTimestamp == attempts[1].WebhookTimestamp {
			t.Fatalf("expected fresh webhook-timestamp on retry, both were %q", attempts[0].WebhookTimestamp)
		}
		for i, a := range attempts {
			tsInt, err := strconv.ParseInt(a.WebhookTimestamp, 10, 64)
			if err != nil {
				t.Fatalf("attempt %d invalid timestamp %q: %v", i+1, a.WebhookTimestamp, err)
			}
			if err := verifyWebhookRequest(secretKey, time.Unix(tsInt, 0).UTC(), a.WebhookID, a.WebhookTimestamp, a.WebhookSignature, a.RawBody); err != nil {
				t.Fatalf("attempt %d signature verification failed: %v", i+1, err)
			}
		}
	})

	t.Run("503_then_429_then_202", func(t *testing.T) {
		var mu sync.Mutex
		var attempts []recordedOutboundAttempt
		delivered := make(chan struct{}, 1)

		var clockMu sync.Mutex
		baseTime := time.Now().UTC().Truncate(time.Second)
		tick := int64(0)
		advancingNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			tVal := baseTime.Add(time.Duration(tick) * time.Second)
			tick++
			return tVal
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read error", http.StatusBadRequest)
				return
			}
			var evt approvalEventEnvelope
			if err := json.Unmarshal(raw, &evt); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			rec := recordedOutboundAttempt{
				WebhookID:        r.Header.Get("webhook-id"),
				WebhookTimestamp: r.Header.Get("webhook-timestamp"),
				WebhookSignature: r.Header.Get("webhook-signature"),
				ServiceHeader:    r.Header.Get("x-approval-service"),
				RawBody:          raw,
				Event:            evt,
			}
			mu.Lock()
			attempts = append(attempts, rec)
			attemptNum := len(attempts)
			mu.Unlock()

			switch attemptNum {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"ok":true}`))
				select {
				case delivered <- struct{}{}:
				default:
				}
			}
		}))
		defer srv.Close()

		pusher := newApprovalEventPusher(approvalAdapterConfig{
			hubBaseURL: srv.URL,
			eventsURL:  srv.URL + "/v1/events",
			serviceID:  "neko",
			secretKey:  secretKey,
			httpClient: &http.Client{},
		}, advancingNow)
		pusher.setDeliveryPolicy(500*time.Millisecond, 3, []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}, time.Second)
		defer pusher.shutdown()

		eventID := randomPrefixedID("evt_")
		pusher.enqueue(approvalEventEnvelope{
			EventID:    eventID,
			EventType:  "request.resolved",
			OccurredAt: baseTime.Format(time.RFC3339),
			Request:    &adapterRequestEventPayload{RequestID: "req_503_429", Status: "approved"},
		})

		select {
		case <-delivered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for delivery on attempt 3")
		}
		pusher.shutdown()

		mu.Lock()
		defer mu.Unlock()
		if len(attempts) != 3 {
			t.Fatalf("expected 3 attempts (503 -> 429 -> 202), got %d", len(attempts))
		}
		seenIDs := make(map[string]bool)
		seenTS := make(map[string]bool)
		for i, a := range attempts {
			if a.Event.EventID != eventID {
				t.Fatalf("attempt %d event_id=%q, want %q", i+1, a.Event.EventID, eventID)
			}
			if !bytes.Equal(a.RawBody, attempts[0].RawBody) {
				t.Fatalf("attempt %d raw body diverged from attempt 1", i+1)
			}
			if seenIDs[a.WebhookID] {
				t.Fatalf("attempt %d reused webhook-id %q", i+1, a.WebhookID)
			}
			seenIDs[a.WebhookID] = true
			if seenTS[a.WebhookTimestamp] {
				t.Fatalf("attempt %d reused webhook-timestamp %q", i+1, a.WebhookTimestamp)
			}
			seenTS[a.WebhookTimestamp] = true
			tsInt, err := strconv.ParseInt(a.WebhookTimestamp, 10, 64)
			if err != nil {
				t.Fatalf("attempt %d invalid timestamp %q: %v", i+1, a.WebhookTimestamp, err)
			}
			if err := verifyWebhookRequest(secretKey, time.Unix(tsInt, 0).UTC(), a.WebhookID, a.WebhookTimestamp, a.WebhookSignature, a.RawBody); err != nil {
				t.Fatalf("attempt %d signature verification failed: %v", i+1, err)
			}
		}
	})

	t.Run("bounded_retries_on_persistent_503", func(t *testing.T) {
		var mu sync.Mutex
		count := 0
		attemptCh := make(chan int, 10)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			count++
			n := count
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			attemptCh <- n
		}))
		defer srv.Close()

		pusher := newApprovalEventPusher(approvalAdapterConfig{
			hubBaseURL: srv.URL,
			eventsURL:  srv.URL + "/v1/events",
			serviceID:  "neko",
			secretKey:  secretKey,
			httpClient: &http.Client{},
		}, nil)
		pusher.setDeliveryPolicy(500*time.Millisecond, 3, []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}, time.Second)
		defer pusher.shutdown()

		pusher.enqueue(approvalEventEnvelope{
			EventID:    randomPrefixedID("evt_"),
			EventType:  "grant.revoked",
			OccurredAt: time.Now().UTC().Format(time.RFC3339),
		})

		for want := 1; want <= 3; want++ {
			select {
			case got := <-attemptCh:
				if got != want {
					t.Fatalf("unexpected attempt sequence: got %d, want %d", got, want)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for attempt %d", want)
			}
		}
		select {
		case extra := <-attemptCh:
			t.Fatalf("expected retries to stop after 3 attempts, got attempt %d", extra)
		case <-time.After(60 * time.Millisecond):
		}
	})
}

func TestOutboundPusherDoesNotRetryOnNon429ClientErrors(t *testing.T) {
	secretKey := []byte("non-retryable-client-error-secret")
	for _, statusCode := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		t.Run(strconv.Itoa(statusCode), func(t *testing.T) {
			var mu sync.Mutex
			count := 0
			attemptCh := make(chan int, 4)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				mu.Lock()
				count++
				n := count
				mu.Unlock()
				w.WriteHeader(statusCode)
				attemptCh <- n
			}))
			defer srv.Close()

			pusher := newApprovalEventPusher(approvalAdapterConfig{
				hubBaseURL: srv.URL,
				eventsURL:  srv.URL + "/v1/events",
				serviceID:  "neko",
				secretKey:  secretKey,
				httpClient: &http.Client{},
			}, nil)
			pusher.setDeliveryPolicy(500*time.Millisecond, 3, []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}, time.Second)
			defer pusher.shutdown()

			pusher.enqueue(approvalEventEnvelope{
				EventID:    randomPrefixedID("evt_"),
				EventType:  "request.created",
				OccurredAt: time.Now().UTC().Format(time.RFC3339),
			})

			select {
			case <-attemptCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for initial attempt")
			}
			select {
			case extra := <-attemptCh:
				t.Fatalf("must not retry on HTTP %d, but received attempt %d", statusCode, extra)
			case <-time.After(60 * time.Millisecond):
			}

			pusher.shutdown()
			mu.Lock()
			got := count
			mu.Unlock()
			if got != 1 {
				t.Fatalf("expected exactly 1 attempt for HTTP %d, got %d", statusCode, got)
			}
		})
	}
}

func TestOutboundPusherShutdownCancelsRetryBackoffPromptly(t *testing.T) {
	secretKey := []byte("shutdown-backoff-cancel-secret")
	var mu sync.Mutex
	count := 0
	attempt1Seen := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		count++
		n := count
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		if n == 1 {
			select {
			case attempt1Seen <- struct{}{}:
			default:
			}
		}
	}))
	defer srv.Close()

	pusher := newApprovalEventPusher(approvalAdapterConfig{
		hubBaseURL: srv.URL,
		eventsURL:  srv.URL + "/v1/events",
		serviceID:  "neko",
		secretKey:  secretKey,
		httpClient: &http.Client{},
	}, nil)
	// Long retry backoff and standard 2s drain: shutdown must abort backoff immediately.
	pusher.setDeliveryPolicy(500*time.Millisecond, 3, []time.Duration{5 * time.Second, 5 * time.Second}, 2*time.Second)

	pusher.enqueue(approvalEventEnvelope{
		EventID:    randomPrefixedID("evt_"),
		EventType:  "request.created",
		OccurredAt: time.Now().UTC().Format(time.RFC3339),
	})

	select {
	case <-attempt1Seen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for attempt 1")
	}
	// Allow pusher goroutine to receive 503 response and enter retry backoff sleep.
	time.Sleep(25 * time.Millisecond)

	start := time.Now()
	pusher.shutdown()
	elapsed := time.Since(start)

	if elapsed > 400*time.Millisecond {
		t.Fatalf("shutdown did not cancel retry backoff promptly (took %v)", elapsed)
	}
	select {
	case <-pusher.done:
	default:
		t.Fatal("pusher goroutine did not exit after shutdown")
	}
	mu.Lock()
	got := count
	mu.Unlock()
	if got != 1 {
		t.Fatalf("expected only 1 attempt before shutdown cancelled backoff, got %d", got)
	}
}

func TestApprovalAdapterPromptEndpoint(t *testing.T) {
	t.Run("unconfigured adapter fails closed with 404", func(t *testing.T) {
		h := newAdapterHarness(t, "https://neko.cn.csylang.uk/room/", "", "neko", "")
		resp, err := h.client.Get(h.server.URL + "/approval-adapter/v1/prompt")
		if err != nil {
			t.Fatal(err)
		}
		raw := readBody(t, resp)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 when unconfigured, got %d: %s", resp.StatusCode, raw)
		}
		var errResp adapterErrorResponse
		if err := json.Unmarshal(raw, &errResp); err != nil || errResp.OK || errResp.Error != "NOT_FOUND" {
			t.Fatalf("unexpected 404 payload: %s", raw)
		}
	})

	t.Run("configured adapter enforces HMAC and serves canonical prompt", func(t *testing.T) {
		secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("prompt-endpoint-test-secret-32by"))
		hub := newFakeApprovalHub(t, secret, "neko")
		h := newAdapterHarness(t, "https://neko.cn.csylang.uk/room/", hub.server.URL, "neko", secret)

		// Missing signature -> 401.
		resp, err := h.client.Get(h.server.URL + "/approval-adapter/v1/prompt")
		if err != nil {
			t.Fatal(err)
		}
		raw := readBody(t, resp)
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(raw), `"UNAUTHORIZED"`) {
			t.Fatalf("expected 401 for missing signature, got %d: %s", resp.StatusCode, raw)
		}

		// Bad signature -> 401.
		reqBad, err := http.NewRequest(http.MethodGet, h.server.URL+"/approval-adapter/v1/prompt", nil)
		if err != nil {
			t.Fatal(err)
		}
		reqBad.Header.Set("webhook-id", "msg_bad_prompt")
		reqBad.Header.Set("webhook-timestamp", strconv.FormatInt(time.Now().UTC().Unix(), 10))
		reqBad.Header.Set("webhook-signature", "v1,aW52YWxpZC1zaWduYXR1cmU=")
		respBad, err := h.client.Do(reqBad)
		if err != nil {
			t.Fatal(err)
		}
		rawBad := readBody(t, respBad)
		if respBad.StatusCode != http.StatusUnauthorized || !strings.Contains(string(rawBad), `"UNAUTHORIZED"`) {
			t.Fatalf("expected 401 for bad signature, got %d: %s", respBad.StatusCode, rawBad)
		}

		// Replay window exceeded -> 401.
		for _, offset := range []time.Duration{-305 * time.Second, 305 * time.Second} {
			respStale := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/prompt", "", time.Now().UTC().Add(offset), "")
			rawStale := readBody(t, respStale)
			if respStale.StatusCode != http.StatusUnauthorized || !strings.Contains(string(rawStale), `"UNAUTHORIZED"`) {
				t.Fatalf("expected 401 for offset %v, got %d: %s", offset, respStale.StatusCode, rawStale)
			}
		}

		// Valid signed GET -> 200 JSON matching SealAuth v0.2.1 contract.
		respOK := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/prompt", "", time.Now().UTC(), "")
		rawOK := readBody(t, respOK)
		if respOK.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", respOK.StatusCode, rawOK)
		}
		if !strings.Contains(respOK.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("expected application/json Content-Type, got %q", respOK.Header.Get("Content-Type"))
		}
		if respOK.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("expected Cache-Control: no-store, got %q", respOK.Header.Get("Cache-Control"))
		}

		var payload struct {
			OK        bool   `json:"ok"`
			Prompt    string `json:"prompt"`
			UpdatedAt string `json:"updated_at"`
		}
		if err := json.Unmarshal(rawOK, &payload); err != nil {
			t.Fatalf("decode prompt response: %v (%s)", err, rawOK)
		}
		if !payload.OK {
			t.Fatalf("expected ok=true, got %s", rawOK)
		}
		if payload.Prompt == "" {
			t.Fatal("expected non-empty prompt")
		}
		if len(payload.Prompt) > approvalAdapterMaxPromptBytes {
			t.Fatalf("prompt length %d exceeds 64 KiB limit", len(payload.Prompt))
		}
		if !strings.HasSuffix(payload.UpdatedAt, "Z") {
			t.Fatalf("expected UTC RFC3339 updated_at ending in Z, got %q", payload.UpdatedAt)
		}
		if _, err := time.Parse(time.RFC3339, payload.UpdatedAt); err != nil {
			t.Fatalf("expected RFC3339 updated_at, got %q: %v", payload.UpdatedAt, err)
		}

		for _, needle := range []string{
			`Connect to my Neko browser room "<room>" (no key in chat):`,
			"https://neko.cn.csylang.uk/room/<room>/agent/requests",
			"Replace <room> with the target room name.",
			`{"label":"<agent-name>: <brief-task>"}`,
			"private 0600 file",
		} {
			if !strings.Contains(payload.Prompt, needle) {
				t.Fatalf("adapter prompt missing %q:\n%s", needle, payload.Prompt)
			}
		}
		for _, forbidden := range []string{
			"%3Croom%3E",
			"/rooms/",
			"whsec_",
			secret,
			"Authorization: Bearer",
		} {
			if strings.Contains(payload.Prompt, forbidden) {
				t.Fatalf("adapter prompt must not contain %q:\n%s", forbidden, payload.Prompt)
			}
		}

		// Verify alignment with per-room web UI prompt (/manage/api/agent/rooms/stable/prompt).
		webResp, err := h.client.Get(h.server.URL + "/manage/api/agent/rooms/stable/prompt")
		if err != nil {
			t.Fatal(err)
		}
		webRaw := readBody(t, webResp)
		if webResp.StatusCode != http.StatusOK {
			t.Fatalf("web UI prompt failed: %d %s", webResp.StatusCode, webRaw)
		}
		var webPayload struct {
			Prompt string `json:"prompt"`
		}
		if err := json.Unmarshal(webRaw, &webPayload); err != nil {
			t.Fatalf("decode web prompt: %v", err)
		}
		expectedFromWeb := strings.ReplaceAll(webPayload.Prompt, `"stable"`, `"<room>"`)
		expectedFromWeb = strings.ReplaceAll(expectedFromWeb, "/room/stable/", "/room/<room>/")
		expectedFromWeb = strings.Replace(expectedFromWeb, `   Set a clear "label"`, `   Replace <room> with the target room name. Set a clear "label"`, 1)
		if payload.Prompt != expectedFromWeb {
			t.Fatalf("adapter prompt drifted from web UI prompt:\n--- adapter ---\n%s\n--- expected ---\n%s", payload.Prompt, expectedFromWeb)
		}

		// Repeated call returns stable updated_at.
		respOK2 := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/prompt", "", time.Now().UTC(), "")
		rawOK2 := readBody(t, respOK2)
		var payload2 struct {
			UpdatedAt string `json:"updated_at"`
		}
		if err := json.Unmarshal(rawOK2, &payload2); err != nil {
			t.Fatal(err)
		}
		if payload2.UpdatedAt != payload.UpdatedAt {
			t.Fatalf("expected stable updated_at across calls, got %q then %q", payload.UpdatedAt, payload2.UpdatedAt)
		}

		// Non-GET method -> 405 METHOD_NOT_ALLOWED.
		respPost := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/prompt", "{}", time.Now().UTC(), "")
		rawPost := readBody(t, respPost)
		if respPost.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(string(rawPost), `"METHOD_NOT_ALLOWED"`) {
			t.Fatalf("expected 405 METHOD_NOT_ALLOWED for POST, got %d: %s", respPost.StatusCode, rawPost)
		}
	})

	t.Run("derives room prefix from forwarded headers when public URL is unset", func(t *testing.T) {
		secretBytes := []byte("prompt-forwarded-fallback-secret")
		secret := "whsec_" + base64.StdEncoding.EncodeToString(secretBytes)
		rooms := &fakeRooms{entries: map[string]types.RoomEntry{}}
		mgr, err := NewWithOptions(rooms, Options{
			RoomPathPrefix:       "/room/",
			AdminPathPrefix:      "/manage",
			ApprovalHubURL:       "https://hub.example.test",
			ApprovalHubServiceID: "neko",
			ApprovalHubSecret:    secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Shutdown()

		router := chi.NewRouter()
		router.Route("/approval-adapter/v1", mgr.MountApprovalAdapter)

		req := httptest.NewRequest(http.MethodGet, "http://internal:8080/approval-adapter/v1/prompt", nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "neko.proxy.example")
		id := "msg_fwd_prompt"
		ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
		req.Header.Set("webhook-id", id)
		req.Header.Set("webhook-timestamp", ts)
		req.Header.Set("webhook-signature", signWebhookPayload(secretBytes, id, ts, nil))

		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
		}
		var payload struct {
			OK     bool   `json:"ok"`
			Prompt string `json:"prompt"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode prompt response: %v (%s)", err, w.Body.String())
		}
		if !payload.OK || !strings.Contains(payload.Prompt, "https://neko.proxy.example/room/<room>/agent/requests") {
			t.Fatalf("expected forwarded canonical URL in prompt, got: %+v", payload)
		}
	})
}

func TestApprovalAdapterMetadataPassthroughAndLongPollWakeup(t *testing.T) {
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("metadata-passthrough-test-32byte"))
	hub := newFakeApprovalHub(t, secret, "neko")
	h := newAdapterHarness(t, "https://neko.example.test/rooms/", hub.server.URL, "neko", secret)

	// 1. Request WITHOUT metadata omits "metadata" from request.created and GET /approval-adapter/v1/requests.
	cNoMeta, err := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(`{"label":"bot0: plain"}`))
	if err != nil {
		t.Fatal(err)
	}
	var noMetaCreated struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(readBody(t, cNoMeta), &noMetaCreated); err != nil {
		t.Fatal(err)
	}
	evtNoMeta := hub.waitEvent(t, "request.created", 2*time.Second)
	if strings.Contains(string(evtNoMeta.RawBody), `"metadata"`) {
		t.Fatalf("expected no metadata key when omitted, got: %s", evtNoMeta.RawBody)
	}
	listNoMetaResp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "")
	listNoMetaRaw := readBody(t, listNoMetaResp)
	if listNoMetaResp.StatusCode != http.StatusOK || strings.Contains(string(listNoMetaRaw), `"metadata"`) {
		t.Fatalf("expected no metadata key in GET /requests when omitted, got %d: %s", listNoMetaResp.StatusCode, listNoMetaRaw)
	}

	// 2. Request WITH nested metadata propagates through request.created, GET /requests, request.updated, and adapter approve wakes ?wait=25 in <50ms!
	createBody := `{"label":"bot1: inspect","ttl_seconds":1800,"sliding":true,"metadata":{"wake":{"kind":"webhook","target":"ops","thread":"t-9"},"source":"cli","version":4}}`
	cMeta, err := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(createBody))
	if err != nil {
		t.Fatal(err)
	}
	metaRaw := readBody(t, cMeta)
	if cMeta.StatusCode != http.StatusCreated {
		t.Fatalf("create with metadata failed: %d %s", cMeta.StatusCode, metaRaw)
	}
	var metaCreated struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(metaRaw, &metaCreated); err != nil {
		t.Fatal(err)
	}

	assertMetadata := func(where string, m map[string]any, raw []byte, forbiddenSecrets ...string) {
		t.Helper()
		for _, sec := range forbiddenSecrets {
			if sec != "" && strings.Contains(string(raw), sec) {
				t.Fatalf("CRITICAL: secret leaked in %s", where)
			}
		}
		if m == nil || m["source"] != "cli" || m["version"] != float64(4) {
			t.Fatalf("%s missing top-level metadata: %+v (raw=%s)", where, m, raw)
		}
		wake, ok := m["wake"].(map[string]any)
		if !ok || wake["kind"] != "webhook" || wake["target"] != "ops" || wake["thread"] != "t-9" {
			t.Fatalf("%s missing nested wake metadata: %+v (raw=%s)", where, m, raw)
		}
	}

	evtCreated := hub.waitEvent(t, "request.created", 2*time.Second)
	if evtCreated.Event.Request == nil || evtCreated.Event.Request.RequestID != metaCreated.RequestID {
		t.Fatalf("unexpected request.created: %s", evtCreated.RawBody)
	}
	assertMetadata("request.created", evtCreated.Event.Request.Metadata, evtCreated.RawBody, metaCreated.PollToken)

	// GET /approval-adapter/v1/requests?status=pending includes request.metadata without poll_token.
	listResp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "")
	listRaw := readBody(t, listResp)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /requests failed: %d %s", listResp.StatusCode, listRaw)
	}
	var listed struct {
		OK       bool                         `json:"ok"`
		Requests []adapterRequestEventPayload `json:"requests"`
	}
	if err := json.Unmarshal(listRaw, &listed); err != nil || !listed.OK {
		t.Fatalf("decode GET /requests failed: %v %s", err, listRaw)
	}
	var found *adapterRequestEventPayload
	for i := range listed.Requests {
		if listed.Requests[i].RequestID == metaCreated.RequestID {
			found = &listed.Requests[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("created request %s not found in GET /requests: %s", metaCreated.RequestID, listRaw)
	}
	assertMetadata("GET /approval-adapter/v1/requests", found.Metadata, listRaw, metaCreated.PollToken)

	// PATCH pending request -> request.updated preserves metadata.
	patchReq, _ := http.NewRequest(http.MethodPatch, h.server.URL+"/rooms/stable/agent/requests/"+metaCreated.RequestID, strings.NewReader(`{"label":"bot1: updated"}`))
	patchReq.Header.Set("Authorization", "Bearer "+metaCreated.PollToken)
	patchResp, err := h.client.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, patchResp)
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH pending request failed: %d", patchResp.StatusCode)
	}
	evtUpdated := hub.waitEvent(t, "request.updated", 2*time.Second)
	assertMetadata("request.updated", evtUpdated.Event.Request.Metadata, evtUpdated.RawBody, metaCreated.PollToken)

	// Long-poll ?wait=25 wakes up in <50ms when Hub approves via /approval-adapter/v1/requests/{id}/approve!
	longClient := &http.Client{Timeout: 35 * time.Second}
	type pollOut struct {
		status int
		cc     string
		body   []byte
		doneAt time.Time
		err    error
	}
	pollCh := make(chan pollOut, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/rooms/stable/agent/requests/"+metaCreated.RequestID+"?wait=25", nil)
		req.Header.Set("Authorization", "Bearer "+metaCreated.PollToken)
		resp, err := longClient.Do(req)
		o := pollOut{doneAt: time.Now(), err: err}
		if resp != nil {
			o.status = resp.StatusCode
			o.cc = resp.Header.Get("Cache-Control")
			o.body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		pollCh <- o
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.manager.approvals.mu.Lock()
		rec := h.manager.approvals.records[metaCreated.RequestID]
		n := 0
		if rec != nil {
			n = len(rec.waiters)
		}
		h.manager.approvals.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	approvedAt := time.Now()
	approveResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+metaCreated.RequestID+"/approve", `{"idempotency_key":"op:meta-approve"}`, time.Now().UTC(), "")
	approveRaw := readBody(t, approveResp)
	if approveResp.StatusCode != http.StatusOK {
		t.Fatalf("adapter approve failed: %d %s", approveResp.StatusCode, approveRaw)
	}
	out := <-pollCh
	if out.err != nil {
		t.Fatalf("long-poll failed: %v", out.err)
	}
	if latency := out.doneAt.Sub(approvedAt); latency > 50*time.Millisecond {
		t.Fatalf("adapter approve wakeup latency %v exceeded 50ms", latency)
	}
	var pickup struct {
		Status string `json:"status"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(out.body, &pickup); err != nil {
		t.Fatal(err)
	}
	if out.status != http.StatusOK || out.cc != "no-store" || pickup.Status != "approved" || pickup.Token == "" {
		t.Fatalf("unexpected long-poll pickup: status=%d cc=%q body=%s", out.status, out.cc, out.body)
	}
	if strings.Contains(string(approveRaw), pickup.Token) {
		t.Fatal("CRITICAL: bearer token leaked in adapter approve response")
	}

	// 3. Web UI approve, Web UI deny, requester cancel, and expiry all include request.metadata in request.resolved without leaking secrets.
	cWebApprove, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(createBody))
	var webApproveReq struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	_ = json.Unmarshal(readBody(t, cWebApprove), &webApproveReq)
	hub.waitEvent(t, "request.created", 2*time.Second)

	waResp, _ := h.client.Post(h.server.URL+"/manage/api/agent/rooms/stable/requests/"+webApproveReq.RequestID+"/approve", "application/json", strings.NewReader(`{}`))
	readBody(t, waResp)
	evtWebApproved := hub.waitEvent(t, "request.resolved", 2*time.Second)
	pollWA, _ := http.NewRequest(http.MethodGet, h.server.URL+"/rooms/stable/agent/requests/"+webApproveReq.RequestID, nil)
	pollWA.Header.Set("Authorization", "Bearer "+webApproveReq.PollToken)
	pollWAResp, _ := h.client.Do(pollWA)
	var waPickup struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(readBody(t, pollWAResp), &waPickup)
	assertMetadata("request.resolved(approved)", evtWebApproved.Event.Request.Metadata, evtWebApproved.RawBody, webApproveReq.PollToken, waPickup.Token)

	// Web UI deny -> request.resolved carries metadata.
	cWebDeny, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(createBody))
	var webDenyReq struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	_ = json.Unmarshal(readBody(t, cWebDeny), &webDenyReq)
	hub.waitEvent(t, "request.created", 2*time.Second)
	wdResp, _ := h.client.Post(h.server.URL+"/manage/api/agent/rooms/stable/requests/"+webDenyReq.RequestID+"/deny", "application/json", nil)
	readBody(t, wdResp)
	evtWebDenied := hub.waitEvent(t, "request.resolved", 2*time.Second)
	assertMetadata("request.resolved(denied)", evtWebDenied.Event.Request.Metadata, evtWebDenied.RawBody, webDenyReq.PollToken)

	// Requester cancel -> request.resolved carries metadata.
	cCancel, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(createBody))
	var cancelReq struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	_ = json.Unmarshal(readBody(t, cCancel), &cancelReq)
	hub.waitEvent(t, "request.created", 2*time.Second)
	delReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/rooms/stable/agent/requests/"+cancelReq.RequestID, nil)
	delReq.Header.Set("Authorization", "Bearer "+cancelReq.PollToken)
	delResp, _ := h.client.Do(delReq)
	readBody(t, delResp)
	evtCancelled := hub.waitEvent(t, "request.resolved", 2*time.Second)
	assertMetadata("request.resolved(cancelled)", evtCancelled.Event.Request.Metadata, evtCancelled.RawBody, cancelReq.PollToken)

	// Natural expiry -> request.resolved carries metadata.
	h.manager.approvals.mu.Lock()
	origTTL := h.manager.approvals.requestTTL
	h.manager.approvals.requestTTL = 50 * time.Millisecond
	h.manager.approvals.mu.Unlock()
	cExpire, _ := h.client.Post(h.server.URL+"/rooms/stable/agent/requests", "application/json", strings.NewReader(createBody))
	var expReq struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	_ = json.Unmarshal(readBody(t, cExpire), &expReq)
	h.manager.approvals.mu.Lock()
	h.manager.approvals.requestTTL = origTTL
	h.manager.approvals.mu.Unlock()
	hub.waitEvent(t, "request.created", 2*time.Second)
	evtExpired := hub.waitEvent(t, "request.resolved", 2*time.Second)
	assertMetadata("request.resolved(expired)", evtExpired.Event.Request.Metadata, evtExpired.RawBody, expReq.PollToken)
}

func TestNonExistentRoomSuppressesHubCardButPreservesAntiEnumeration(t *testing.T) {
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("nonexistent-room-suppress-hub-key"))
	hub := newFakeApprovalHub(t, secret, "neko")
	h := newAdapterHarness(t, "https://neko.example.test/rooms/", hub.server.URL, "neko", secret)

	// 1. POST to a non-existent room ("ylang") still returns 201 Created (anti-enumeration intact).
	ghostResp, err := h.client.Post(
		h.server.URL+"/rooms/ylang/agent/requests",
		"application/json",
		strings.NewReader(`{"label":"bot: typo room"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	ghostRaw := readBody(t, ghostResp)
	if ghostResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for non-existent room, got %d: %s", ghostResp.StatusCode, ghostRaw)
	}
	var ghost struct {
		RequestID string `json:"request_id"`
		UserCode  string `json:"user_code"`
		PollToken string `json:"poll_token"`
		PollURL   string `json:"poll_url"`
	}
	if err := json.Unmarshal(ghostRaw, &ghost); err != nil {
		t.Fatal(err)
	}
	if ghost.RequestID == "" || ghost.UserCode == "" || ghost.PollToken == "" {
		t.Fatalf("expected normal anti-enumeration payload, got: %s", ghostRaw)
	}

	// 2. Zero request.created events pushed to SealAuth hub.
	hub.assertNoEvent(t, 150*time.Millisecond)

	// 3. Excluded from reconciliation GET /approval-adapter/v1/requests.
	listResp := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "")
	listRaw := readBody(t, listResp)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /requests failed: %d %s", listResp.StatusCode, listRaw)
	}
	var listed struct {
		OK       bool                         `json:"ok"`
		Requests []adapterRequestEventPayload `json:"requests"`
	}
	if err := json.Unmarshal(listRaw, &listed); err != nil {
		t.Fatal(err)
	}
	if !listed.OK || len(listed.Requests) != 0 {
		t.Fatalf("expected 0 hub-visible pending requests for non-existent room, got %d: %s", len(listed.Requests), listRaw)
	}

	// 4. PATCH & DELETE on phantom request work externally but emit 0 hub webhooks.
	patchReq, _ := http.NewRequest(
		http.MethodPatch,
		h.server.URL+"/rooms/ylang/agent/requests/"+ghost.RequestID,
		strings.NewReader(`{"label":"bot: edited typo"}`),
	)
	patchReq.Header.Set("Authorization", "Bearer "+ghost.PollToken)
	patchResp, err := h.client.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, patchResp)
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH phantom request expected 200, got %d", patchResp.StatusCode)
	}
	hub.assertNoEvent(t, 120*time.Millisecond)

	delReq, _ := http.NewRequest(http.MethodDelete, h.server.URL+"/rooms/ylang/agent/requests/"+ghost.RequestID, nil)
	delReq.Header.Set("Authorization", "Bearer "+ghost.PollToken)
	delResp, err := h.client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, delResp)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE phantom request expected 200, got %d", delResp.StatusCode)
	}
	hub.assertNoEvent(t, 120*time.Millisecond)

	// 5. Expiry of a phantom request emits 0 request.resolved webhooks and polls 410 Gone.
	h.manager.approvals.mu.Lock()
	origTTL := h.manager.approvals.requestTTL
	h.manager.approvals.requestTTL = 60 * time.Millisecond
	h.manager.approvals.mu.Unlock()
	ghost2Resp, err := h.client.Post(
		h.server.URL+"/rooms/ylang/agent/requests",
		"application/json",
		strings.NewReader(`{"label":"bot: expiring typo"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var ghost2 struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal(readBody(t, ghost2Resp), &ghost2); err != nil {
		t.Fatal(err)
	}
	h.manager.approvals.mu.Lock()
	h.manager.approvals.requestTTL = origTTL
	h.manager.approvals.mu.Unlock()
	hub.assertNoEvent(t, 180*time.Millisecond)

	pollReq, _ := http.NewRequest(http.MethodGet, h.server.URL+"/rooms/ylang/agent/requests/"+ghost2.RequestID, nil)
	pollReq.Header.Set("Authorization", "Bearer "+ghost2.PollToken)
	pollResp, err := h.client.Do(pollReq)
	if err != nil {
		t.Fatal(err)
	}
	pollRaw := readBody(t, pollResp)
	if pollResp.StatusCode != http.StatusGone || !strings.Contains(string(pollRaw), `"expired"`) {
		t.Fatalf("expected 410 expired for expired phantom request, got %d: %s", pollResp.StatusCode, pollRaw)
	}

	// 6. Valid existing room ("stable") still pushes request.created, shows in GET /requests, and approves normally.
	validResp, err := h.client.Post(
		h.server.URL+"/rooms/stable/agent/requests",
		"application/json",
		strings.NewReader(`{"label":"bot: real room"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var valid struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(readBody(t, validResp), &valid); err != nil {
		t.Fatal(err)
	}
	if validResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for existing room, got %d", validResp.StatusCode)
	}
	evt := hub.waitEvent(t, "request.created", 2*time.Second)
	if evt.Event.Request == nil || evt.Event.Request.RequestID != valid.RequestID {
		t.Fatalf("unexpected request.created event: %s", evt.RawBody)
	}
	listResp2 := h.signedRequest(t, http.MethodGet, "/approval-adapter/v1/requests?status=pending", "", time.Now().UTC(), "")
	listRaw2 := readBody(t, listResp2)
	var listed2 struct {
		OK       bool                         `json:"ok"`
		Requests []adapterRequestEventPayload `json:"requests"`
	}
	if err := json.Unmarshal(listRaw2, &listed2); err != nil {
		t.Fatal(err)
	}
	if !listed2.OK || len(listed2.Requests) != 1 || listed2.Requests[0].RequestID != valid.RequestID {
		t.Fatalf("expected only valid room request in reconciliation list, got: %s", listRaw2)
	}
	approveResp := h.signedRequest(t, http.MethodPost, "/approval-adapter/v1/requests/"+valid.RequestID+"/approve", `{"idempotency_key":"op:valid-ok"}`, time.Now().UTC(), "")
	approveRaw := readBody(t, approveResp)
	if approveResp.StatusCode != http.StatusOK || !strings.Contains(string(approveRaw), `"status":"approved"`) {
		t.Fatalf("expected valid room approval to succeed, got %d: %s", approveResp.StatusCode, approveRaw)
	}
}

func TestAdapterApproveDeletedRoomReturnsRoomNameIn404(t *testing.T) {
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("deleted-room-approve-404-key"))
	hub := newFakeApprovalHub(t, secret, "neko")
	h := newAdapterHarness(t, "https://neko.example.test/rooms/", hub.server.URL, "neko", secret)

	// Create a request while room "other" exists.
	createResp, err := h.client.Post(
		h.server.URL+"/rooms/other/agent/requests",
		"application/json",
		strings.NewReader(`{"label":"bot: room will disappear"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(readBody(t, createResp), &created); err != nil {
		t.Fatal(err)
	}
	hub.waitEvent(t, "request.created", 2*time.Second)

	// Delete room "other" before SealAuth attempts approval.
	h.rooms.mu.Lock()
	delete(h.rooms.entries, "other")
	h.rooms.mu.Unlock()

	approveResp := h.signedRequest(
		t,
		http.MethodPost,
		"/approval-adapter/v1/requests/"+created.RequestID+"/approve",
		`{"idempotency_key":"op:deleted-room"}`,
		time.Now().UTC(),
		"",
	)
	approveRaw := readBody(t, approveResp)
	if approveResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when room disappeared, got %d: %s", approveResp.StatusCode, approveRaw)
	}
	var errResp adapterErrorResponse
	if err := json.Unmarshal(approveRaw, &errResp); err != nil {
		t.Fatalf("failed to decode 404 response %s: %v", approveRaw, err)
	}
	wantMsg := `Managed room "other" not found`
	if errResp.OK || errResp.Error != "NOT_FOUND" || errResp.Message != wantMsg {
		t.Fatalf("unexpected 404 error payload: got %+v, want error=NOT_FOUND message=%q", errResp, wantMsg)
	}
}
