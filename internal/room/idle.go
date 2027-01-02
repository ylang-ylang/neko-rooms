package room

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	dockerContainer "github.com/docker/docker/api/types/container"

	"github.com/m1k1o/neko-rooms/internal/types"
)

const (
	idleCheckpointTimeout = 8 * time.Second
	defaultWakeTimeout    = 25 * time.Second
	cdpReadyPollInterval  = 250 * time.Millisecond
)

type wakeFlight struct {
	done chan struct{}
	err  error
}

// Activity returns the shared ActivityTracker for this RoomManagerCtx.
func (manager *RoomManagerCtx) Activity() *ActivityTracker {
	manager.initMu.Do(manager.initRuntimeState)
	return manager.activity
}

func (manager *RoomManagerCtx) initRuntimeState() {
	if manager.activity == nil {
		manager.activity = NewActivityTracker()
	}
	if manager.roomLocks == nil {
		manager.roomLocks = make(map[string]*sync.Mutex)
	}
	if manager.startFlights == nil {
		manager.startFlights = make(map[string]*wakeFlight)
	}
}

func (manager *RoomManagerCtx) roomMutex(id string) *sync.Mutex {
	manager.initMu.Do(manager.initRuntimeState)
	key := id
	if len(key) > 12 {
		key = key[:12]
	}
	manager.roomLocksMu.Lock()
	defer manager.roomLocksMu.Unlock()
	mu, ok := manager.roomLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		manager.roomLocks[key] = mu
	}
	return mu
}

// effectiveIdlePolicy resolves whether a room is exempt from idle auto-stop
// and what idle timeout applies, honoring per-room m1k1o.neko_rooms.x-* labels:
//   - x-idle_stop=false|0|no|off -> exempt
//   - x-idle_timeout=<duration>  -> overrides global IdleStopTimeout (0/off exempts)
func (manager *RoomManagerCtx) effectiveIdlePolicy(userLabels map[string]string) (exempt bool, timeout time.Duration) {
	if manager.config != nil {
		timeout = manager.config.IdleStopTimeout
	}
	if val, ok := userLabels["idle_stop"]; ok {
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "false", "0", "no", "off":
			return true, 0
		}
	}
	if val, ok := userLabels["idle_timeout"]; ok {
		trimmed := strings.TrimSpace(val)
		lower := strings.ToLower(trimmed)
		if lower == "0" || lower == "off" || lower == "false" || lower == "disabled" {
			return true, 0
		}
		if d, err := time.ParseDuration(trimmed); err == nil {
			if d <= 0 {
				return true, 0
			}
			timeout = d
		} else {
			manager.logger.Warn().Str("value", trimmed).Err(err).
				Msg("invalid x-idle_timeout label; falling back to global idle timeout")
		}
	}
	if timeout <= 0 {
		return true, 0
	}
	return false, timeout
}

// StopForIdle stops a running room if (after acquiring the per-room lock) it
// is still running, unpaused, not exempt, and idle past its effective timeout.
// Profile checkpointing is best-effort with a bounded timeout so a frozen
// browser can never block idle reclamation.
func (manager *RoomManagerCtx) StopForIdle(ctx context.Context, id string) error {
	manager.initMu.Do(manager.initRuntimeState)
	roomMu := manager.roomMutex(id)
	roomMu.Lock()
	defer roomMu.Unlock()

	container, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return err
	}
	if container.State == nil || !container.State.Running || container.State.Paused {
		return nil
	}

	labels, err := manager.extractLabels(container.Config.Labels)
	if err != nil {
		return err
	}
	exempt, timeout := manager.effectiveIdlePolicy(labels.UserDefined)
	if exempt || timeout <= 0 {
		return nil
	}
	if !manager.activity.IsIdle(labels.Name, timeout) {
		return nil
	}

	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()

	// Re-check activity once more under lifecycle lock to close any race with
	// an incoming connection or wake.
	if !manager.activity.IsIdle(labels.Name, timeout) {
		return nil
	}

	profile, err := manager.containerProfile(container)
	if err != nil {
		manager.logger.Warn().Str("id", id).Str("room", labels.Name).Err(err).
			Msg("idle stop: failed to resolve profile; continuing with container stop")
	} else if profile != nil {
		cpTimeout := idleCheckpointTimeout
		if manager.idleCheckpointTimeout > 0 {
			cpTimeout = manager.idleCheckpointTimeout
		}
		cpCtx, cancel := context.WithTimeout(ctx, cpTimeout)
		cpErr := manager.checkpointProfile(cpCtx, container, profile)
		cancel()
		if cpErr != nil {
			manager.logger.Warn().Str("id", id).Str("room", labels.Name).Err(cpErr).
				Msg("idle stop: profile checkpoint failed; proceeding with ContainerStop")
		}
	}

	stopTimeout := 10
	if manager.config != nil {
		stopTimeout = manager.config.StopTimeoutSec
	}
	if err := manager.client.ContainerStop(ctx, id, dockerContainer.StopOptions{
		Signal:  "SIGTERM",
		Timeout: &stopTimeout,
	}); err != nil {
		return err
	}

	manager.logger.Info().
		Str("id", container.ID[:min(12, len(container.ID))]).
		Str("room", labels.Name).
		Dur("idle_timeout", timeout).
		Msg("stopped idle room container")
	return nil
}

// IsWaking reports whether a singleflight wake/start is currently running for id.
func (manager *RoomManagerCtx) IsWaking(id string) bool {
	manager.initMu.Do(manager.initRuntimeState)
	key := id
	if len(key) > 12 {
		key = key[:12]
	}
	manager.wakeMu.Lock()
	_, ok := manager.startFlights[key]
	manager.wakeMu.Unlock()
	return ok
}

// WakeAsync triggers an idempotent background wake for a stopped room (used by
// the human room lobby). Concurrent callers for the same room share one flight.
func (manager *RoomManagerCtx) WakeAsync(id string) {
	manager.initMu.Do(manager.initRuntimeState)
	_ = manager.startWakeFlight(id)
}

// Wake starts a stopped room (coalesced per room) and waits for ContainerStart
// + optional profile restore to finish. Paused rooms return types.ErrRoomPaused.
func (manager *RoomManagerCtx) Wake(ctx context.Context, id string) error {
	manager.initMu.Do(manager.initRuntimeState)
	flight := manager.startWakeFlight(id)
	select {
	case <-flight.done:
		return flight.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WakeAndWaitCDP wakes a stopped room (coalesced per room) and waits until
// Chromium CDP discovery (/json/version on :9223) returns HTTP 200, up to the
// configured WakeTimeout (or ctx cancellation).
func (manager *RoomManagerCtx) WakeAndWaitCDP(ctx context.Context, id string) error {
	manager.initMu.Do(manager.initRuntimeState)
	wakeTimeout := defaultWakeTimeout
	if manager.config != nil && manager.config.WakeTimeout > 0 {
		wakeTimeout = manager.config.WakeTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()

	if err := manager.Wake(waitCtx, id); err != nil {
		return err
	}
	return manager.waitForCDPReady(waitCtx, id)
}

func (manager *RoomManagerCtx) startWakeFlight(id string) *wakeFlight {
	key := id
	if len(key) > 12 {
		key = key[:12]
	}
	manager.wakeMu.Lock()
	if existing, ok := manager.startFlights[key]; ok {
		manager.wakeMu.Unlock()
		return existing
	}
	flight := &wakeFlight{done: make(chan struct{})}
	manager.startFlights[key] = flight
	manager.wakeMu.Unlock()

	wakeTimeout := defaultWakeTimeout
	if manager.config != nil && manager.config.WakeTimeout > 0 {
		wakeTimeout = manager.config.WakeTimeout
	}

	go func() {
		defer func() {
			manager.wakeMu.Lock()
			delete(manager.startFlights, key)
			manager.wakeMu.Unlock()
			close(flight.done)
		}()

		flightCtx, cancel := context.WithTimeout(context.Background(), wakeTimeout)
		defer cancel()

		roomMu := manager.roomMutex(key)
		roomMu.Lock()
		defer roomMu.Unlock()

		container, err := manager.inspectContainer(flightCtx, key)
		if err != nil {
			flight.err = err
			return
		}
		roomName := ""
		if container.Config != nil {
			roomName = container.Config.Labels["m1k1o.neko_rooms.name"]
		}
		if container.State != nil && container.State.Paused {
			flight.err = types.ErrRoomPaused
			return
		}
		if roomName != "" {
			manager.activity.Touch(roomName)
		}
		if container.State != nil && container.State.Running {
			return
		}
		if err := manager.Start(flightCtx, key); err != nil {
			flight.err = err
			return
		}
		if roomName != "" {
			manager.activity.Touch(roomName)
		}
		manager.logger.Info().
			Str("id", key).
			Str("room", roomName).
			Msg("woke stopped room container on demand")
	}()

	return flight
}

func (manager *RoomManagerCtx) waitForCDPReady(ctx context.Context, id string) error {
	shortID := id
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	dial := manager.cdpDial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 2 * time.Second}).DialContext
	}
	transport := &http.Transport{
		DialContext:           dial,
		ResponseHeaderTimeout: 2 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	probe := func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+shortID+":9223/json/version", nil)
		if err != nil {
			return false
		}
		req.Host = "127.0.0.1:9222"
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}

	if probe() {
		return nil
	}

	interval := cdpReadyPollInterval
	if manager.cdpReadyPollInterval > 0 {
		interval = manager.cdpReadyPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for room %s CDP readiness: %w", shortID, ctx.Err())
		case <-ticker.C:
			if probe() {
				return nil
			}
		}
	}
}

func (manager *RoomManagerCtx) startIdleLoop() {
	manager.initMu.Do(manager.initRuntimeState)
	ctx, cancel := context.WithCancel(context.Background())
	manager.idleCancel = cancel

	// Seed activity for all currently running rooms so restarting Manager never
	// immediately reaps active rooms based on old Docker StartedAt timestamps.
	if containers, err := manager.listContainers(ctx, nil); err != nil {
		manager.logger.Warn().Err(err).Msg("idle tracker: unable to seed running rooms at startup")
	} else {
		for _, c := range containers {
			if c.State == "running" {
				if name := c.Labels["m1k1o.neko_rooms.name"]; name != "" {
					manager.activity.Seed(name)
				}
			}
		}
	}

	// Listen for room lifecycle events to reset/forget activity timestamps.
	msgs, errs := manager.events.Events(ctx)
	manager.idleWg.Add(1)
	go func() {
		defer manager.idleWg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-errs:
				if !ok {
					return
				}
			case msg, ok := <-msgs:
				if !ok {
					return
				}
				name := msg.ContainerLabels["m1k1o.neko_rooms.name"]
				if name == "" {
					continue
				}
				switch msg.Action {
				case types.RoomEventStarted, types.RoomEventReady:
					manager.activity.Reset(name)
				case types.RoomEventDestroyed:
					manager.activity.Forget(name)
				}
			}
		}
	}()

	if manager.config == nil || manager.config.IdleStopTimeout <= 0 {
		return
	}

	interval := manager.config.IdleCheckInterval
	if interval <= 0 {
		interval = time.Minute
	}
	manager.logger.Info().
		Dur("idle_stop_timeout", manager.config.IdleStopTimeout).
		Dur("check_interval", interval).
		Bool("wake_on_demand", manager.config.WakeOnDemand).
		Msg("idle room auto-stop enabled")

	manager.idleWg.Add(1)
	go func() {
		defer manager.idleWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				manager.sweepIdleRooms(ctx)
			}
		}
	}()
}

func (manager *RoomManagerCtx) stopIdleLoop() {
	if manager.idleCancel != nil {
		manager.idleCancel()
	}
	manager.idleWg.Wait()
}

// SweepIdleRooms checks all currently running rooms once and stops any that
// have exceeded their idle timeout with zero active human or agent sessions.
func (manager *RoomManagerCtx) SweepIdleRooms(ctx context.Context) {
	manager.sweepIdleRooms(ctx)
}

func (manager *RoomManagerCtx) sweepIdleRooms(ctx context.Context) {
	manager.initMu.Do(manager.initRuntimeState)
	containers, err := manager.listContainers(ctx, nil)
	if err != nil {
		manager.logger.Warn().Err(err).Msg("idle sweep: failed to list containers")
		return
	}
	for _, c := range containers {
		if ctx.Err() != nil {
			return
		}
		if c.State != "running" {
			continue
		}
		labels, err := manager.extractLabels(c.Labels)
		if err != nil {
			continue
		}
		manager.activity.Seed(labels.Name)
		exempt, timeout := manager.effectiveIdlePolicy(labels.UserDefined)
		if exempt || timeout <= 0 {
			continue
		}
		if !manager.activity.IsIdle(labels.Name, timeout) {
			continue
		}
		if err := manager.StopForIdle(ctx, c.ID[:min(12, len(c.ID))]); err != nil {
			manager.logger.Warn().
				Str("id", c.ID[:min(12, len(c.ID))]).
				Str("room", labels.Name).
				Err(err).
				Msg("idle sweep: failed to stop idle room")
		}
	}
}
