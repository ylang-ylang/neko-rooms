package room

import (
	"sync"
	"time"
)

// RoomActivitySnapshot is a point-in-time view of tracked sessions and last
// observed traffic for a single room.
type RoomActivitySnapshot struct {
	ActiveHumanWS       int
	ActiveAgentSessions int
	LastActivity        time.Time
}

type roomActivity struct {
	activeHumanWS       int
	activeAgentSessions int
	lastActivity        time.Time
}

// ActivityTracker tracks live human WebSocket sessions, active Agent CDP
// requests/WebSockets, and last observed activity timestamp per room name.
type ActivityTracker struct {
	mu    sync.Mutex
	now   func() time.Time
	rooms map[string]*roomActivity
}

func NewActivityTracker() *ActivityTracker {
	return &ActivityTracker{
		now:   time.Now,
		rooms: make(map[string]*roomActivity),
	}
}

func (a *ActivityTracker) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *ActivityTracker) entryLocked(roomName string) *roomActivity {
	if a.rooms == nil {
		a.rooms = make(map[string]*roomActivity)
	}
	rec, ok := a.rooms[roomName]
	if !ok {
		rec = &roomActivity{}
		a.rooms[roomName] = rec
	}
	return rec
}

// Seed records an initial activity timestamp if the room has none yet (used on
// Manager startup so already-running rooms are never immediately reaped).
func (a *ActivityTracker) Seed(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.entryLocked(roomName)
	if rec.lastActivity.IsZero() {
		rec.lastActivity = a.clock()
	}
}

// Touch updates lastActivity for roomName to now.
func (a *ActivityTracker) Touch(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entryLocked(roomName).lastActivity = a.clock()
}

// Reset refreshes lastActivity (used on container start/ready).
func (a *ActivityTracker) Reset(roomName string) {
	a.Touch(roomName)
}

func (a *ActivityTracker) BeginHumanSession(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.entryLocked(roomName)
	rec.activeHumanWS++
	rec.lastActivity = a.clock()
}

func (a *ActivityTracker) EndHumanSession(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.entryLocked(roomName)
	if rec.activeHumanWS > 0 {
		rec.activeHumanWS--
	}
	rec.lastActivity = a.clock()
}

func (a *ActivityTracker) BeginAgentSession(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.entryLocked(roomName)
	rec.activeAgentSessions++
	rec.lastActivity = a.clock()
}

func (a *ActivityTracker) EndAgentSession(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.entryLocked(roomName)
	if rec.activeAgentSessions > 0 {
		rec.activeAgentSessions--
	}
	rec.lastActivity = a.clock()
}

func (a *ActivityTracker) Forget(roomName string) {
	if roomName == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.rooms, roomName)
}

func (a *ActivityTracker) Snapshot(roomName string) RoomActivitySnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec, ok := a.rooms[roomName]
	if !ok {
		return RoomActivitySnapshot{}
	}
	return RoomActivitySnapshot{
		ActiveHumanWS:       rec.activeHumanWS,
		ActiveAgentSessions: rec.activeAgentSessions,
		LastActivity:        rec.lastActivity,
	}
}

// IsIdle returns true iff there are no active human or agent sessions and at
// least timeout has elapsed since lastActivity. An untracked room is seeded to
// now and treated as NOT idle.
func (a *ActivityTracker) IsIdle(roomName string, timeout time.Duration) bool {
	if roomName == "" || timeout <= 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clock()
	rec, ok := a.rooms[roomName]
	if !ok || rec.lastActivity.IsZero() {
		a.entryLocked(roomName).lastActivity = now
		return false
	}
	if rec.activeHumanWS > 0 || rec.activeAgentSessions > 0 {
		return false
	}
	return now.Sub(rec.lastActivity) >= timeout
}
