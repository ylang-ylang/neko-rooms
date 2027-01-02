package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeWaker struct {
	mu     sync.Mutex
	woken  []string
	waking map[string]bool
}

func (f *fakeWaker) WakeAsync(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.woken = append(f.woken, id)
	if f.waking == nil {
		f.waking = map[string]bool{}
	}
	f.waking[id] = true
}

func (f *fakeWaker) IsWaking(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waking[id]
}

func (f *fakeWaker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.woken)
}

type fakeActivity struct {
	mu      sync.Mutex
	touches int
	begins  int
	ends    int
}

func (a *fakeActivity) Touch(string)             { a.mu.Lock(); a.touches++; a.mu.Unlock() }
func (a *fakeActivity) BeginHumanSession(string) { a.mu.Lock(); a.begins++; a.mu.Unlock() }
func (a *fakeActivity) EndHumanSession(string)   { a.mu.Lock(); a.ends++; a.mu.Unlock() }
func (a *fakeActivity) BeginAgentSession(string) {}
func (a *fakeActivity) EndAgentSession(string)   {}

func TestWakeOnDemandOwnerGuestCrawlerAndCSRF(t *testing.T) {
	waker := &fakeWaker{}
	pm := NewWithOptions(nil, Options{
		WaitEnabled:        true,
		WakeOnDemand:       true,
		TrustProxy:         true,
		OwnerAuthStatusURL: "/manage/auth/status",
		Waker:              waker,
	})
	pm.ctx, pm.cancel = context.WithCancel(context.Background())
	defer pm.cancel()
	pm.handlers.Insert("/room/work", &entry{id: "aaaaaaaaaaaa", roomName: "work", running: false, ready: false})
	pm.handlers.Insert("/room/paused", &entry{id: "bbbbbbbbbbbb", roomName: "paused", running: false, paused: true})

	// 1. Unauthenticated Guest / crawler GET must NOT wake room and serves 503 with Wake button.
	req := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/", nil)
	rec := httptest.NewRecorder()
	pm.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("guest GET sleeping room status = %d, want 503", rec.Code)
	}
	if waker.count() != 0 {
		t.Fatalf("guest GET must never wake room, woke %d times", waker.count())
	}
	body := rec.Body.String()
	for _, needle := range []string{"Room is sleeping", `method="POST"`, `action="?wake=1"`, "Wake Room", "/manage/auth/status"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("sleeping lobby missing %q:\n%s", needle, body)
		}
	}

	// 2. Unauthenticated crawler fabricating ?waking=1 when not waking must NOT wake.
	reqFakeWaking := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/?waking=1", nil)
	recFakeWaking := httptest.NewRecorder()
	pm.ServeHTTP(recFakeWaking, reqFakeWaking)
	if recFakeWaking.Code != http.StatusServiceUnavailable || waker.count() != 0 {
		t.Fatalf("crawler ?waking=1 should return 503 without waking: status=%d wakes=%d", recFakeWaking.Code, waker.count())
	}

	// 3. Cross-origin or missing-origin POST ?wake=1 must return 403 and NOT wake.
	for _, hdrs := range []http.Header{
		{},
		{"Origin": {"https://evil.example.test"}},
		{"Referer": {"https://evil.example.test/room/work/"}},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://neko.example.test/room/work/?wake=1", nil)
		r.Header = hdrs.Clone()
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-Host", "neko.example.test")
		w := httptest.NewRecorder()
		pm.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("bad origin POST ?wake=1 status = %d, want 403 (headers=%v)", w.Code, hdrs)
		}
	}
	if waker.count() != 0 {
		t.Fatalf("rejected POSTs woke room %d times", waker.count())
	}

	// 4. Same-origin POST ?wake=1 (behind trusted HTTPS proxy) wakes room and redirects 303 -> ?waking=1.
	reqPost := httptest.NewRequest(http.MethodPost, "http://internal:8080/room/work/?wake=1", nil)
	reqPost.Header.Set("X-Forwarded-Proto", "https")
	reqPost.Header.Set("X-Forwarded-Host", "neko.example.test")
	reqPost.Header.Set("Origin", "https://neko.example.test")
	recPost := httptest.NewRecorder()
	pm.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusSeeOther || recPost.Header().Get("Location") != "/room/work/?waking=1" {
		t.Fatalf("same-origin POST ?wake=1 got status=%d loc=%q", recPost.Code, recPost.Header().Get("Location"))
	}
	if waker.count() != 1 {
		t.Fatalf("expected 1 wake after same-origin POST, got %d", waker.count())
	}

	// Following redirect GET ?waking=1 while waking serves 200 Waking up room... with ?wait.
	reqFollow := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/?waking=1", nil)
	recFollow := httptest.NewRecorder()
	pm.ServeHTTP(recFollow, reqFollow)
	if recFollow.Code != http.StatusOK || !strings.Contains(recFollow.Body.String(), "Waking up room...") || !strings.Contains(recFollow.Body.String(), `fetch("?wait")`) {
		t.Fatalf("GET ?waking=1 unexpected response: status=%d body=%s", recFollow.Code, recFollow.Body.String())
	}

	// 5. Authenticated Owner GET auto-wakes directly and serves Waking up room...
	waker2 := &fakeWaker{}
	pm.waker = waker2
	reqOwner := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/", nil)
	reqOwner = reqOwner.WithContext(WithOwnerAuthenticated(reqOwner.Context(), true))
	recOwner := httptest.NewRecorder()
	pm.ServeHTTP(recOwner, reqOwner)
	if recOwner.Code != http.StatusOK || !strings.Contains(recOwner.Body.String(), "Waking up room...") {
		t.Fatalf("Owner GET sleeping room got status=%d body=%s", recOwner.Code, recOwner.Body.String())
	}
	if waker2.count() != 1 {
		t.Fatalf("Owner GET expected 1 wake, got %d", waker2.count())
	}

	// 6. Paused room NEVER wakes on Owner GET or same-origin POST ?wake=1.
	waker3 := &fakeWaker{}
	pm.waker = waker3
	reqPausedOwner := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/paused/", nil)
	reqPausedOwner = reqPausedOwner.WithContext(WithOwnerAuthenticated(reqPausedOwner.Context(), true))
	recPausedOwner := httptest.NewRecorder()
	pm.ServeHTTP(recPausedOwner, reqPausedOwner)
	reqPausedPost := httptest.NewRequest(http.MethodPost, "https://neko.example.test/room/paused/?wake=1", nil)
	reqPausedPost.Header.Set("Origin", "https://neko.example.test")
	recPausedPost := httptest.NewRecorder()
	pm.ServeHTTP(recPausedPost, reqPausedPost)
	if waker3.count() != 0 || !strings.Contains(recPausedOwner.Body.String(), "Room is paused!") || !strings.Contains(recPausedPost.Body.String(), "Room is paused!") {
		t.Fatalf("paused room must never wake: count=%d", waker3.count())
	}
}

func TestWaitKeyingByRoomPrefixAndActivityTracking(t *testing.T) {
	act := &fakeActivity{}
	pm := NewWithOptions(nil, Options{
		WaitEnabled: true,
		Activity:    act,
	})
	pm.ctx, pm.cancel = context.WithCancel(context.Background())
	defer pm.cancel()
	pm.handlers.Insert("/room/work", &entry{id: "aaaaaaaaaaaa", roomName: "work", running: true, ready: false})

	// Waiting on a subpath registers under the room prefix "/room/work" so RoomEventReady wakes it.
	done := make(chan string, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/sub/path?wait", nil)
		rec := httptest.NewRecorder()
		pm.ServeHTTP(rec, req)
		done <- rec.Body.String()
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		pm.waitMu.RLock()
		_, ok := pm.waitChans["/room/work"]
		pm.waitMu.RUnlock()
		if ok {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	pm.waitMu.Lock()
	ch, ok := pm.waitChans["/room/work"]
	if ok {
		close(ch.signal)
		delete(pm.waitChans, "/room/work")
	}
	pm.waitMu.Unlock()
	if !ok {
		t.Fatal("waitChan was not keyed by room prefix /room/work")
	}
	select {
	case body := <-done:
		if body != "ready" {
			t.Fatalf("wait returned %q, want ready", body)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for waitForPath to unblock")
	}

	// Running + ready room tracks HTTP Touch and WebSocket Begin/EndHumanSession.
	pm.handlers.Insert("/room/work", &entry{
		id:       "aaaaaaaaaaaa",
		roomName: "work",
		running:  true,
		ready:    true,
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	})
	recHTTP := httptest.NewRecorder()
	pm.ServeHTTP(recHTTP, httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/", nil))
	reqWS := httptest.NewRequest(http.MethodGet, "https://neko.example.test/room/work/api/ws", nil)
	reqWS.Header.Set("Upgrade", "websocket")
	recWS := httptest.NewRecorder()
	pm.ServeHTTP(recWS, reqWS)

	if act.touches != 2 || act.begins != 1 || act.ends != 1 {
		t.Fatalf("unexpected activity counts: touches=%d begins=%d ends=%d", act.touches, act.begins, act.ends)
	}
}
