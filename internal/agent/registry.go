package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"
)

const (
	defaultTTLSeconds = 3600
	maxTTLSeconds     = 604800
)

var (
	errUnauthorized = errors.New("missing, invalid, expired or revoked temporary bearer key")
	errWrongRoom    = errors.New("temporary key belongs to another room")
	errShutdown     = errors.New("agent access manager is shut down")
	errKeyNotFound  = errors.New("temporary key not found in this room")
)

// KeyMetadata deliberately contains neither the token nor its hash.
type KeyMetadata struct {
	KeyID             string     `json:"key_id"`
	RoomName          string     `json:"room_name"`
	Label             string     `json:"label"`
	CreatedAt         time.Time  `json:"created_at"`
	ExpiresAt         time.Time  `json:"expires_at"`
	TTLSeconds        int        `json:"ttl_seconds"`
	Sliding           bool       `json:"sliding"`
	ActiveConnections int        `json:"active_connections"`
	AccessCount       uint64     `json:"access_count"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
}

type keyRecord struct {
	metadata    KeyMetadata
	hash        [sha256.Size]byte
	timer       *time.Timer
	timerGen    uint64
	lastRenewed time.Time
	sessions    map[*session]struct{}
}

// The registry lock linearizes authorization+registration, revocation and
// shutdown. A session is registered BEFORE lookup/dial/upgrade can start.
type registry struct {
	mu     sync.Mutex
	closed bool
	byHash map[[sha256.Size]byte]*keyRecord
	byID   map[string]*keyRecord
}

func newRegistry() *registry {
	return &registry{
		byHash: make(map[[sha256.Size]byte]*keyRecord),
		byID:   make(map[string]*keyRecord),
	}
}

func (r *registry) issue(room, label string, ttl int, sliding bool) (KeyMetadata, string, error) {
	var random [48]byte
	if _, err := rand.Read(random[:]); err != nil {
		return KeyMetadata{}, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(random[:32])
	now := time.Now().UTC()
	record := &keyRecord{
		metadata: KeyMetadata{
			KeyID:      hex.EncodeToString(random[32:]),
			RoomName:   room,
			Label:      label,
			CreatedAt:  now,
			ExpiresAt:  now.Add(time.Duration(ttl) * time.Second),
			TTLSeconds: ttl,
			Sliding:    sliding,
		},
		hash:        sha256.Sum256([]byte(token)),
		lastRenewed: now,
		sessions:    make(map[*session]struct{}),
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return KeyMetadata{}, "", errShutdown
	}
	r.byHash[record.hash] = record
	r.byID[record.metadata.KeyID] = record
	r.scheduleExpiryLocked(record)
	return record.metadata, token, nil
}

func (r *registry) scheduleExpiryLocked(record *keyRecord) {
	if record.timer != nil {
		record.timer.Stop()
	}
	record.timerGen++
	gen := record.timerGen
	wait := time.Until(record.metadata.ExpiresAt)
	if wait < 0 {
		wait = 0
	}
	record.timer = time.AfterFunc(wait, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.byID[record.metadata.KeyID] == record && record.timerGen == gen {
			r.invalidateLocked(record)
		}
	})
}

func (r *registry) acquire(ctx context.Context, token, room string) (*keyRecord, *session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.byHash[sha256.Sum256([]byte(token))]
	if token == "" || record == nil || r.closed {
		return nil, nil, errUnauthorized
	}
	now := time.Now().UTC()
	if !now.Before(record.metadata.ExpiresAt) {
		r.invalidateLocked(record)
		return nil, nil, errUnauthorized
	}
	if record.metadata.RoomName != room {
		return nil, nil, errWrongRoom
	}
	usedAt := now
	record.metadata.AccessCount++
	record.metadata.LastUsedAt = &usedAt
	if record.metadata.Sliding {
		record.metadata.ExpiresAt = now.Add(time.Duration(record.metadata.TTLSeconds) * time.Second)
		record.lastRenewed = now
		r.scheduleExpiryLocked(record)
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &session{ctx: ctx, cancel: cancel}
	record.sessions[s] = struct{}{}
	return record, s, nil
}

// inspect verifies an active temporary bearer token and room match without
// incrementing AccessCount, updating LastUsedAt, or triggering sliding renewal.
func (r *registry) inspect(token, room string) (KeyMetadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.byHash[sha256.Sum256([]byte(token))]
	if token == "" || record == nil || r.closed {
		return KeyMetadata{}, errUnauthorized
	}
	now := time.Now().UTC()
	if !now.Before(record.metadata.ExpiresAt) {
		r.invalidateLocked(record)
		return KeyMetadata{}, errUnauthorized
	}
	if record.metadata.RoomName != room {
		return KeyMetadata{}, errWrongRoom
	}
	return snapshotMetadataLocked(record), nil
}

// updateLabelByToken updates only the key's label after verifying the active
// bearer token and room match, without renewing sliding TTL or incrementing
// AccessCount.
func (r *registry) updateLabelByToken(token, room, label string) (KeyMetadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.byHash[sha256.Sum256([]byte(token))]
	if token == "" || record == nil || r.closed {
		return KeyMetadata{}, errUnauthorized
	}
	now := time.Now().UTC()
	if !now.Before(record.metadata.ExpiresAt) {
		r.invalidateLocked(record)
		return KeyMetadata{}, errUnauthorized
	}
	if record.metadata.RoomName != room {
		return KeyMetadata{}, errWrongRoom
	}
	record.metadata.Label = label
	return snapshotMetadataLocked(record), nil
}

func (r *registry) metadataOf(record *keyRecord) KeyMetadata {
	if record == nil {
		return KeyMetadata{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return record.metadata
}

// touch records active client-to-upstream WebSocket CDP message activity and,
// for sliding keys, extends expiry with throttling so high-frequency frames do
// not spam timer resets.
func (r *registry) touch(record *keyRecord) {
	if record == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.byID[record.metadata.KeyID] != record {
		return
	}
	now := time.Now().UTC()
	if !now.Before(record.metadata.ExpiresAt) {
		r.invalidateLocked(record)
		return
	}
	usedAt := now
	record.metadata.AccessCount++
	record.metadata.LastUsedAt = &usedAt
	if !record.metadata.Sliding {
		return
	}
	ttl := time.Duration(record.metadata.TTLSeconds) * time.Second
	minAdvance := ttl / 4
	if minAdvance > time.Second {
		minAdvance = time.Second
	}
	if !record.lastRenewed.IsZero() && now.Sub(record.lastRenewed) < minAdvance {
		return
	}
	record.metadata.ExpiresAt = now.Add(ttl)
	record.lastRenewed = now
	r.scheduleExpiryLocked(record)
}

func (r *registry) update(room, keyID string, ttlSeconds *int, sliding *bool) (KeyMetadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return KeyMetadata{}, errShutdown
	}
	record := r.byID[keyID]
	if record == nil || record.metadata.RoomName != room {
		return KeyMetadata{}, errKeyNotFound
	}
	now := time.Now().UTC()
	if !now.Before(record.metadata.ExpiresAt) {
		r.invalidateLocked(record)
		return KeyMetadata{}, errKeyNotFound
	}
	if ttlSeconds != nil {
		record.metadata.TTLSeconds = *ttlSeconds
		record.metadata.ExpiresAt = now.Add(time.Duration(*ttlSeconds) * time.Second)
		record.lastRenewed = now
		r.scheduleExpiryLocked(record)
	}
	if sliding != nil {
		wasSliding := record.metadata.Sliding
		record.metadata.Sliding = *sliding
		if !wasSliding && *sliding && ttlSeconds == nil {
			record.lastRenewed = time.Time{}
		}
	}
	return snapshotMetadataLocked(record), nil
}

func snapshotMetadataLocked(record *keyRecord) KeyMetadata {
	metadata := record.metadata
	for s := range record.sessions {
		s.mu.Lock()
		if !s.closed && s.client != nil {
			metadata.ActiveConnections++
		}
		s.mu.Unlock()
	}
	return metadata
}

func (r *registry) release(record *keyRecord, s *session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s.close()
	delete(record.sessions, s)
}

func (r *registry) list(room string) []KeyMetadata {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	keys := make([]KeyMetadata, 0)
	for _, record := range r.byID {
		if !now.Before(record.metadata.ExpiresAt) {
			r.invalidateLocked(record)
			continue
		}
		if record.metadata.RoomName != room {
			continue
		}
		keys = append(keys, snapshotMetadataLocked(record))
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].CreatedAt.Equal(keys[j].CreatedAt) {
			return keys[i].CreatedAt.Before(keys[j].CreatedAt)
		}
		return keys[i].KeyID < keys[j].KeyID
	})
	return keys
}

func (r *registry) listAll() []KeyMetadata {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	keys := make([]KeyMetadata, 0, len(r.byID))
	for _, record := range r.byID {
		if !now.Before(record.metadata.ExpiresAt) {
			r.invalidateLocked(record)
			continue
		}
		keys = append(keys, snapshotMetadataLocked(record))
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].CreatedAt.Equal(keys[j].CreatedAt) {
			return keys[i].CreatedAt.Before(keys[j].CreatedAt)
		}
		return keys[i].KeyID < keys[j].KeyID
	})
	return keys
}

func (r *registry) revoke(room, keyID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.byID[keyID]
	if record == nil || record.metadata.RoomName != room {
		return false
	}
	r.invalidateLocked(record)
	return true
}

func (r *registry) hasKey(keyID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	record := r.byID[keyID]
	if record == nil {
		return false
	}
	if !time.Now().Before(record.metadata.ExpiresAt) {
		r.invalidateLocked(record)
		return false
	}
	return true
}

// Closing uses net.Conn.Close, not a WebSocket closing handshake: it cannot
// wait for an agent to cooperate. Keep the lock until both sockets are closed,
// so a concurrent DELETE/shutdown cannot return ahead of an earlier closer.
func (r *registry) invalidateLocked(record *keyRecord) {
	delete(r.byHash, record.hash)
	delete(r.byID, record.metadata.KeyID)
	record.timerGen++
	if record.timer != nil {
		record.timer.Stop()
	}
	for s := range record.sessions {
		s.close()
		delete(record.sessions, s)
	}
}

func (r *registry) shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, record := range r.byID {
		r.invalidateLocked(record)
	}
}

type session struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	closed   bool
	upstream io.Closer
	client   io.Closer
}

func (s *session) attachUpstream(upstream io.Closer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		upstream.Close()
		return false
	}
	s.upstream = upstream
	return true
}

// Attach the raw client at Hijack, BEFORE the upgrader writes its handshake.
// Only the local ownership transfer shares the close lock, never network I/O:
// a stalled handshake cannot hold up expiry/revocation of established sockets.
type sessionResponseWriter struct {
	http.ResponseWriter
	session *session
}

func (w *sessionResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	s := w.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return nil, nil, errUnauthorized
	}
	client, buffered, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	s.client = client
	return client, buffered, nil
}

func (s *session) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.cancel()
	if s.client != nil {
		s.client.Close()
	}
	if s.upstream != nil {
		s.upstream.Close()
	}
}
