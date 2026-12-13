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

	"github.com/rs/zerolog/log"
)

const (
	defaultTTLSeconds        = 3600
	maxTTLSeconds            = 604800
	slidingRenewEventMinStep = 60 * time.Second
)

type keyInvalidationReason string

const (
	keyInvalidatedExpired  keyInvalidationReason = "expired"
	keyInvalidatedRevoked  keyInvalidationReason = "revoked"
	keyInvalidatedShutdown keyInvalidationReason = "shutdown"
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
	RequestID         string     `json:"request_id,omitempty"`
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
	metadata              KeyMetadata
	hash                  [sha256.Size]byte
	timer                 *time.Timer
	timerGen              uint64
	lastRenewed           time.Time
	lastNotifiedExpiresAt time.Time
	sessions              map[*session]struct{}
}

// The registry lock linearizes authorization+registration, revocation,
// persistence and shutdown. A session is registered BEFORE lookup/dial/upgrade
// can start.
type registry struct {
	mu             sync.Mutex
	closed         bool
	dirty          bool
	now            func() time.Time
	store          *keyStore
	onInvalidate   func(KeyMetadata, keyInvalidationReason)
	onSlidingRenew func(KeyMetadata)
	byHash         map[[sha256.Size]byte]*keyRecord
	byID           map[string]*keyRecord
}

func newRegistry() *registry {
	r, err := newRegistryWithStore("")
	if err != nil {
		panic(err)
	}
	return r
}

func newRegistryWithStore(storePath string) (*registry, error) {
	return newRegistryWithHooks(storePath, nil, nil)
}

func newRegistryWithHooks(
	storePath string,
	onInvalidate func(KeyMetadata, keyInvalidationReason),
	onSlidingRenew func(KeyMetadata),
) (*registry, error) {
	r := &registry{
		now:            func() time.Time { return time.Now().UTC() },
		onInvalidate:   onInvalidate,
		onSlidingRenew: onSlidingRenew,
		byHash:         make(map[[sha256.Size]byte]*keyRecord),
		byID:           make(map[string]*keyRecord),
	}
	if storePath == "" {
		return r, nil
	}
	store, err := newKeyStore(storePath)
	if err != nil {
		return nil, err
	}
	records, pruned, err := store.load(r.now())
	if err != nil {
		return nil, err
	}
	if !pruned {
		if err := store.verifyWritable(); err != nil {
			return nil, err
		}
	}
	r.store = store

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, record := range records {
		record.lastNotifiedExpiresAt = record.metadata.ExpiresAt
		r.byHash[record.hash] = record
		r.byID[record.metadata.KeyID] = record
	}
	if pruned {
		if err := r.persistLocked(); err != nil {
			return nil, err
		}
	}
	for _, record := range records {
		r.scheduleExpiryLocked(record)
	}
	return r, nil
}

func (r *registry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byID)
}

func (r *registry) persistLocked() error {
	if r.store == nil {
		r.dirty = false
		return nil
	}
	if err := r.store.save(toPersistedKeys(r.byID)); err != nil {
		return err
	}
	r.dirty = false
	return nil
}

func (r *registry) persistOrMarkDirtyLocked() {
	if r.store == nil {
		return
	}
	if err := r.persistLocked(); err != nil {
		r.dirty = true
		log.Error().Err(err).Msg("failed to persist agent keys")
	}
}

func (r *registry) issue(room, label string, ttl int, sliding bool) (KeyMetadata, string, error) {
	return r.issueWithRequestID(room, "", label, ttl, sliding)
}

func (r *registry) issueWithRequestID(room, requestID, label string, ttl int, sliding bool) (KeyMetadata, string, error) {
	var random [48]byte
	if _, err := rand.Read(random[:]); err != nil {
		return KeyMetadata{}, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(random[:32])
	now := r.now()
	expiresAt := now.Add(time.Duration(ttl) * time.Second)
	record := &keyRecord{
		metadata: KeyMetadata{
			KeyID:      hex.EncodeToString(random[32:]),
			RequestID:  requestID,
			RoomName:   room,
			Label:      label,
			CreatedAt:  now,
			ExpiresAt:  expiresAt,
			TTLSeconds: ttl,
			Sliding:    sliding,
		},
		hash:                  sha256.Sum256([]byte(token)),
		lastRenewed:           now,
		lastNotifiedExpiresAt: expiresAt,
		sessions:              make(map[*session]struct{}),
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return KeyMetadata{}, "", errShutdown
	}
	r.byHash[record.hash] = record
	r.byID[record.metadata.KeyID] = record
	if err := r.persistLocked(); err != nil {
		delete(r.byHash, record.hash)
		delete(r.byID, record.metadata.KeyID)
		return KeyMetadata{}, "", err
	}
	r.scheduleExpiryLocked(record)
	return record.metadata, token, nil
}

func (r *registry) notifyExpired(expired []KeyMetadata) {
	if len(expired) == 0 {
		return
	}
	cb := r.onInvalidate
	if cb == nil {
		return
	}
	for _, meta := range expired {
		cb(meta, keyInvalidatedExpired)
	}
}

func (r *registry) scheduleExpiryLocked(record *keyRecord) {
	if record.timer != nil {
		record.timer.Stop()
	}
	record.timerGen++
	gen := record.timerGen
	wait := record.metadata.ExpiresAt.Sub(r.now())
	if wait < 0 {
		wait = 0
	}
	record.timer = time.AfterFunc(wait, func() {
		var expired *KeyMetadata
		var cb func(KeyMetadata, keyInvalidationReason)
		r.mu.Lock()
		if !r.closed && r.byID[record.metadata.KeyID] == record && record.timerGen == gen {
			meta := snapshotMetadataLocked(record)
			expired = &meta
			cb = r.onInvalidate
			r.invalidateAndPersistLocked(record)
		}
		r.mu.Unlock()
		if expired != nil && cb != nil {
			cb(*expired, keyInvalidatedExpired)
		}
	})
}

func (r *registry) acquire(ctx context.Context, token, room string) (*keyRecord, *session, error) {
	var expiredMeta *KeyMetadata
	var renewedMeta *KeyMetadata
	var onInvalidate func(KeyMetadata, keyInvalidationReason)
	var onRenew func(KeyMetadata)

	r.mu.Lock()
	record := r.byHash[sha256.Sum256([]byte(token))]
	if token == "" || record == nil || r.closed {
		r.mu.Unlock()
		return nil, nil, errUnauthorized
	}
	now := r.now()
	if !now.Before(record.metadata.ExpiresAt) {
		meta := snapshotMetadataLocked(record)
		expiredMeta = &meta
		onInvalidate = r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if onInvalidate != nil {
			onInvalidate(*expiredMeta, keyInvalidatedExpired)
		}
		return nil, nil, errUnauthorized
	}
	if record.metadata.RoomName != room {
		r.mu.Unlock()
		return nil, nil, errWrongRoom
	}
	usedAt := now
	record.metadata.AccessCount++
	record.metadata.LastUsedAt = &usedAt
	r.dirty = true
	if record.metadata.Sliding {
		record.metadata.ExpiresAt = now.Add(time.Duration(record.metadata.TTLSeconds) * time.Second)
		record.lastRenewed = now
		r.scheduleExpiryLocked(record)
		r.persistOrMarkDirtyLocked()
		if r.onSlidingRenew != nil && record.metadata.ExpiresAt.Sub(record.lastNotifiedExpiresAt) >= slidingRenewEventMinStep {
			record.lastNotifiedExpiresAt = record.metadata.ExpiresAt
			meta := snapshotMetadataLocked(record)
			renewedMeta = &meta
			onRenew = r.onSlidingRenew
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &session{ctx: ctx, cancel: cancel}
	record.sessions[s] = struct{}{}
	r.mu.Unlock()

	if renewedMeta != nil && onRenew != nil {
		onRenew(*renewedMeta)
	}
	return record, s, nil
}

// inspect verifies an active temporary bearer token and room match without
// incrementing AccessCount, updating LastUsedAt, or triggering sliding renewal.
func (r *registry) inspect(token, room string) (KeyMetadata, error) {
	r.mu.Lock()
	record := r.byHash[sha256.Sum256([]byte(token))]
	if token == "" || record == nil || r.closed {
		r.mu.Unlock()
		return KeyMetadata{}, errUnauthorized
	}
	now := r.now()
	if !now.Before(record.metadata.ExpiresAt) {
		meta := snapshotMetadataLocked(record)
		cb := r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if cb != nil {
			cb(meta, keyInvalidatedExpired)
		}
		return KeyMetadata{}, errUnauthorized
	}
	if record.metadata.RoomName != room {
		r.mu.Unlock()
		return KeyMetadata{}, errWrongRoom
	}
	meta := snapshotMetadataLocked(record)
	r.mu.Unlock()
	return meta, nil
}

// updateLabelByToken updates only the key's label after verifying the active
// bearer token and room match, without renewing sliding TTL or incrementing
// AccessCount.
func (r *registry) updateLabelByToken(token, room, label string) (KeyMetadata, error) {
	r.mu.Lock()
	record := r.byHash[sha256.Sum256([]byte(token))]
	if token == "" || record == nil || r.closed {
		r.mu.Unlock()
		return KeyMetadata{}, errUnauthorized
	}
	now := r.now()
	if !now.Before(record.metadata.ExpiresAt) {
		meta := snapshotMetadataLocked(record)
		cb := r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if cb != nil {
			cb(meta, keyInvalidatedExpired)
		}
		return KeyMetadata{}, errUnauthorized
	}
	if record.metadata.RoomName != room {
		r.mu.Unlock()
		return KeyMetadata{}, errWrongRoom
	}
	prevLabel := record.metadata.Label
	record.metadata.Label = label
	if err := r.persistLocked(); err != nil {
		record.metadata.Label = prevLabel
		r.mu.Unlock()
		return KeyMetadata{}, err
	}
	meta := snapshotMetadataLocked(record)
	r.mu.Unlock()
	return meta, nil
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
	var expiredMeta *KeyMetadata
	var renewedMeta *KeyMetadata
	var onInvalidate func(KeyMetadata, keyInvalidationReason)
	var onRenew func(KeyMetadata)

	r.mu.Lock()
	if r.closed || r.byID[record.metadata.KeyID] != record {
		r.mu.Unlock()
		return
	}
	now := r.now()
	if !now.Before(record.metadata.ExpiresAt) {
		meta := snapshotMetadataLocked(record)
		expiredMeta = &meta
		onInvalidate = r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if onInvalidate != nil {
			onInvalidate(*expiredMeta, keyInvalidatedExpired)
		}
		return
	}
	usedAt := now
	record.metadata.AccessCount++
	record.metadata.LastUsedAt = &usedAt
	r.dirty = true
	if !record.metadata.Sliding {
		r.mu.Unlock()
		return
	}
	ttl := time.Duration(record.metadata.TTLSeconds) * time.Second
	minAdvance := ttl / 4
	if minAdvance > time.Second {
		minAdvance = time.Second
	}
	if !record.lastRenewed.IsZero() && now.Sub(record.lastRenewed) < minAdvance {
		r.mu.Unlock()
		return
	}
	record.metadata.ExpiresAt = now.Add(ttl)
	record.lastRenewed = now
	r.scheduleExpiryLocked(record)
	r.persistOrMarkDirtyLocked()
	if r.onSlidingRenew != nil && record.metadata.ExpiresAt.Sub(record.lastNotifiedExpiresAt) >= slidingRenewEventMinStep {
		record.lastNotifiedExpiresAt = record.metadata.ExpiresAt
		meta := snapshotMetadataLocked(record)
		renewedMeta = &meta
		onRenew = r.onSlidingRenew
	}
	r.mu.Unlock()

	if renewedMeta != nil && onRenew != nil {
		onRenew(*renewedMeta)
	}
}

func (r *registry) update(room, keyID string, ttlSeconds *int, sliding *bool) (KeyMetadata, error) {
	return r.updateInternal(room, true, keyID, ttlSeconds, sliding)
}

func (r *registry) updateByID(keyID string, ttlSeconds *int, sliding *bool) (KeyMetadata, error) {
	return r.updateInternal("", false, keyID, ttlSeconds, sliding)
}

func (r *registry) updateInternal(room string, requireRoom bool, keyID string, ttlSeconds *int, sliding *bool) (KeyMetadata, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return KeyMetadata{}, errShutdown
	}
	record := r.byID[keyID]
	if record == nil || (requireRoom && record.metadata.RoomName != room) {
		r.mu.Unlock()
		return KeyMetadata{}, errKeyNotFound
	}
	now := r.now()
	if !now.Before(record.metadata.ExpiresAt) {
		meta := snapshotMetadataLocked(record)
		cb := r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if cb != nil {
			cb(meta, keyInvalidatedExpired)
		}
		return KeyMetadata{}, errKeyNotFound
	}
	prevMeta := record.metadata
	prevLastRenewed := record.lastRenewed
	prevNotified := record.lastNotifiedExpiresAt
	if ttlSeconds != nil {
		record.metadata.TTLSeconds = *ttlSeconds
		record.metadata.ExpiresAt = now.Add(time.Duration(*ttlSeconds) * time.Second)
		record.lastRenewed = now
		record.lastNotifiedExpiresAt = record.metadata.ExpiresAt
	}
	if sliding != nil {
		wasSliding := record.metadata.Sliding
		record.metadata.Sliding = *sliding
		if !wasSliding && *sliding && ttlSeconds == nil {
			record.lastRenewed = time.Time{}
		}
	}
	if err := r.persistLocked(); err != nil {
		record.metadata = prevMeta
		record.lastRenewed = prevLastRenewed
		record.lastNotifiedExpiresAt = prevNotified
		r.mu.Unlock()
		return KeyMetadata{}, err
	}
	if ttlSeconds != nil {
		r.scheduleExpiryLocked(record)
	}
	meta := snapshotMetadataLocked(record)
	r.mu.Unlock()
	return meta, nil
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
	var expiredList []KeyMetadata
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return []KeyMetadata{}
	}
	now := r.now()
	keys := make([]KeyMetadata, 0)
	for _, record := range r.byID {
		if !now.Before(record.metadata.ExpiresAt) {
			expiredList = append(expiredList, snapshotMetadataLocked(record))
			r.invalidateMemoryLocked(record)
			continue
		}
		if record.metadata.RoomName != room {
			continue
		}
		keys = append(keys, snapshotMetadataLocked(record))
	}
	if len(expiredList) > 0 {
		r.persistOrMarkDirtyLocked()
	}
	r.mu.Unlock()

	r.notifyExpired(expiredList)

	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].CreatedAt.Equal(keys[j].CreatedAt) {
			return keys[i].CreatedAt.Before(keys[j].CreatedAt)
		}
		return keys[i].KeyID < keys[j].KeyID
	})
	return keys
}

func (r *registry) listAll() []KeyMetadata {
	var expiredList []KeyMetadata
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return []KeyMetadata{}
	}
	now := r.now()
	keys := make([]KeyMetadata, 0, len(r.byID))
	for _, record := range r.byID {
		if !now.Before(record.metadata.ExpiresAt) {
			expiredList = append(expiredList, snapshotMetadataLocked(record))
			r.invalidateMemoryLocked(record)
			continue
		}
		keys = append(keys, snapshotMetadataLocked(record))
	}
	if len(expiredList) > 0 {
		r.persistOrMarkDirtyLocked()
	}
	r.mu.Unlock()

	r.notifyExpired(expiredList)

	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].CreatedAt.Equal(keys[j].CreatedAt) {
			return keys[i].CreatedAt.Before(keys[j].CreatedAt)
		}
		return keys[i].KeyID < keys[j].KeyID
	})
	return keys
}

func (r *registry) revoke(room, keyID string) bool {
	_, ok := r.revokeInternal(room, true, keyID)
	return ok
}

func (r *registry) revokeWithMeta(room, keyID string) (KeyMetadata, bool) {
	return r.revokeInternal(room, true, keyID)
}

func (r *registry) revokeByID(keyID string) (KeyMetadata, bool) {
	return r.revokeInternal("", false, keyID)
}

func (r *registry) revokeInternal(room string, requireRoom bool, keyID string) (KeyMetadata, bool) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return KeyMetadata{}, false
	}
	record := r.byID[keyID]
	if record == nil || (requireRoom && record.metadata.RoomName != room) {
		r.mu.Unlock()
		return KeyMetadata{}, false
	}
	meta := snapshotMetadataLocked(record)
	if !r.now().Before(record.metadata.ExpiresAt) {
		cb := r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if cb != nil {
			cb(meta, keyInvalidatedExpired)
		}
		return KeyMetadata{}, false
	}
	r.invalidateAndPersistLocked(record)
	r.mu.Unlock()
	return meta, true
}

func (r *registry) hasKey(keyID string) bool {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	record := r.byID[keyID]
	if record == nil {
		r.mu.Unlock()
		return false
	}
	if !r.now().Before(record.metadata.ExpiresAt) {
		meta := snapshotMetadataLocked(record)
		cb := r.onInvalidate
		r.invalidateAndPersistLocked(record)
		r.mu.Unlock()
		if cb != nil {
			cb(meta, keyInvalidatedExpired)
		}
		return false
	}
	r.mu.Unlock()
	return true
}

// Closing uses net.Conn.Close, not a WebSocket closing handshake: it cannot
// wait for an agent to cooperate. Keep the lock until both sockets are closed,
// so a concurrent DELETE/shutdown cannot return ahead of an earlier closer.
func (r *registry) invalidateMemoryLocked(record *keyRecord) {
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

func (r *registry) invalidateAndPersistLocked(record *keyRecord) {
	r.invalidateMemoryLocked(record)
	r.persistOrMarkDirtyLocked()
}

// shutdown flushes any dirty metadata snapshot (e.g. AccessCount/LastUsedAt)
// and closes open hijacked sockets + timers in memory WITHOUT removing active
// persisted keys from disk.
func (r *registry) shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	now := r.now()
	expired := false
	for _, record := range r.byID {
		if !now.Before(record.metadata.ExpiresAt) {
			r.invalidateMemoryLocked(record)
			expired = true
		}
	}
	if r.store != nil && (r.dirty || expired) {
		if err := r.persistLocked(); err != nil {
			log.Error().Err(err).Msg("failed to flush persistent agent keys on shutdown")
		}
	}
	for _, record := range r.byID {
		r.invalidateMemoryLocked(record)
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
