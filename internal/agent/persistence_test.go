package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/m1k1o/neko-rooms/internal/types"
)

func newPersistentHarness(t *testing.T, storePath string, upstreams map[string]*fakeChromium) *harness {
	t.Helper()
	rooms := &fakeRooms{entries: map[string]types.RoomEntry{
		"stable": {Name: "stable", ID: "aaaaaaaaaaaa", Running: true},
		"other":  {Name: "other", ID: "cccccccccccc", Running: true},
	}}
	manager, err := NewWithOptions(rooms, Options{
		AdminPathPrefix: "/manage",
		KeyStorePath:    storePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		f := upstreams[addr]
		if f == nil {
			return nil, fmt.Errorf("unexpected upstream %s", addr)
		}
		u, _ := url.Parse(f.server.URL)
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	manager.transport.DialContext = dial
	manager.dialer.NetDialContext = dial
	router := chi.NewRouter()
	router.Route("/manage/api", manager.Mount)
	router.Handle("/rooms/{roomName}/*", manager)
	router.Handle("/rooms/{roomName}", manager)
	server := httptest.NewServer(router)
	t.Cleanup(func() {
		manager.Shutdown()
		server.Close()
	})
	return &harness{manager: manager, rooms: rooms, server: server, client: &http.Client{Timeout: 5 * time.Second}}
}

func readPersistedStore(t *testing.T, storePath string) (persistedKeyStore, []byte) {
	t.Helper()
	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("stat %s: %v", storePath, err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("expected 0600 permissions on %s, got %04o", storePath, perm)
	}
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read %s: %v", storePath, err)
	}
	var doc persistedKeyStore
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal %s: %v", storePath, err)
	}
	if doc.Version != 1 {
		t.Fatalf("expected schema version 1, got %d", doc.Version)
	}
	return doc, raw
}

func TestPersistentKeySurvivesRestartWithHashOnlyAndMetadataPreserved(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	f := newFakeChromium(t, "original")
	h1 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	issued := h1.issue(t, "stable", `{"label":"codex: deploy check","ttl_seconds":3600,"sliding":false}`)

	// Use the key for CDP discovery + WebSocket so AccessCount and LastUsedAt advance.
	h1.request(t, "GET", "/rooms/stable/json/version", "", issued.Key, http.StatusOK)
	ws1 := h1.socket(t, "/rooms/stable/devtools/browser/original", issued.Key)
	command(t, ws1, "original")

	// Capture metadata before shutdown (1 discovery + 1 WS acquire + 1 WS command = 3).
	beforeListRaw := h1.request(t, "GET", "/manage/api/agent/rooms/stable/keys", "", "", http.StatusOK)
	var beforeList struct {
		Keys []KeyMetadata `json:"keys"`
	}
	if err := json.Unmarshal(beforeListRaw, &beforeList); err != nil {
		t.Fatal(err)
	}
	if len(beforeList.Keys) != 1 {
		t.Fatalf("expected 1 key before shutdown, got %d", len(beforeList.Keys))
	}
	beforeMeta := beforeList.Keys[0]
	if beforeMeta.AccessCount < 2 || beforeMeta.LastUsedAt == nil {
		t.Fatalf("expected non-zero AccessCount and LastUsedAt before shutdown, got %+v", beforeMeta)
	}

	// Graceful shutdown closes the open WebSocket and flushes dirty metadata,
	// without deleting persisted keys on disk.
	h1.manager.Shutdown()
	assertSocketClosed(t, ws1)
	awaitUpstreamClosed(t, f)
	h1.server.Close()

	// Verify file perms (0600), schema, hash-only storage (ZERO plaintext token).
	doc, raw := readPersistedStore(t, storePath)
	if strings.Contains(string(raw), issued.Key) {
		t.Fatal("CRITICAL: plaintext bearer token found in agent-keys.json on disk")
	}
	if len(doc.Keys) != 1 {
		t.Fatalf("expected 1 persisted key after shutdown, got %d", len(doc.Keys))
	}
	expectedHash := sha256.Sum256([]byte(issued.Key))
	if doc.Keys[0].TokenHash != hex.EncodeToString(expectedHash[:]) {
		t.Fatalf("token_hash mismatch: got %q", doc.Keys[0].TokenHash)
	}
	if doc.Keys[0].AccessCount != beforeMeta.AccessCount {
		t.Fatalf("AccessCount not flushed on shutdown: disk=%d want=%d", doc.Keys[0].AccessCount, beforeMeta.AccessCount)
	}
	if doc.Keys[0].LastUsedAt == nil || !doc.Keys[0].LastUsedAt.Equal(*beforeMeta.LastUsedAt) {
		t.Fatalf("LastUsedAt not flushed on shutdown: disk=%v want=%v", doc.Keys[0].LastUsedAt, beforeMeta.LastUsedAt)
	}

	// Start a brand-new Manager against the same agent-keys.json file.
	h2 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	if got := h2.manager.ActiveKeyCount(); got != 1 {
		t.Fatalf("expected ActiveKeyCount=1 after restart, got %d", got)
	}

	// Verify metadata via /manage/api/agent/keys before any new access.
	afterListRaw := h2.request(t, "GET", "/manage/api/agent/keys", "", "", http.StatusOK)
	var afterList struct {
		Keys []KeyMetadata `json:"keys"`
	}
	if err := json.Unmarshal(afterListRaw, &afterList); err != nil {
		t.Fatal(err)
	}
	if len(afterList.Keys) != 1 {
		t.Fatalf("expected 1 key after restart, got %d", len(afterList.Keys))
	}
	afterMeta := afterList.Keys[0]
	if afterMeta.KeyID != beforeMeta.KeyID ||
		afterMeta.RoomName != "stable" ||
		afterMeta.Label != "codex: deploy check" ||
		afterMeta.TTLSeconds != 3600 ||
		afterMeta.Sliding != false ||
		!afterMeta.ExpiresAt.Equal(beforeMeta.ExpiresAt) ||
		afterMeta.AccessCount != beforeMeta.AccessCount ||
		afterMeta.LastUsedAt == nil ||
		!afterMeta.LastUsedAt.Equal(*beforeMeta.LastUsedAt) {
		t.Fatalf("metadata mismatch after restart:\n got: %+v\nwant: %+v", afterMeta, beforeMeta)
	}

	// Verify bearer token still authenticates /agent/me, CDP discovery, and WS!
	meRaw := h2.request(t, "GET", "/rooms/stable/agent/me", "", issued.Key, http.StatusOK)
	var me struct {
		KeyID      string    `json:"key_id"`
		RoomName   string    `json:"room_name"`
		Label      string    `json:"label"`
		TTLSeconds int       `json:"ttl_seconds"`
		Sliding    bool      `json:"sliding"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(meRaw, &me); err != nil {
		t.Fatal(err)
	}
	if me.KeyID != issued.KeyID || me.Label != "codex: deploy check" || !me.ExpiresAt.Equal(beforeMeta.ExpiresAt) {
		t.Fatalf("unexpected /agent/me after restart: %+v", me)
	}

	discovery := h2.request(t, "GET", "/rooms/stable/json/version", "", issued.Key, http.StatusOK)
	if !strings.Contains(string(discovery), "existing-chromium-original") {
		t.Fatalf("unexpected discovery payload after restart: %s", discovery)
	}
	ws2 := h2.socket(t, "/rooms/stable/devtools/browser/original", issued.Key)
	command(t, ws2, "original")
}

func TestPersistentEditsAndSlidingRenewalSurviveRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	f := newFakeChromium(t, "original")
	h1 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	issued := h1.issue(t, "stable", `{"label":"initial label","ttl_seconds":600,"sliding":false}`)

	// 1. Owner edits TTL and enables sliding via PATCH /manage/api/agent/rooms/{room}/keys/{keyID}.
	patchedRaw := h1.request(t, "PATCH", "/manage/api/agent/rooms/stable/keys/"+issued.KeyID, `{"ttl_seconds":7200,"sliding":true}`, "", http.StatusOK)
	var patched KeyMetadata
	if err := json.Unmarshal(patchedRaw, &patched); err != nil {
		t.Fatal(err)
	}
	if patched.TTLSeconds != 7200 || !patched.Sliding {
		t.Fatalf("unexpected PATCH key response: %+v", patched)
	}

	// 2. Agent edits its own label via PATCH /rooms/{room}/agent/me.
	mePatchedRaw := h1.request(t, "PATCH", "/rooms/stable/agent/me", `{"label":"agent: renamed task"}`, issued.Key, http.StatusOK)
	var mePatched struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal(mePatchedRaw, &mePatched); err != nil {
		t.Fatal(err)
	}
	if mePatched.Label != "agent: renamed task" {
		t.Fatalf("unexpected PATCH /agent/me label: %q", mePatched.Label)
	}

	// 3. Wait briefly and trigger sliding renewal via CDP discovery (acquire).
	time.Sleep(30 * time.Millisecond)
	h1.request(t, "GET", "/rooms/stable/json/version", "", issued.Key, http.StatusOK)

	// Read disk immediately BEFORE shutdown to prove sliding renewal persisted eagerly.
	docBeforeShutdown, raw := readPersistedStore(t, storePath)
	if strings.Contains(string(raw), issued.Key) {
		t.Fatal("plaintext token leaked to disk")
	}
	if len(docBeforeShutdown.Keys) != 1 {
		t.Fatalf("expected 1 key on disk, got %d", len(docBeforeShutdown.Keys))
	}
	if !docBeforeShutdown.Keys[0].ExpiresAt.After(patched.ExpiresAt) {
		t.Fatalf("expected sliding renewal to extend persisted ExpiresAt: before=%v after=%v", patched.ExpiresAt, docBeforeShutdown.Keys[0].ExpiresAt)
	}
	renewedExpiry := docBeforeShutdown.Keys[0].ExpiresAt

	h1.manager.Shutdown()
	h1.server.Close()

	// Restart and verify all edits & renewed expiry survived.
	h2 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	meRaw := h2.request(t, "GET", "/rooms/stable/agent/me", "", issued.Key, http.StatusOK)
	var me struct {
		Label      string    `json:"label"`
		TTLSeconds int       `json:"ttl_seconds"`
		Sliding    bool      `json:"sliding"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(meRaw, &me); err != nil {
		t.Fatal(err)
	}
	if me.Label != "agent: renamed task" || me.TTLSeconds != 7200 || !me.Sliding || !me.ExpiresAt.Equal(renewedExpiry) {
		t.Fatalf("edits/sliding renewal did not survive restart: got=%+v wantExpiry=%v", me, renewedExpiry)
	}
}

func TestRevokedKeyDoesNotResurrectAfterRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	f := newFakeChromium(t, "original")
	h1 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	revoked := h1.issue(t, "stable", `{"label":"to-revoke","ttl_seconds":3600}`)
	kept := h1.issue(t, "stable", `{"label":"to-keep","ttl_seconds":3600}`)

	h1.request(t, "DELETE", "/manage/api/agent/rooms/stable/keys/"+revoked.KeyID, "", "", http.StatusNoContent)

	doc, _ := readPersistedStore(t, storePath)
	if len(doc.Keys) != 1 || doc.Keys[0].KeyID != kept.KeyID {
		t.Fatalf("expected only kept key on disk after revoke, got %+v", doc.Keys)
	}

	h1.manager.Shutdown()
	h1.server.Close()

	h2 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	h2.request(t, "GET", "/rooms/stable/agent/me", "", revoked.Key, http.StatusUnauthorized)
	h2.request(t, "GET", "/rooms/stable/json/version", "", revoked.Key, http.StatusUnauthorized)
	h2.request(t, "GET", "/rooms/stable/agent/me", "", kept.Key, http.StatusOK)
	h2.request(t, "GET", "/rooms/stable/json/version", "", kept.Key, http.StatusOK)
}

func TestExpiredKeysWhileStoppedArePrunedOnStartup(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	f := newFakeChromium(t, "original")
	h1 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	shortKey := h1.issue(t, "stable", `{"label":"short-lived","ttl_seconds":1}`)
	longKey := h1.issue(t, "stable", `{"label":"long-lived","ttl_seconds":3600}`)

	h1.manager.Shutdown()
	h1.server.Close()

	// Wait until the short-lived key expires while Manager is stopped.
	wait := time.Until(shortKey.ExpiresAt) + 100*time.Millisecond
	if wait > 0 {
		time.Sleep(wait)
	}

	// Start a new Manager: shortKey must be pruned and persisted file cleaned.
	h2 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	if got := h2.manager.ActiveKeyCount(); got != 1 {
		t.Fatalf("expected 1 active key after pruning expired key on startup, got %d", got)
	}

	doc, _ := readPersistedStore(t, storePath)
	if len(doc.Keys) != 1 || doc.Keys[0].KeyID != longKey.KeyID {
		t.Fatalf("expected expired key pruned from agent-keys.json on startup, got %+v", doc.Keys)
	}

	h2.request(t, "GET", "/rooms/stable/agent/me", "", shortKey.Key, http.StatusUnauthorized)
	h2.request(t, "GET", "/rooms/stable/json/version", "", shortKey.Key, http.StatusUnauthorized)
	h2.request(t, "GET", "/rooms/stable/agent/me", "", longKey.Key, http.StatusOK)
}

func TestLoadedKeyAutoExpiresOnScheduleAfterRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	f := newFakeChromium(t, "original")
	h1 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	// 2s TTL leaves plenty of margin to restart, connect a WS, and observe timer expiry.
	key := h1.issue(t, "stable", `{"label":"scheduled-expiry","ttl_seconds":2}`)
	h1.manager.Shutdown()
	h1.server.Close()

	h2 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	ws := h2.socket(t, "/rooms/stable/devtools/browser/original", key.Key)
	command(t, ws, "original")

	// Timer armed on startup must fire and close the socket automatically.
	assertSocketClosed(t, ws)
	awaitUpstreamClosed(t, f)
	if time.Now().Before(key.ExpiresAt) {
		t.Fatal("loaded key closed before its persisted ExpiresAt")
	}

	h2.request(t, "GET", "/rooms/stable/json/version", "", key.Key, http.StatusUnauthorized)
	doc, _ := readPersistedStore(t, storePath)
	if len(doc.Keys) != 0 {
		t.Fatalf("expected expired key to be removed from agent-keys.json, got %+v", doc.Keys)
	}
}

func TestCorruptStoreFailsFastWithoutWiping(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"invalid_json", `{not-valid-json`},
		{"unsupported_version", `{"version":2,"keys":[]}`},
		{"bad_hash", `{"version":1,"keys":[{"key_id":"k1","token_hash":"zz","room_name":"stable","created_at":"2026-12-13T00:00:00Z","expires_at":"2099-01-01T00:00:00Z","ttl_seconds":3600}]}`},
	}
	rooms := &fakeRooms{entries: map[string]types.RoomEntry{
		"stable": {Name: "stable", ID: "aaaaaaaaaaaa", Running: true},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storePath := filepath.Join(t.TempDir(), "agent-keys.json")
			if err := os.WriteFile(storePath, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			m, err := NewWithOptions(rooms, Options{KeyStorePath: storePath})
			if err == nil {
				m.Shutdown()
				t.Fatalf("expected startup error for %s, got nil", tc.name)
			}
			after, readErr := os.ReadFile(storePath)
			if readErr != nil {
				t.Fatalf("read after failed startup: %v", readErr)
			}
			if string(after) != tc.content {
				t.Fatalf("corrupt store file was modified on failed startup: got %q want %q", string(after), tc.content)
			}
		})
	}
}

func TestConcurrentPersistenceUpdatesRemainConsistent(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	reg, err := newRegistryWithStore(storePath)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 12
	type issuedItem struct {
		id    string
		token string
	}
	results := make(chan issuedItem, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			meta, tok, err := reg.issue("stable", fmt.Sprintf("worker-%d", idx), 3600, idx%2 == 0)
			if err != nil {
				t.Errorf("issue %d: %v", idx, err)
				return
			}
			if _, err := reg.updateLabelByToken(tok, "stable", fmt.Sprintf("worker-%d-updated", idx)); err != nil {
				t.Errorf("updateLabel %d: %v", idx, err)
				return
			}
			if idx%3 == 0 {
				reg.revoke("stable", meta.KeyID)
				return
			}
			results <- issuedItem{id: meta.KeyID, token: tok}
		}(i)
	}
	wg.Wait()
	close(results)

	expected := make(map[string]string)
	for item := range results {
		expected[item.id] = item.token
	}
	reg.shutdown()

	// Reload into a fresh registry and confirm exact match.
	reloaded, err := newRegistryWithStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.shutdown()

	all := reloaded.listAll()
	if len(all) != len(expected) {
		t.Fatalf("reloaded key count=%d, want %d", len(all), len(expected))
	}
	for id, tok := range expected {
		meta, err := reloaded.inspect(tok, "stable")
		if err != nil {
			t.Fatalf("reloaded inspect failed for %s: %v", id, err)
		}
		if !strings.HasSuffix(meta.Label, "-updated") {
			t.Fatalf("expected updated label for %s, got %q", id, meta.Label)
		}
	}
}

func TestPersistentKeyPreservesRequestIDAcrossRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "agent-keys.json")
	f := newFakeChromium(t, "original")
	h1 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})

	// Create and approve via the normal request flow so RequestID is recorded on the key.
	createRaw := h1.request(t, "POST", "/rooms/stable/agent/requests", `{"label":"bot: restart check","ttl_seconds":3600}`, "", http.StatusCreated)
	var created struct {
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(createRaw, &created); err != nil {
		t.Fatal(err)
	}
	approveRaw := h1.request(t, "POST", "/manage/api/agent/rooms/stable/requests/"+created.RequestID+"/approve", `{}`, "", http.StatusOK)
	var approved KeyMetadata
	if err := json.Unmarshal(approveRaw, &approved); err != nil {
		t.Fatal(err)
	}
	if approved.RequestID != created.RequestID {
		t.Fatalf("expected approved key RequestID=%q, got %q", created.RequestID, approved.RequestID)
	}
	h1.manager.Shutdown()
	h1.server.Close()

	// Verify disk JSON contains request_id and reloads cleanly into a new Manager.
	doc, _ := readPersistedStore(t, storePath)
	if len(doc.Keys) != 1 || doc.Keys[0].RequestID != created.RequestID {
		t.Fatalf("expected persisted request_id=%q, got %+v", created.RequestID, doc.Keys)
	}
	h2 := newPersistentHarness(t, storePath, map[string]*fakeChromium{"aaaaaaaaaaaa:9223": f})
	listRaw := h2.request(t, "GET", "/manage/api/agent/keys", "", "", http.StatusOK)
	var list struct {
		Keys []KeyMetadata `json:"keys"`
	}
	if err := json.Unmarshal(listRaw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Keys) != 1 || list.Keys[0].RequestID != created.RequestID {
		t.Fatalf("expected reloaded key RequestID=%q, got %+v", created.RequestID, list.Keys)
	}
}
