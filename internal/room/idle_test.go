package room

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dockerContainer "github.com/docker/docker/api/types/container"
	"github.com/rs/zerolog"

	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/types"
)

func addGovernanceRoom(fake *fakeGovernanceDocker, cfg *config.Room, shortID, name string, running, paused bool, extraLabels map[string]string) string {
	fullID := shortID + strings.Repeat("0", 64-len(shortID))
	labels := map[string]string{
		"m1k1o.neko_rooms.instance":     cfg.InstanceName,
		"m1k1o.neko_rooms.name":         name,
		"m1k1o.neko_rooms.neko_image":   "neko-chromium:test",
		"m1k1o.neko_rooms.api_version":  "3",
		"m1k1o.neko_rooms.mux":          "59000",
		"m1k1o.neko_rooms.network_mode": config.NetworkModeRelay,
	}
	for k, v := range extraLabels {
		labels[k] = v
	}
	status := "exited"
	if paused {
		status = "paused"
	} else if running {
		status = "running"
	}
	fake.containers[fullID] = dockerContainer.InspectResponse{
		ContainerJSONBase: &dockerContainer.ContainerJSONBase{
			ID:         fullID,
			Name:       "/" + cfg.InstanceName + "-" + name,
			HostConfig: &dockerContainer.HostConfig{},
			State:      &dockerContainer.State{Running: running, Paused: paused, Status: status},
		},
		Config: &dockerContainer.Config{
			Image:  "neko-chromium:test",
			Labels: labels,
		},
	}
	return fullID
}

func TestIdleReapingRulesAndSessionsAndLabels(t *testing.T) {
	cfg := networkConfig(config.NetworkModeRelay, true)
	cfg.IdleStopTimeout = 30 * time.Minute
	cfg.WakeOnDemand = true
	manager, fake := newGovernanceManager(t, cfg)

	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	manager.activity.now = func() time.Time { return now }

	addGovernanceRoom(fake, cfg, "111111111111", "idle-room", true, false, nil)
	addGovernanceRoom(fake, cfg, "222222222222", "human-busy", true, false, nil)
	addGovernanceRoom(fake, cfg, "333333333333", "agent-busy", true, false, nil)
	addGovernanceRoom(fake, cfg, "444444444444", "exempt-room", true, false, map[string]string{
		"m1k1o.neko_rooms.x-idle_stop": "false",
	})
	addGovernanceRoom(fake, cfg, "555555555555", "short-timeout", true, false, map[string]string{
		"m1k1o.neko_rooms.x-idle_timeout": "5m",
	})
	addGovernanceRoom(fake, cfg, "666666666666", "paused-room", false, true, nil)

	// Seed all running rooms at t=0 (simulates Manager startup seeding).
	for _, name := range []string{"idle-room", "human-busy", "agent-busy", "exempt-room", "short-timeout"} {
		manager.activity.Seed(name)
	}
	manager.activity.BeginHumanSession("human-busy")
	manager.activity.BeginAgentSession("agent-busy")

	// At t=0, no room is reaped (startup seeding protects running rooms).
	manager.SweepIdleRooms(context.Background())
	if len(fake.stops) != 0 {
		t.Fatalf("expected 0 stops right after startup seeding, got %v", fake.stops)
	}

	// At t=6m, only short-timeout (5m) should be stopped.
	now = now.Add(6 * time.Minute)
	manager.SweepIdleRooms(context.Background())
	if len(fake.stops) != 1 || fake.stops[0] != "555555555555" {
		t.Fatalf("at 6m expected only short-timeout stopped, got %v", fake.stops)
	}

	// At t=35m, idle-room is stopped; human-busy, agent-busy, exempt-room, paused-room stay untouched.
	now = now.Add(29 * time.Minute)
	manager.SweepIdleRooms(context.Background())
	if len(fake.stops) != 2 || fake.stops[1] != "111111111111" {
		t.Fatalf("at 35m expected idle-room stopped, got %v", fake.stops)
	}

	// Ending human and agent sessions resets lastActivity to now (35m), so they are NOT stopped yet.
	manager.activity.EndHumanSession("human-busy")
	manager.activity.EndAgentSession("agent-busy")
	manager.SweepIdleRooms(context.Background())
	if len(fake.stops) != 2 {
		t.Fatalf("expected sessions ending to refresh lastActivity, got stops %v", fake.stops)
	}

	// 31 minutes after sessions ended, both human-busy and agent-busy are now idle and stopped.
	now = now.Add(31 * time.Minute)
	manager.SweepIdleRooms(context.Background())
	if len(fake.stops) != 4 {
		t.Fatalf("expected human-busy and agent-busy stopped after 31m idle, got %v", fake.stops)
	}
	if !fake.containers["444444444444"+strings.Repeat("0", 52)].State.Running {
		t.Fatal("exempt-room was unexpectedly stopped")
	}
}

func TestStopForIdleProceedsWhenCheckpointFails(t *testing.T) {
	cfg := networkConfig(config.NetworkModeRelay, true)
	cfg.StorageEnabled = true
	cfg.StorageInternal = t.TempDir()
	cfg.StorageExternal = "/host/rooms-data"
	cfg.IdleStopTimeout = 10 * time.Minute
	manager, fake := newGovernanceManager(t, cfg)
	manager.idleCheckpointTimeout = 200 * time.Millisecond
	// Simulate a wedged Chromium CDP endpoint that always refuses connections.
	manager.cdpDial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused: wedged chromium")
	}

	// Create a bound profile so checkpointProfile actually runs and fails.
	reg := &profileRegistry{
		Version: 1,
		Profiles: []*profileRecord{{
			BrowserProfile: types.BrowserProfile{ID: "prof1", Name: "wedged", RoomID: "aaaaaaaaaaaa"},
			Root:           "profiles/prof1",
		}},
	}
	if err := manager.saveProfiles(reg); err != nil {
		t.Fatal(err)
	}
	fullID := addGovernanceRoom(fake, cfg, "aaaaaaaaaaaa", "wedged", true, false, map[string]string{
		profileLabel: "prof1",
	})
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	manager.activity.now = func() time.Time { return now }
	manager.activity.Seed("wedged")
	now = now.Add(15 * time.Minute)

	if err := manager.StopForIdle(context.Background(), "aaaaaaaaaaaa"); err != nil {
		t.Fatalf("StopForIdle failed when checkpoint failed: %v", err)
	}
	if fake.containers[fullID].State.Running {
		t.Fatal("wedged container was not stopped despite failed checkpoint")
	}
}

func TestWakeAndWaitCDPCoalescesAndRespectsPaused(t *testing.T) {
	cfg := networkConfig(config.NetworkModeRelay, true)
	cfg.WakeOnDemand = true
	cfg.WakeTimeout = 5 * time.Second
	manager, fake := newGovernanceManager(t, cfg)
	manager.cdpReadyPollInterval = 20 * time.Millisecond

	addGovernanceRoom(fake, cfg, "aaaaaaaaaaaa", "sleepy", false, false, nil)
	addGovernanceRoom(fake, cfg, "bbbbbbbbbbbb", "paused", false, true, nil)

	// Paused room must NOT be woken.
	if err := manager.WakeAndWaitCDP(context.Background(), "bbbbbbbbbbbb"); !errors.Is(err, types.ErrRoomPaused) {
		t.Fatalf("expected ErrRoomPaused for paused room, got %v", err)
	}
	if len(fake.starts) != 0 {
		t.Fatalf("paused room triggered start: %v", fake.starts)
	}

	// Fake CDP server becomes ready on 3rd probe.
	var probes atomic.Int32
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Browser":"Chrome"}`))
	}))
	defer cdpSrv.Close()
	cdpURL, _ := url.Parse(cdpSrv.URL)
	manager.cdpDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, cdpURL.Host)
	}

	// Fire 4 concurrent WakeAndWaitCDP calls: they must coalesce to 1 start and all succeed.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- manager.WakeAndWaitCDP(context.Background(), "aaaaaaaaaaaa")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("WakeAndWaitCDP failed: %v", err)
		}
	}
	if len(fake.starts) != 1 {
		t.Fatalf("expected coalesced single ContainerStart, got %d starts", len(fake.starts))
	}
}

func TestWaitForRoomReadyTCPProbesDirectly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var attempts atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ev := &events{
		logger:            zerolog.Nop(),
		config:            &config.Room{InstanceNetwork: "neko-rooms-net"},
		roomsReadyCh:      make(chan roomReady, 1),
		roomsReady:        map[string]struct{}{},
		ctx:               ctx,
		cancel:            cancel,
		readyPollInterval: 20 * time.Millisecond,
		readyTimeout:      2 * time.Second,
		dialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "112233445566:8080" {
				t.Errorf("unexpected tcp dial addr %q", addr)
			}
			if attempts.Add(1) < 2 {
				return nil, errors.New("not listening yet")
			}
			return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
		},
	}

	ev.waitForRoomReady("112233445566", map[string]string{"m1k1o.neko_rooms.proxy.port": "8080"})

	select {
	case got := <-ev.roomsReadyCh:
		if got.id != "112233445566" {
			t.Fatalf("unexpected ready id %q", got.id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for direct TCP room ready signal")
	}
	ev.wg.Wait()
}
