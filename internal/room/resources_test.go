package room

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	dockerContainer "github.com/docker/docker/api/types/container"
	dockerFilters "github.com/docker/docker/api/types/filters"
	dockerClient "github.com/docker/docker/client"
	"github.com/rs/zerolog"
	"gopkg.in/yaml.v3"

	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/types"
)

type updateRecord struct {
	ID        string
	Resources dockerContainer.Resources
}

type fakeGovernanceDocker struct {
	mu         sync.Mutex
	containers map[string]dockerContainer.InspectResponse
	created    []createPayload
	updates    []updateRecord
	stops      []string
	starts     []string
}

func newGovernanceManager(t *testing.T, cfg *config.Room) (*RoomManagerCtx, *fakeGovernanceDocker) {
	t.Helper()
	fake := &fakeGovernanceDocker{
		containers: map[string]dockerContainer.InspectResponse{},
	}
	srv := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(srv.Close)
	cli, err := dockerClient.NewClientWithOpts(dockerClient.WithHost(srv.URL), dockerClient.WithVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	m := &RoomManagerCtx{
		config:   cfg,
		client:   cli,
		logger:   zerolog.Nop(),
		events:   &events{roomsReady: map[string]struct{}{}},
		activity: NewActivityTracker(),
	}
	m.initMu.Do(m.initRuntimeState)
	return m, fake
}

func (f *fakeGovernanceDocker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/v1.51")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == "GET" && strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Config": map[string]any{
				"Labels": map[string]string{"net.m1k1o.neko.api-version": "3"},
				"Cmd":    []string{"/usr/bin/supervisord"},
			},
		})
	case r.Method == "GET" && p == "/containers/json":
		filters, err := dockerFilters.FromJSON(r.URL.Query().Get("filters"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		result := []dockerContainer.Summary{}
		for id, c := range f.containers {
			match := true
			for _, label := range filters.Get("label") {
				key, value, _ := strings.Cut(label, "=")
				match = match && c.Config.Labels[key] == value
			}
			for _, prefix := range filters.Get("id") {
				match = match && strings.HasPrefix(id, prefix)
			}
			if match {
				status := "Exited (0) 1 minute ago"
				if c.State.Running {
					status = "Up 1 minute (healthy)"
				} else if c.State.Paused {
					status = "Up 1 minute (Paused)"
				}
				result = append(result, dockerContainer.Summary{
					ID:     id,
					Names:  []string{c.Name},
					Image:  c.Config.Image,
					Labels: c.Config.Labels,
					State:  c.State.Status,
					Status: status,
					Mounts: c.Mounts,
				})
			}
		}
		_ = json.NewEncoder(w).Encode(result)
	case r.Method == "POST" && p == "/containers/create":
		var payload createPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		f.created = append(f.created, payload)
		id := fmt.Sprintf("%012x", len(f.created)) + strings.Repeat("b", 52)
		f.containers[id] = dockerContainer.InspectResponse{
			ContainerJSONBase: &dockerContainer.ContainerJSONBase{
				ID:         id,
				Name:       "/" + r.URL.Query().Get("name"),
				HostConfig: payload.HostConfig,
				State:      &dockerContainer.State{Status: "created"},
			},
			Config: &payload.Config,
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(dockerContainer.CreateResponse{ID: id})
	case r.Method == "GET" && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/json")
		for fullID, c := range f.containers {
			if strings.HasPrefix(fullID, id) {
				_ = json.NewEncoder(w).Encode(c)
				return
			}
		}
		http.Error(w, `{"message":"not found"}`, 404)
	case r.Method == "POST" && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/update"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/update")
		var cfg dockerContainer.UpdateConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		for fullID, c := range f.containers {
			if !strings.HasPrefix(fullID, id) {
				continue
			}
			hc := *c.HostConfig
			if cfg.Memory != 0 {
				hc.Memory = cfg.Memory
			}
			if cfg.MemoryReservation != 0 {
				hc.MemoryReservation = cfg.MemoryReservation
			}
			if cfg.MemorySwap != 0 {
				hc.MemorySwap = cfg.MemorySwap
			}
			if cfg.NanoCPUs != 0 {
				hc.NanoCPUs = cfg.NanoCPUs
			}
			if cfg.CPUShares != 0 {
				hc.CPUShares = cfg.CPUShares
			}
			if cfg.PidsLimit != nil {
				v := *cfg.PidsLimit
				hc.PidsLimit = &v
			}
			c.HostConfig = &hc
			f.containers[fullID] = c
			f.updates = append(f.updates, updateRecord{ID: fullID[:12], Resources: cfg.Resources})
			_ = json.NewEncoder(w).Encode(dockerContainer.UpdateResponse{})
			return
		}
		http.Error(w, `{"message":"not found"}`, 404)
	case r.Method == "POST" && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/stop"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/stop")
		for fullID, c := range f.containers {
			if !strings.HasPrefix(fullID, id) {
				continue
			}
			st := *c.State
			st.Running, st.Paused, st.Status = false, false, "exited"
			c.State = &st
			f.containers[fullID] = c
			f.stops = append(f.stops, fullID[:12])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, `{"message":"not found"}`, 404)
	case r.Method == "POST" && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/start"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/start")
		for fullID, c := range f.containers {
			if !strings.HasPrefix(fullID, id) {
				continue
			}
			st := *c.State
			st.Running, st.Paused, st.Status = true, false, "running"
			c.State = &st
			f.containers[fullID] = c
			f.starts = append(f.starts, fullID[:12])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, `{"message":"not found"}`, 404)
	default:
		http.Error(w, `{"message":"unexpected endpoint: `+r.Method+` `+p+`"}`, 500)
	}
}

func TestCreateAppliesDefaultQuotasAndRoundTripsSettingsAndCompose(t *testing.T) {
	cfg := networkConfig(config.NetworkModeRelay, true)
	cfg.DefaultResources = config.DefaultResources{
		Memory:            3 * 1024 * 1024 * 1024,
		MemoryReservation: 1536 * 1024 * 1024,
		NanoCPUs:          2_000_000_000,
		CPUShares:         512,
		PidsLimit:         768,
		ShmSize:           512 * 1024 * 1024,
		OomScoreAdj:       300,
	}
	manager, fake := newGovernanceManager(t, cfg)

	id, err := manager.Create(context.Background(), networkSettings("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	payload := fake.created[0]
	hc := payload.HostConfig
	if hc.Memory != 3*1024*1024*1024 ||
		hc.MemoryReservation != 1536*1024*1024 ||
		hc.MemorySwap != 3*1024*1024*1024 ||
		hc.NanoCPUs != 2_000_000_000 ||
		hc.CPUShares != 512 ||
		hc.PidsLimit == nil || *hc.PidsLimit != 768 ||
		hc.ShmSize != 512*1024*1024 ||
		hc.OomScoreAdj != 300 {
		t.Fatalf("default quotas not applied to HostConfig: %+v", hc)
	}

	got, err := manager.GetSettings(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Resources.Memory != hc.Memory ||
		got.Resources.MemoryReservation != hc.MemoryReservation ||
		got.Resources.MemorySwap != hc.MemorySwap ||
		got.Resources.NanoCPUs != hc.NanoCPUs ||
		got.Resources.CPUShares != hc.CPUShares ||
		got.Resources.PidsLimit == nil || *got.Resources.PidsLimit != 768 ||
		got.Resources.OomScoreAdj == nil || *got.Resources.OomScoreAdj != 300 {
		t.Fatalf("GetSettings did not round-trip new resources: %+v", got.Resources)
	}

	composeRaw, err := manager.ExportAsDockerCompose(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(composeRaw, &doc); err != nil {
		t.Fatal(err)
	}
	services := doc["services"].(map[string]any)
	svc := services["test-rooms-alpha"].(map[string]any)
	if svc["cpu_shares"] != 512 || svc["pids_limit"] != 768 || svc["oom_score_adj"] != 300 {
		t.Fatalf("ExportAsDockerCompose missing resource fields: %+v", svc)
	}

	// Explicit overrides on a second room must be preserved (not clobbered by defaults).
	custom := networkSettings("beta")
	customPids := int64(1024)
	customOom := 100
	custom.Resources = types.RoomResources{
		Memory:      4 * 1024 * 1024 * 1024,
		NanoCPUs:    3_000_000_000,
		CPUShares:   1024,
		PidsLimit:   &customPids,
		ShmSize:     1024 * 1024 * 1024,
		OomScoreAdj: &customOom,
	}
	if _, err := manager.Create(context.Background(), custom); err != nil {
		t.Fatal(err)
	}
	hc2 := fake.created[1].HostConfig
	if hc2.Memory != 4*1024*1024*1024 || hc2.MemorySwap != 4*1024*1024*1024 ||
		hc2.MemoryReservation != 1536*1024*1024 || hc2.NanoCPUs != 3_000_000_000 ||
		hc2.CPUShares != 1024 || *hc2.PidsLimit != 1024 || hc2.ShmSize != 1024*1024*1024 || hc2.OomScoreAdj != 100 {
		t.Fatalf("explicit overrides were clobbered: %+v", hc2)
	}
}

func TestReconcileResourcesUpdatesUnlimitedContainersAndPreservesOverrides(t *testing.T) {
	cfg := networkConfig(config.NetworkModeRelay, true)
	cfg.DefaultResources = config.DefaultResources{
		Memory:            3 * 1024 * 1024 * 1024,
		MemoryReservation: 1536 * 1024 * 1024,
		NanoCPUs:          2_000_000_000,
		CPUShares:         512,
		PidsLimit:         768,
	}
	manager, fake := newGovernanceManager(t, cfg)

	customPids := int64(2048)
	// 1. Running unlimited room
	fake.containers["aaaaaaaaaaaa"+strings.Repeat("0", 52)] = dockerContainer.InspectResponse{
		ContainerJSONBase: &dockerContainer.ContainerJSONBase{
			ID:         "aaaaaaaaaaaa" + strings.Repeat("0", 52),
			Name:       "/test-rooms-ylangs",
			HostConfig: &dockerContainer.HostConfig{},
			State:      &dockerContainer.State{Running: true, Status: "running"},
		},
		Config: &dockerContainer.Config{
			Image: "neko:test",
			Labels: map[string]string{
				"m1k1o.neko_rooms.instance": cfg.InstanceName,
				"m1k1o.neko_rooms.name":     "ylangs",
			},
		},
	}
	// 2. Stopped standalone room (no profile label) with zero limits
	fake.containers["bbbbbbbbbbbb"+strings.Repeat("0", 52)] = dockerContainer.InspectResponse{
		ContainerJSONBase: &dockerContainer.ContainerJSONBase{
			ID:         "bbbbbbbbbbbb" + strings.Repeat("0", 52),
			Name:       "/test-rooms-camoucat",
			HostConfig: &dockerContainer.HostConfig{},
			State:      &dockerContainer.State{Running: false, Status: "exited"},
		},
		Config: &dockerContainer.Config{
			Image: "firefox:test",
			Labels: map[string]string{
				"m1k1o.neko_rooms.instance": cfg.InstanceName,
				"m1k1o.neko_rooms.name":     "camoucat",
			},
		},
	}
	// 3. Room that already has explicit non-zero limits (must NOT be overwritten)
	fake.containers["cccccccccccc"+strings.Repeat("0", 52)] = dockerContainer.InspectResponse{
		ContainerJSONBase: &dockerContainer.ContainerJSONBase{
			ID:   "cccccccccccc" + strings.Repeat("0", 52),
			Name: "/test-rooms-custom",
			HostConfig: &dockerContainer.HostConfig{
				Resources: dockerContainer.Resources{
					Memory:            6 * 1024 * 1024 * 1024,
					MemoryReservation: 2 * 1024 * 1024 * 1024,
					MemorySwap:        6 * 1024 * 1024 * 1024,
					NanoCPUs:          4_000_000_000,
					CPUShares:         1024,
					PidsLimit:         &customPids,
				},
			},
			State: &dockerContainer.State{Running: true, Status: "running"},
		},
		Config: &dockerContainer.Config{
			Image: "neko:test",
			Labels: map[string]string{
				"m1k1o.neko_rooms.instance": cfg.InstanceName,
				"m1k1o.neko_rooms.name":     "custom",
			},
		},
	}

	if err := manager.ReconcileResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.updates) != 2 {
		t.Fatalf("expected 2 ContainerUpdate calls (ylangs + camoucat), got %d: %+v", len(fake.updates), fake.updates)
	}
	for _, id := range []string{"aaaaaaaaaaaa" + strings.Repeat("0", 52), "bbbbbbbbbbbb" + strings.Repeat("0", 52)} {
		hc := fake.containers[id].HostConfig
		if hc.Memory != 3*1024*1024*1024 ||
			hc.MemoryReservation != 1536*1024*1024 ||
			hc.MemorySwap != 3*1024*1024*1024 ||
			hc.NanoCPUs != 2_000_000_000 ||
			hc.CPUShares != 512 ||
			hc.PidsLimit == nil || *hc.PidsLimit != 768 {
			t.Fatalf("container %s not reconciled as expected: %+v", id[:12], hc)
		}
	}
	// Custom container untouched
	hcCustom := fake.containers["cccccccccccc"+strings.Repeat("0", 52)].HostConfig
	if hcCustom.Memory != 6*1024*1024*1024 || hcCustom.NanoCPUs != 4_000_000_000 || *hcCustom.PidsLimit != 2048 {
		t.Fatalf("custom container limits were overwritten: %+v", hcCustom)
	}

	// Second run must be idempotent (0 additional updates).
	if err := manager.ReconcileResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.updates) != 2 {
		t.Fatalf("expected idempotent second ReconcileResources with 0 new updates, got %d total", len(fake.updates))
	}
}
