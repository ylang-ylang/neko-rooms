package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/m1k1o/neko-rooms/internal/types"
)

type wakableFakeRooms struct {
	mu       sync.Mutex
	entries  map[string]types.RoomEntry
	wakeLog  []string
	wakeFail error
}

func (f *wakableFakeRooms) GetEntryByName(_ context.Context, name string) (*types.RoomEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	entry, ok := f.entries[name]
	if !ok {
		return nil, types.ErrRoomNotFound
	}
	return &entry, nil
}

func (f *wakableFakeRooms) WakeAndWaitCDP(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wakeLog = append(f.wakeLog, id)
	if f.wakeFail != nil {
		return f.wakeFail
	}
	for name, e := range f.entries {
		if e.ID == id {
			if e.Paused {
				return types.ErrRoomPaused
			}
			e.Running = true
			f.entries[name] = e
			return nil
		}
	}
	return types.ErrRoomNotFound
}

func (f *wakableFakeRooms) wakeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.wakeLog)
}

type fakeAgentActivity struct {
	mu      sync.Mutex
	begins  int
	ends    int
	touches int
}

func (a *fakeAgentActivity) Touch(string)             { a.mu.Lock(); a.touches++; a.mu.Unlock() }
func (a *fakeAgentActivity) BeginHumanSession(string) {}
func (a *fakeAgentActivity) EndHumanSession(string)   {}
func (a *fakeAgentActivity) BeginAgentSession(string) { a.mu.Lock(); a.begins++; a.mu.Unlock() }
func (a *fakeAgentActivity) EndAgentSession(string)   { a.mu.Lock(); a.ends++; a.mu.Unlock() }

func TestAgentTransparentWakeOnStoppedRoom(t *testing.T) {
	chromium := newFakeChromium(t, "sleepy")
	rooms := &wakableFakeRooms{entries: map[string]types.RoomEntry{
		"sleepy": {Name: "sleepy", ID: "aaaaaaaaaaaa", Running: false, Paused: false},
		"paused": {Name: "paused", ID: "bbbbbbbbbbbb", Running: false, Paused: true},
	}}
	act := &fakeAgentActivity{}
	m, err := NewWithOptions(rooms, Options{
		AdminPathPrefix: "/manage",
		RoomPathPrefix:  "/room/",
		WakeOnDemand:    true,
		Activity:        act,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		u, _ := url.Parse(chromium.server.URL)
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	m.transport.DialContext = dial
	m.dialer.NetDialContext = dial

	router := chi.NewRouter()
	router.Route("/manage/api", m.Mount)
	router.Handle("/room/{roomName}/*", m)
	srv := httptest.NewServer(router)
	defer srv.Close()

	doReq := func(method, p, body, bearer string) (*http.Response, string) {
		req, err := http.NewRequest(method, srv.URL+p, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var buf strings.Builder
		b := make([]byte, 4096)
		for {
			n, rerr := res.Body.Read(b)
			if n > 0 {
				buf.Write(b[:n])
			}
			if rerr != nil {
				break
			}
		}
		return res, buf.String()
	}

	// 1. Unauthorized call to /json/version on stopped room returns 401 and NEVER wakes.
	res, _ := doReq(http.MethodGet, "/room/sleepy/json/version", "", "")
	if res.StatusCode != http.StatusUnauthorized || rooms.wakeCount() != 0 {
		t.Fatalf("unauthorized request status=%d wakes=%d", res.StatusCode, rooms.wakeCount())
	}

	// 2. Creating approval request and calling /agent/me on stopped room must NOT trigger wake.
	resCreate, createBody := doReq(http.MethodPost, "/room/sleepy/agent/requests", `{"label":"bot: wake"}`, "")
	if resCreate.StatusCode != http.StatusCreated {
		t.Fatalf("create request failed: %d %s", resCreate.StatusCode, createBody)
	}
	var created struct {
		RequestID string `json:"request_id"`
		PollToken string `json:"poll_token"`
	}
	if err := json.Unmarshal([]byte(createBody), &created); err != nil {
		t.Fatal(err)
	}
	resApprove, _ := doReq(http.MethodPost, "/manage/api/agent/rooms/sleepy/requests/"+created.RequestID+"/approve", `{}`, "")
	if resApprove.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: %d", resApprove.StatusCode)
	}
	resPickup, pickupBody := doReq(http.MethodGet, "/room/sleepy/agent/requests/"+created.RequestID, "", created.PollToken)
	if resPickup.StatusCode != http.StatusOK {
		t.Fatalf("pickup failed: %d", resPickup.StatusCode)
	}
	var pickup struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(pickupBody), &pickup); err != nil {
		t.Fatal(err)
	}
	resMe, _ := doReq(http.MethodGet, "/room/sleepy/agent/me", "", pickup.Token)
	if resMe.StatusCode != http.StatusOK || rooms.wakeCount() != 0 {
		t.Fatalf("/agent/me status=%d wakes=%d (must not wake)", resMe.StatusCode, rooms.wakeCount())
	}

	// 3. Authorized Agent CDP call on stopped room transparently wakes & returns 200 JSON!
	resVer, verBody := doReq(http.MethodGet, "/room/sleepy/json/version", "", pickup.Token)
	if resVer.StatusCode != http.StatusOK || !strings.Contains(verBody, "existing-chromium-sleepy") {
		t.Fatalf("CDP /json/version after wake got status=%d body=%s", resVer.StatusCode, verBody)
	}
	if rooms.wakeCount() != 1 {
		t.Fatalf("expected 1 transparent wake, got %d", rooms.wakeCount())
	}
	if act.begins != 1 || act.ends != 1 {
		t.Fatalf("expected BeginAgentSession/EndAgentSession balanced (1/1), got %d/%d", act.begins, act.ends)
	}

	// 4. Paused room still returns 503 and NEVER wakes even with valid Bearer key.
	_, pausedToken, err := m.registry.issue("paused", "bot: paused", 300, false)
	if err != nil {
		t.Fatal(err)
	}
	resPaused, _ := doReq(http.MethodGet, "/room/paused/json/version", "", pausedToken)
	if resPaused.StatusCode != http.StatusServiceUnavailable || rooms.wakeCount() != 1 {
		t.Fatalf("paused room should return 503 without waking: status=%d wakes=%d", resPaused.StatusCode, rooms.wakeCount())
	}
}
