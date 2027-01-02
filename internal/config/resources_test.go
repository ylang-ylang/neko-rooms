package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func TestParseByteSizeAndMemorySwap(t *testing.T) {
	valid := []struct {
		raw  string
		want int64
	}{
		{"", 0},
		{"0", 0},
		{"3221225472", 3221225472},
		{"512B", 512},
		{"512MiB", 512 * 1024 * 1024},
		{"1536MiB", 1536 * 1024 * 1024},
		{"3GiB", 3 * 1024 * 1024 * 1024},
		{"3g", 3 * 1024 * 1024 * 1024},
		{"1.5GiB", 1536 * 1024 * 1024},
		{"500MB", 500_000_000},
		{"2GB", 2_000_000_000},
		{"1024KiB", 1024 * 1024},
	}
	for _, tc := range valid {
		got, err := ParseByteSize(tc.raw)
		if err != nil {
			t.Fatalf("ParseByteSize(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseByteSize(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	for _, bad := range []string{"-1", "-512MiB", "abc", "3XB", "1.2.3GiB"} {
		if _, err := ParseByteSize(bad); err == nil {
			t.Fatalf("ParseByteSize(%q) expected error, got nil", bad)
		}
	}

	if got, err := ParseMemorySwap("-1"); err != nil || got != -1 {
		t.Fatalf("ParseMemorySwap(-1) = (%d, %v), want (-1, nil)", got, err)
	}
	if got, err := ParseMemorySwap("3GiB"); err != nil || got != 3*1024*1024*1024 {
		t.Fatalf("ParseMemorySwap(3GiB) = (%d, %v)", got, err)
	}
}

func TestRoomDefaultResourcesAndIdleWakeConfigContract(t *testing.T) {
	cfg, _ := newRoomConfig(t)
	cfg.Set()

	// Upstream defaults must remain disabled/zero for backward compatibility.
	if cfg.DefaultResources != (DefaultResources{}) {
		t.Fatalf("unexpected non-zero default resources: %+v", cfg.DefaultResources)
	}
	if cfg.IdleStopTimeout != 0 || cfg.IdleCheckInterval != time.Minute || cfg.WakeOnDemand || cfg.WakeTimeout != 25*time.Second {
		t.Fatalf("unexpected idle/wake defaults: timeout=%v interval=%v wake=%v wakeTimeout=%v",
			cfg.IdleStopTimeout, cfg.IdleCheckInterval, cfg.WakeOnDemand, cfg.WakeTimeout)
	}

	t.Setenv("NEKO_ROOMS_DEFAULT_MEMORY", "3GiB")
	t.Setenv("NEKO_ROOMS_DEFAULT_MEMORY_RESERVATION", "1536MiB")
	t.Setenv("NEKO_ROOMS_DEFAULT_MEMORY_SWAP", "3GiB")
	t.Setenv("NEKO_ROOMS_DEFAULT_CPUS", "2")
	t.Setenv("NEKO_ROOMS_DEFAULT_CPU_SHARES", "512")
	t.Setenv("NEKO_ROOMS_DEFAULT_PIDS_LIMIT", "768")
	t.Setenv("NEKO_ROOMS_DEFAULT_SHM_SIZE", "512MiB")
	t.Setenv("NEKO_ROOMS_DEFAULT_OOM_SCORE_ADJ", "300")
	t.Setenv("NEKO_ROOMS_IDLE_STOP_TIMEOUT", "30m")
	t.Setenv("NEKO_ROOMS_IDLE_CHECK_INTERVAL", "45s")
	t.Setenv("NEKO_ROOMS_WAKE_ON_DEMAND", "true")
	t.Setenv("NEKO_ROOMS_WAKE_TIMEOUT", "20s")

	cfg.Set()
	wantRes := DefaultResources{
		Memory:            3 * 1024 * 1024 * 1024,
		MemoryReservation: 1536 * 1024 * 1024,
		MemorySwap:        3 * 1024 * 1024 * 1024,
		NanoCPUs:          2_000_000_000,
		CPUShares:         512,
		PidsLimit:         768,
		ShmSize:           512 * 1024 * 1024,
		OomScoreAdj:       300,
	}
	if cfg.DefaultResources != wantRes {
		t.Fatalf("DefaultResources = %+v, want %+v", cfg.DefaultResources, wantRes)
	}
	if cfg.IdleStopTimeout != 30*time.Minute || cfg.IdleCheckInterval != 45*time.Second || !cfg.WakeOnDemand || cfg.WakeTimeout != 20*time.Second {
		t.Fatalf("idle/wake env values mismatch: timeout=%v interval=%v wake=%v wakeTimeout=%v",
			cfg.IdleStopTimeout, cfg.IdleCheckInterval, cfg.WakeOnDemand, cfg.WakeTimeout)
	}
}

func TestInvalidResourceAndIdleConfigPanicsOnSet(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]any
		want   string
	}{
		{"bad memory", map[string]any{"default.memory": "not-a-size"}, "default.memory"},
		{"reservation >= memory", map[string]any{"default.memory": "2GiB", "default.memory_reservation": "2GiB"}, "default.memory_reservation"},
		{"swap < memory", map[string]any{"default.memory": "3GiB", "default.memory_swap": "1GiB"}, "default.memory_swap"},
		{"negative cpus", map[string]any{"default.cpus": -1.0}, "default.cpus"},
		{"bad oom score", map[string]any{"default.oom_score_adj": 1500}, "default.oom_score_adj"},
		{"negative idle timeout", map[string]any{"idle.stop_timeout": -5 * time.Minute}, "idle.stop_timeout"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := newRoomConfig(t)
			for k, v := range tc.values {
				viper.Set(k, v)
			}
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(fmt.Sprint(r), tc.want) {
					t.Fatalf("expected panic mentioning %q, got %v", tc.want, r)
				}
			}()
			cfg.Set()
		})
	}
}
