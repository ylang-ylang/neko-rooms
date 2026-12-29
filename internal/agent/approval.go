package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	defaultRequestTTL    = 10 * time.Minute
	maxPickupTTL         = 2 * time.Minute
	terminalRetention    = 5 * time.Minute
	pollIntervalSeconds  = 2
	maxPendingPerRoom    = 5
	maxPendingGlobal     = 32
	maxRetainedTerminal  = 128
	maxRequestBodyBytes  = 8192
	maxMetadataBytes     = 4096
	maxPollWaitSeconds   = 30
	maxWaitersPerRequest = 2
	maxLabelRunes        = 64
)

var (
	roomNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

	errTooManyRequests  = errors.New("too many pending approval requests")
	errRequestNotFound  = errors.New("approval request not found in this room")
	errRequestExpired   = errors.New("approval request has expired")
	errRequestNotActive = errors.New("approval request is no longer pending")
)

type requestStatus string

const (
	requestStatusPending   requestStatus = "pending"
	requestStatusApproved  requestStatus = "approved"
	requestStatusDenied    requestStatus = "denied"
	requestStatusExpired   requestStatus = "expired"
	requestStatusConsumed  requestStatus = "consumed"
	requestStatusCancelled requestStatus = "cancelled"
)

// PendingRequestMetadata deliberately omits poll_token, its hash, and any pickup secret.
type PendingRequestMetadata struct {
	RequestID           string         `json:"request_id"`
	UserCode            string         `json:"user_code"`
	RoomName            string         `json:"room_name"`
	Label               string         `json:"label"`
	RequestedTTLSeconds int            `json:"requested_ttl_seconds"`
	RequestedSliding    bool           `json:"requested_sliding"`
	Metadata            map[string]any `json:"metadata,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	ExpiresAt           time.Time      `json:"expires_at"`
}

type approvedPickup struct {
	keyID           string
	label           string
	token           string
	cdpURL          string
	roomURL         string
	approvedAt      time.Time
	expiresAt       time.Time
	pickupExpiresAt time.Time
	ttlSeconds      int
	sliding         bool
	instructions    string
	timer           *time.Timer
	timerGen        uint64
}

type approvalRecord struct {
	id                  string
	roomName            string
	userCode            string
	label               string
	requestedTTLSeconds int
	requestedSliding    bool
	customMetadata      map[string]any
	roomBaseURL         string
	approvalURL         string
	publishToHub        bool
	pollTokenHash       [sha256.Size]byte
	status              requestStatus
	createdAt           time.Time
	expiresAt           time.Time
	retentionUntil      time.Time
	expiryTimer         *time.Timer
	expiryTimerGen      uint64
	pickup              *approvedPickup
	waiters             map[chan struct{}]struct{}
}

func (rec *approvalRecord) metadata() PendingRequestMetadata {
	return PendingRequestMetadata{
		RequestID:           rec.id,
		UserCode:            rec.userCode,
		RoomName:            rec.roomName,
		Label:               rec.label,
		RequestedTTLSeconds: rec.requestedTTLSeconds,
		RequestedSliding:    rec.requestedSliding,
		Metadata:            cloneMetadataMap(rec.customMetadata),
		CreatedAt:           rec.createdAt,
		ExpiresAt:           rec.expiresAt,
	}
}

func (rec *approvalRecord) notifyWaitersLocked() {
	for ch := range rec.waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func cloneJSONValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(typed))
		for k, val := range typed {
			cp[k] = cloneJSONValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(typed))
		for i, val := range typed {
			cp[i] = cloneJSONValue(val)
		}
		return cp
	default:
		return v
	}
}

func cloneMetadataMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = cloneJSONValue(v)
	}
	return cp
}

var (
	forbiddenMetadataExactKeys = map[string]struct{}{
		"polltoken":     {},
		"apikey":        {},
		"token":         {},
		"secret":        {},
		"password":      {},
		"passwd":        {},
		"authorization": {},
		"cookie":        {},
		"setcookie":     {},
		"accesstoken":   {},
		"refreshtoken":  {},
		"bearer":        {},
		"privatekey":    {},
		"clientsecret":  {},
	}

	forbiddenMetadataSuffixes = []string{
		"_token", "-token",
		"_secret", "-secret",
		"_key", "-key",
		"_password", "-password",
		"_passwd", "-passwd",
	}

	forbiddenMetadataCamelSuffixes = []string{
		"Token",
		"Secret",
		"Key",
		"Password",
		"Passwd",
	}

	metadataKeyNormalizer = strings.NewReplacer("-", "", "_", "")
)

func isForbiddenMetadataKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	normalized := metadataKeyNormalizer.Replace(lower)
	if _, forbidden := forbiddenMetadataExactKeys[normalized]; forbidden {
		return true
	}
	for _, suffix := range forbiddenMetadataSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	for _, suffix := range forbiddenMetadataCamelSuffixes {
		if len(trimmed) > len(suffix) && strings.HasSuffix(trimmed, suffix) {
			return true
		}
	}
	return false
}

func validateMetadataKeys(v any) error {
	switch typed := v.(type) {
	case map[string]any:
		for k, child := range typed {
			if isForbiddenMetadataKey(k) {
				return fmt.Errorf("metadata contains forbidden sensitive key %q", k)
			}
			if err := validateMetadataKeys(child); err != nil {
				return err
			}
		}
	case []any:
		for _, elem := range typed {
			if err := validateMetadataKeys(elem); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseAndValidateMetadata(raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("metadata must be a JSON object")
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, errors.New("metadata must be a JSON object")
	}
	canonical, err := json.Marshal(obj)
	if err != nil {
		return nil, errors.New("metadata must be valid JSON")
	}
	if len(canonical) > maxMetadataBytes {
		return nil, fmt.Errorf("metadata exceeds maximum size of %d bytes", maxMetadataBytes)
	}
	if err := validateMetadataKeys(obj); err != nil {
		return nil, err
	}
	if len(obj) == 0 {
		return nil, nil
	}
	return obj, nil
}

func (rec *approvalRecord) stopExpiryTimerLocked() {
	rec.expiryTimerGen++
	if rec.expiryTimer != nil {
		rec.expiryTimer.Stop()
		rec.expiryTimer = nil
	}
}

type pendingRequestSnapshot struct {
	PendingRequestMetadata
	approvalURL  string
	publishToHub bool
}

type approvalStore struct {
	mu         sync.Mutex
	closed     bool
	now        func() time.Time
	requestTTL time.Duration
	pickupTTL  time.Duration
	onExpire   func(PendingRequestMetadata)
	records    map[string]*approvalRecord
}

func newApprovalStore() *approvalStore {
	return newApprovalStoreWithHooks(nil)
}

func newApprovalStoreWithHooks(onExpire func(PendingRequestMetadata)) *approvalStore {
	return &approvalStore{
		now:        func() time.Time { return time.Now().UTC() },
		requestTTL: defaultRequestTTL,
		pickupTTL:  maxPickupTTL,
		onExpire:   onExpire,
		records:    make(map[string]*approvalRecord),
	}
}

func (s *approvalStore) notifyExpired(expired []PendingRequestMetadata) {
	if len(expired) == 0 {
		return
	}
	cb := s.onExpire
	if cb == nil {
		return
	}
	for _, meta := range expired {
		cb(meta)
	}
}

func (s *approvalStore) schedulePendingExpiryTimerLocked(rec *approvalRecord, now time.Time) {
	rec.stopExpiryTimerLocked()
	gen := rec.expiryTimerGen
	wait := rec.expiresAt.Sub(now)
	if wait < 0 {
		wait = 0
	}
	requestID := rec.id
	rec.expiryTimer = time.AfterFunc(wait, func() {
		var expiredMeta *PendingRequestMetadata
		var cb func(PendingRequestMetadata)
		s.mu.Lock()
		if !s.closed {
			if current := s.records[requestID]; current == rec && current.status == requestStatusPending && current.expiryTimerGen == gen {
				current.stopExpiryTimerLocked()
				current.status = requestStatusExpired
				current.retentionUntil = s.now().Add(terminalRetention)
				current.notifyWaitersLocked()
				if current.publishToHub {
					meta := current.metadata()
					expiredMeta = &meta
					cb = s.onExpire
				}
			}
		}
		s.mu.Unlock()
		if expiredMeta != nil && cb != nil {
			cb(*expiredMeta)
		}
	})
}

// IsValidRoomName validates a Neko room name before routing or request creation.
func IsValidRoomName(name string) bool {
	return roomNamePattern.MatchString(name)
}

func isValidRoomName(name string) bool {
	return IsValidRoomName(name)
}

func sanitizeLabel(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	trimmed := strings.TrimSpace(b.String())
	runes := []rune(trimmed)
	if len(runes) > maxLabelRunes {
		return strings.TrimSpace(string(runes[:maxLabelRunes]))
	}
	return trimmed
}

func generateUserCode() (string, error) {
	max := big.NewInt(int64(len(userCodeWords)))
	var words [userCodeWordCount]string
	for i := range words {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		words[i] = userCodeWords[n.Int64()]
	}
	return strings.Join(words[:], "-"), nil
}

func (s *approvalStore) create(roomName, rawLabel string, requestedTTL int, requestedSliding bool) (PendingRequestMetadata, string, int, error) {
	return s.createWithURLs(roomName, rawLabel, requestedTTL, requestedSliding, nil, "", "", false)
}

func (s *approvalStore) createWithURLs(
	roomName, rawLabel string,
	requestedTTL int,
	requestedSliding bool,
	customMetadata map[string]any,
	roomBaseURL, approvalURL string,
	publishToHub bool,
) (PendingRequestMetadata, string, int, error) {
	var random [48]byte
	if _, err := rand.Read(random[:]); err != nil {
		return PendingRequestMetadata{}, "", 0, err
	}
	userCode, err := generateUserCode()
	if err != nil {
		return PendingRequestMetadata{}, "", 0, err
	}
	requestID := hex.EncodeToString(random[:16])
	pollToken := base64.RawURLEncoding.EncodeToString(random[16:])
	pollHash := sha256.Sum256([]byte(pollToken))
	label := sanitizeLabel(rawLabel)
	if requestedTTL <= 0 || requestedTTL > maxTTLSeconds {
		requestedTTL = defaultTTLSeconds
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return PendingRequestMetadata{}, "", 0, errShutdown
	}
	now := s.now()
	expired := s.pruneLocked(now)

	var globalPending, roomPending int
	var earliestGlobal, earliestRoom time.Time
	for _, rec := range s.records {
		if rec.status != requestStatusPending {
			continue
		}
		globalPending++
		if earliestGlobal.IsZero() || rec.expiresAt.Before(earliestGlobal) {
			earliestGlobal = rec.expiresAt
		}
		if rec.roomName == roomName {
			roomPending++
			if earliestRoom.IsZero() || rec.expiresAt.Before(earliestRoom) {
				earliestRoom = rec.expiresAt
			}
		}
	}
	if roomPending >= maxPendingPerRoom || globalPending >= maxPendingGlobal {
		earliest := earliestGlobal
		if roomPending >= maxPendingPerRoom && !earliestRoom.IsZero() {
			earliest = earliestRoom
		}
		retryAfter := 30
		if !earliest.IsZero() {
			secs := int(math.Ceil(earliest.Sub(now).Seconds()))
			if secs < 1 {
				secs = 1
			} else if secs > 60 {
				secs = 60
			}
			retryAfter = secs
		}
		s.mu.Unlock()
		s.notifyExpired(expired)
		return PendingRequestMetadata{}, "", retryAfter, errTooManyRequests
	}

	expiresAt := now.Add(s.requestTTL)
	rec := &approvalRecord{
		id:                  requestID,
		roomName:            roomName,
		userCode:            userCode,
		label:               label,
		requestedTTLSeconds: requestedTTL,
		requestedSliding:    requestedSliding,
		customMetadata:      cloneMetadataMap(customMetadata),
		roomBaseURL:         roomBaseURL,
		approvalURL:         approvalURL,
		publishToHub:        publishToHub,
		pollTokenHash:       pollHash,
		status:              requestStatusPending,
		createdAt:           now,
		expiresAt:           expiresAt,
	}
	s.records[requestID] = rec
	s.schedulePendingExpiryTimerLocked(rec, now)
	meta := rec.metadata()
	s.mu.Unlock()

	s.notifyExpired(expired)
	return meta, pollToken, 0, nil
}

func (s *approvalStore) listPending(roomName string) []PendingRequestMetadata {
	s.mu.Lock()
	now := s.now()
	expired := s.pruneLocked(now)

	pending := make([]PendingRequestMetadata, 0)
	for _, rec := range s.records {
		if rec.status != requestStatusPending || rec.roomName != roomName {
			continue
		}
		pending = append(pending, rec.metadata())
	}
	s.mu.Unlock()
	s.notifyExpired(expired)

	sort.Slice(pending, func(i, j int) bool {
		if !pending[i].CreatedAt.Equal(pending[j].CreatedAt) {
			return pending[i].CreatedAt.After(pending[j].CreatedAt)
		}
		return pending[i].RequestID > pending[j].RequestID
	})
	return pending
}

func (s *approvalStore) listAllPending() []PendingRequestMetadata {
	snapshots := s.listAllPendingSnapshots()
	pending := make([]PendingRequestMetadata, len(snapshots))
	for i, snap := range snapshots {
		pending[i] = snap.PendingRequestMetadata
	}
	return pending
}

func (s *approvalStore) listAllPendingSnapshots() []pendingRequestSnapshot {
	s.mu.Lock()
	now := s.now()
	expired := s.pruneLocked(now)

	pending := make([]pendingRequestSnapshot, 0)
	for _, rec := range s.records {
		if rec.status != requestStatusPending {
			continue
		}
		pending = append(pending, pendingRequestSnapshot{
			PendingRequestMetadata: rec.metadata(),
			approvalURL:            rec.approvalURL,
			publishToHub:           rec.publishToHub,
		})
	}
	s.mu.Unlock()
	s.notifyExpired(expired)

	sort.Slice(pending, func(i, j int) bool {
		if !pending[i].CreatedAt.Equal(pending[j].CreatedAt) {
			return pending[i].CreatedAt.Before(pending[j].CreatedAt)
		}
		return pending[i].RequestID < pending[j].RequestID
	})
	return pending
}

func (s *approvalStore) peekPending(requestID string) (roomName, roomBaseURL string, ok bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", "", false
	}
	expired := s.pruneLocked(s.now())
	rec := s.records[requestID]
	if rec != nil && rec.status == requestStatusPending {
		roomName = rec.roomName
		roomBaseURL = rec.roomBaseURL
		ok = true
	}
	s.mu.Unlock()
	s.notifyExpired(expired)
	return roomName, roomBaseURL, ok
}

func (s *approvalStore) schedulePickupTimerLocked(rec *approvalRecord, pickup *approvedPickup, now time.Time) {
	if pickup.timer != nil {
		pickup.timer.Stop()
	}
	pickup.timerGen++
	gen := pickup.timerGen
	wait := pickup.pickupExpiresAt.Sub(now)
	if wait < 0 {
		wait = 0
	}
	requestID := rec.id
	pickup.timer = time.AfterFunc(wait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if current := s.records[requestID]; current == rec && current.pickup == pickup && pickup.timerGen == gen {
			current.wipePickupLocked()
			current.status = requestStatusExpired
			current.retentionUntil = s.now().Add(terminalRetention)
		}
	})
}

func (s *approvalStore) approve(
	roomName, requestID, labelOverride string,
	ttlOverride *int,
	slidingOverride *bool,
	cdpURL, roomURL string,
	reg *registry,
) (KeyMetadata, map[string]any, bool, error) {
	return s.approveInternal(roomName, true, requestID, labelOverride, ttlOverride, slidingOverride, func(string, string) (string, string, error) {
		return cdpURL, roomURL, nil
	}, reg)
}

func (s *approvalStore) approveByID(
	requestID string,
	reg *registry,
	labelOverride string,
	ttlOverride *int,
	slidingOverride *bool,
	resolveURLs func(roomName, storedRoomBaseURL string) (cdpURL, roomURL string, err error),
) (KeyMetadata, error) {
	meta, _, _, err := s.approveInternal("", false, requestID, labelOverride, ttlOverride, slidingOverride, resolveURLs, reg)
	return meta, err
}

func (s *approvalStore) approveInternal(
	roomName string,
	requireRoom bool,
	requestID, labelOverride string,
	ttlOverride *int,
	slidingOverride *bool,
	resolveURLs func(roomName, storedRoomBaseURL string) (cdpURL, roomURL string, err error),
	reg *registry,
) (KeyMetadata, map[string]any, bool, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return KeyMetadata{}, nil, false, errShutdown
	}
	now := s.now()
	expired := s.pruneLocked(now)

	rec := s.records[requestID]
	if rec == nil || (requireRoom && rec.roomName != roomName) {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return KeyMetadata{}, nil, false, errRequestNotFound
	}
	switch rec.status {
	case requestStatusExpired:
		s.mu.Unlock()
		s.notifyExpired(expired)
		return KeyMetadata{}, nil, false, errRequestExpired
	case requestStatusPending:
	default:
		s.mu.Unlock()
		s.notifyExpired(expired)
		return KeyMetadata{}, nil, false, errRequestNotActive
	}

	cdpURL, roomURL, err := resolveURLs(rec.roomName, rec.roomBaseURL)
	if err != nil {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return KeyMetadata{}, nil, false, err
	}

	effectiveLabel := rec.label
	if override := sanitizeLabel(labelOverride); override != "" {
		effectiveLabel = override
	}
	effectiveTTL := rec.requestedTTLSeconds
	if effectiveTTL <= 0 || effectiveTTL > maxTTLSeconds {
		effectiveTTL = defaultTTLSeconds
	}
	if ttlOverride != nil {
		effectiveTTL = *ttlOverride
	}
	effectiveSliding := rec.requestedSliding
	if slidingOverride != nil {
		effectiveSliding = *slidingOverride
	}

	metadata, token, err := reg.issueWithRequestID(rec.roomName, rec.id, effectiveLabel, effectiveTTL, effectiveSliding)
	if err != nil {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return KeyMetadata{}, nil, false, err
	}

	rec.stopExpiryTimerLocked()
	pickupExpires := now.Add(s.pickupTTL)
	if metadata.ExpiresAt.Before(pickupExpires) {
		pickupExpires = metadata.ExpiresAt
	}
	pickup := &approvedPickup{
		keyID:           metadata.KeyID,
		label:           metadata.Label,
		token:           token,
		cdpURL:          cdpURL,
		roomURL:         roomURL,
		approvedAt:      now,
		expiresAt:       metadata.ExpiresAt,
		pickupExpiresAt: pickupExpires,
		ttlSeconds:      metadata.TTLSeconds,
		sliding:         metadata.Sliding,
		instructions:    agentPrompt(cdpURL, roomURL, token, metadata.Label, metadata.ExpiresAt, metadata.TTLSeconds, metadata.Sliding),
	}
	rec.label = metadata.Label
	rec.status = requestStatusApproved
	rec.pickup = pickup
	customMeta := cloneMetadataMap(rec.customMetadata)
	publishToHub := rec.publishToHub
	s.schedulePickupTimerLocked(rec, pickup, now)
	rec.notifyWaitersLocked()
	s.mu.Unlock()

	s.notifyExpired(expired)
	return metadata, customMeta, publishToHub, nil
}

func (s *approvalStore) deny(roomName, requestID string) (map[string]any, bool, error) {
	return s.denyInternal(roomName, true, requestID)
}

func (s *approvalStore) denyByID(requestID string) error {
	_, _, err := s.denyInternal("", false, requestID)
	return err
}

func (s *approvalStore) denyInternal(roomName string, requireRoom bool, requestID string) (map[string]any, bool, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false, errShutdown
	}
	now := s.now()
	expired := s.pruneLocked(now)

	rec := s.records[requestID]
	if rec == nil || (requireRoom && rec.roomName != roomName) {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return nil, false, errRequestNotFound
	}
	switch rec.status {
	case requestStatusExpired:
		s.mu.Unlock()
		s.notifyExpired(expired)
		return nil, false, errRequestExpired
	case requestStatusPending:
	default:
		s.mu.Unlock()
		s.notifyExpired(expired)
		return nil, false, errRequestNotActive
	}
	rec.stopExpiryTimerLocked()
	rec.status = requestStatusDenied
	rec.retentionUntil = now.Add(terminalRetention)
	customMeta := cloneMetadataMap(rec.customMetadata)
	publishToHub := rec.publishToHub
	rec.notifyWaitersLocked()
	s.mu.Unlock()

	s.notifyExpired(expired)
	return customMeta, publishToHub, nil
}

type pollResult struct {
	status              requestStatus
	publishToHub        bool
	requestID           string
	userCode            string
	roomName            string
	label               string
	requestedTTLSeconds int
	requestedSliding    bool
	metadata            map[string]any
	approvalURL         string
	keyID               string
	cdpURL              string
	roomURL             string
	token               string
	expiresAt           time.Time
	ttlSeconds          int
	sliding             bool
	instructions        string
}

func (s *approvalStore) authenticate(roomName, requestID, pollToken string) error {
	if pollToken == "" {
		return errUnauthorized
	}
	tokenHash := sha256.Sum256([]byte(pollToken))

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errUnauthorized
	}
	expired := s.pruneLocked(s.now())

	rec := s.records[requestID]
	ok := rec != nil && rec.roomName == roomName && subtle.ConstantTimeCompare(rec.pollTokenHash[:], tokenHash[:]) == 1
	s.mu.Unlock()
	s.notifyExpired(expired)
	if !ok {
		return errUnauthorized
	}
	return nil
}

func (s *approvalStore) pollRecordLocked(rec *approvalRecord, now time.Time, reg *registry) pollResult {
	switch rec.status {
	case requestStatusPending:
		return pollResult{
			status:              requestStatusPending,
			requestID:           rec.id,
			userCode:            rec.userCode,
			roomName:            rec.roomName,
			label:               rec.label,
			requestedTTLSeconds: rec.requestedTTLSeconds,
			requestedSliding:    rec.requestedSliding,
			approvalURL:         rec.approvalURL,
			expiresAt:           rec.expiresAt,
		}
	case requestStatusDenied:
		// Mark consumed after reporting so subsequent polls receive 410 Gone.
		rec.status = requestStatusConsumed
		rec.retentionUntil = now.Add(terminalRetention)
		return pollResult{
			status:    requestStatusDenied,
			requestID: rec.id,
			roomName:  rec.roomName,
			label:     rec.label,
		}
	case requestStatusApproved:
		pickup := rec.pickup
		if pickup == nil || !reg.hasKey(pickup.keyID) {
			rec.wipePickupLocked()
			rec.status = requestStatusExpired
			rec.retentionUntil = now.Add(terminalRetention)
			return pollResult{
				status:    requestStatusExpired,
				requestID: rec.id,
				roomName:  rec.roomName,
				label:     rec.label,
			}
		}
		res := pollResult{
			status:       requestStatusApproved,
			requestID:    rec.id,
			roomName:     rec.roomName,
			keyID:        pickup.keyID,
			label:        pickup.label,
			cdpURL:       pickup.cdpURL,
			roomURL:      pickup.roomURL,
			token:        pickup.token,
			expiresAt:    pickup.expiresAt,
			ttlSeconds:   pickup.ttlSeconds,
			sliding:      pickup.sliding,
			instructions: pickup.instructions,
		}
		// One-time pickup: wipe raw token immediately and mark consumed.
		rec.wipePickupLocked()
		rec.status = requestStatusConsumed
		rec.retentionUntil = now.Add(terminalRetention)
		return res
	case requestStatusCancelled:
		return pollResult{
			status:    requestStatusCancelled,
			requestID: rec.id,
			roomName:  rec.roomName,
			label:     rec.label,
		}
	case requestStatusExpired:
		return pollResult{
			status:    requestStatusExpired,
			requestID: rec.id,
			roomName:  rec.roomName,
			label:     rec.label,
		}
	default:
		return pollResult{
			status:    requestStatusConsumed,
			requestID: rec.id,
			roomName:  rec.roomName,
			label:     rec.label,
		}
	}
}

func (s *approvalStore) poll(roomName, requestID, pollToken string, reg *registry) (pollResult, error) {
	if pollToken == "" {
		return pollResult{}, errUnauthorized
	}
	tokenHash := sha256.Sum256([]byte(pollToken))

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return pollResult{}, errUnauthorized
	}
	now := s.now()
	expired := s.pruneLocked(now)

	rec := s.records[requestID]
	if rec == nil || rec.roomName != roomName || subtle.ConstantTimeCompare(rec.pollTokenHash[:], tokenHash[:]) != 1 {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return pollResult{}, errUnauthorized
	}

	res := s.pollRecordLocked(rec, now, reg)
	s.mu.Unlock()
	s.notifyExpired(expired)
	return res, nil
}

func (s *approvalStore) pollWait(ctx context.Context, roomName, requestID, pollToken string, wait time.Duration, reg *registry) (pollResult, error) {
	if wait <= 0 {
		return s.poll(roomName, requestID, pollToken, reg)
	}
	if pollToken == "" {
		return pollResult{}, errUnauthorized
	}
	tokenHash := sha256.Sum256([]byte(pollToken))

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return pollResult{}, errUnauthorized
	}
	now := s.now()
	expired := s.pruneLocked(now)

	rec := s.records[requestID]
	if rec == nil || rec.roomName != roomName || subtle.ConstantTimeCompare(rec.pollTokenHash[:], tokenHash[:]) != 1 {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return pollResult{}, errUnauthorized
	}

	// Terminal states and saturated waiter slots return immediately without blocking.
	if rec.status != requestStatusPending || len(rec.waiters) >= maxWaitersPerRequest {
		res := s.pollRecordLocked(rec, now, reg)
		s.mu.Unlock()
		s.notifyExpired(expired)
		return res, nil
	}

	remaining := rec.expiresAt.Sub(now)
	if remaining <= 0 {
		res := s.pollRecordLocked(rec, now, reg)
		s.mu.Unlock()
		s.notifyExpired(expired)
		return res, nil
	}

	effectiveWait := wait
	if remaining < effectiveWait {
		// Allow expiryTimer to fire first; backstop slightly past expiresAt so re-poll observes expired.
		effectiveWait = remaining + 10*time.Millisecond
		if effectiveWait > wait {
			effectiveWait = wait
		}
	}

	if rec.waiters == nil {
		rec.waiters = make(map[chan struct{}]struct{}, maxWaitersPerRequest)
	}
	ch := make(chan struct{}, 1)
	rec.waiters[ch] = struct{}{}
	s.mu.Unlock()
	s.notifyExpired(expired)

	unregister := func() {
		s.mu.Lock()
		if rec.waiters != nil {
			delete(rec.waiters, ch)
		}
		s.mu.Unlock()
	}
	defer unregister()

	timer := time.NewTimer(effectiveWait)
	defer timer.Stop()

	select {
	case <-ch:
	case <-timer.C:
	case <-ctx.Done():
		return pollResult{}, ctx.Err()
	}

	// Do not consume a one-time approval pickup if the client already disconnected.
	if ctx.Err() != nil {
		return pollResult{}, ctx.Err()
	}

	unregister()
	return s.poll(roomName, requestID, pollToken, reg)
}

func (s *approvalStore) cancel(roomName, requestID, pollToken string, reg *registry) (pollResult, bool, error) {
	if pollToken == "" {
		return pollResult{}, false, errUnauthorized
	}
	tokenHash := sha256.Sum256([]byte(pollToken))

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return pollResult{}, false, errUnauthorized
	}
	now := s.now()
	expired := s.pruneLocked(now)

	rec := s.records[requestID]
	if rec == nil || rec.roomName != roomName || subtle.ConstantTimeCompare(rec.pollTokenHash[:], tokenHash[:]) != 1 {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return pollResult{}, false, errUnauthorized
	}

	var res pollResult
	transitioned := false
	switch rec.status {
	case requestStatusPending:
		rec.stopExpiryTimerLocked()
		rec.status = requestStatusCancelled
		rec.retentionUntil = now.Add(terminalRetention)
		rec.notifyWaitersLocked()
		transitioned = true
		res = pollResult{
			status:       requestStatusCancelled,
			publishToHub: rec.publishToHub,
			requestID:    rec.id,
			roomName:     rec.roomName,
			label:        rec.label,
			metadata:     cloneMetadataMap(rec.customMetadata),
		}
	case requestStatusApproved:
		pickup := rec.pickup
		if pickup == nil || !reg.hasKey(pickup.keyID) {
			rec.wipePickupLocked()
			rec.status = requestStatusExpired
			rec.retentionUntil = now.Add(terminalRetention)
			res = pollResult{
				status:    requestStatusExpired,
				requestID: rec.id,
				roomName:  rec.roomName,
				label:     rec.label,
			}
		} else {
			res = pollResult{
				status:    requestStatusApproved,
				requestID: rec.id,
				roomName:  rec.roomName,
				keyID:     pickup.keyID,
				label:     pickup.label,
				cdpURL:    pickup.cdpURL,
			}
		}
	default:
		res = pollResult{
			status:    rec.status,
			requestID: rec.id,
			roomName:  rec.roomName,
			label:     rec.label,
		}
	}
	s.mu.Unlock()
	s.notifyExpired(expired)
	return res, transitioned, nil
}

func (s *approvalStore) updatePending(
	roomName, requestID, pollToken string,
	label *string,
	ttl *int,
	sliding *bool,
	reg *registry,
) (pollResult, error) {
	if pollToken == "" {
		return pollResult{}, errUnauthorized
	}
	tokenHash := sha256.Sum256([]byte(pollToken))

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return pollResult{}, errUnauthorized
	}
	now := s.now()
	expired := s.pruneLocked(now)

	rec := s.records[requestID]
	if rec == nil || rec.roomName != roomName || subtle.ConstantTimeCompare(rec.pollTokenHash[:], tokenHash[:]) != 1 {
		s.mu.Unlock()
		s.notifyExpired(expired)
		return pollResult{}, errUnauthorized
	}

	var res pollResult
	switch rec.status {
	case requestStatusPending:
		if label != nil {
			rec.label = *label
		}
		if ttl != nil {
			rec.requestedTTLSeconds = *ttl
		}
		if sliding != nil {
			rec.requestedSliding = *sliding
		}
		res = pollResult{
			status:              requestStatusPending,
			publishToHub:        rec.publishToHub,
			requestID:           rec.id,
			userCode:            rec.userCode,
			roomName:            rec.roomName,
			label:               rec.label,
			requestedTTLSeconds: rec.requestedTTLSeconds,
			requestedSliding:    rec.requestedSliding,
			metadata:            cloneMetadataMap(rec.customMetadata),
			approvalURL:         rec.approvalURL,
			expiresAt:           rec.expiresAt,
		}
	case requestStatusApproved:
		pickup := rec.pickup
		if pickup == nil || !reg.hasKey(pickup.keyID) {
			rec.wipePickupLocked()
			rec.status = requestStatusExpired
			rec.retentionUntil = now.Add(terminalRetention)
			res = pollResult{
				status:    requestStatusExpired,
				requestID: rec.id,
				roomName:  rec.roomName,
				label:     rec.label,
			}
		} else {
			res = pollResult{
				status:    requestStatusApproved,
				requestID: rec.id,
				roomName:  rec.roomName,
				keyID:     pickup.keyID,
				label:     pickup.label,
				cdpURL:    pickup.cdpURL,
			}
		}
	default:
		res = pollResult{
			status:    rec.status,
			requestID: rec.id,
			roomName:  rec.roomName,
			label:     rec.label,
		}
	}
	s.mu.Unlock()
	s.notifyExpired(expired)
	return res, nil
}

func (s *approvalStore) syncPickupForKey(meta KeyMetadata) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, rec := range s.records {
		if rec.status == requestStatusApproved && rec.pickup != nil && rec.pickup.keyID == meta.KeyID {
			pickup := rec.pickup
			rec.label = meta.Label
			pickup.label = meta.Label
			pickup.expiresAt = meta.ExpiresAt
			pickup.ttlSeconds = meta.TTLSeconds
			pickup.sliding = meta.Sliding
			pickup.instructions = agentPrompt(pickup.cdpURL, pickup.roomURL, pickup.token, meta.Label, meta.ExpiresAt, meta.TTLSeconds, meta.Sliding)
			pickupExpires := pickup.approvedAt.Add(s.pickupTTL)
			if meta.ExpiresAt.Before(pickupExpires) {
				pickupExpires = meta.ExpiresAt
			}
			pickup.pickupExpiresAt = pickupExpires
			if !now.Before(pickup.pickupExpiresAt) {
				rec.wipePickupLocked()
				rec.status = requestStatusExpired
				rec.retentionUntil = now.Add(terminalRetention)
			} else {
				s.schedulePickupTimerLocked(rec, pickup, now)
			}
		}
	}
}

func (s *approvalStore) wipePickupForKey(keyID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for _, rec := range s.records {
		if rec.status == requestStatusApproved && rec.pickup != nil && rec.pickup.keyID == keyID {
			rec.wipePickupLocked()
			rec.status = requestStatusExpired
			rec.retentionUntil = now.Add(terminalRetention)
		}
	}
}

func (s *approvalStore) shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for id, rec := range s.records {
		rec.stopExpiryTimerLocked()
		rec.wipePickupLocked()
		rec.notifyWaitersLocked()
		delete(s.records, id)
	}
}

func (rec *approvalRecord) wipePickupLocked() {
	if rec.pickup == nil {
		return
	}
	rec.pickup.timerGen++
	if rec.pickup.timer != nil {
		rec.pickup.timer.Stop()
	}
	rec.pickup.token = ""
	rec.pickup.instructions = ""
	rec.pickup = nil
}

func (s *approvalStore) pruneLocked(now time.Time) []PendingRequestMetadata {
	var expiredPending []PendingRequestMetadata
	terminal := make([]*approvalRecord, 0)
	for id, rec := range s.records {
		switch rec.status {
		case requestStatusPending:
			if !now.Before(rec.expiresAt) {
				rec.stopExpiryTimerLocked()
				rec.status = requestStatusExpired
				rec.retentionUntil = now.Add(terminalRetention)
				rec.notifyWaitersLocked()
				if rec.publishToHub {
					expiredPending = append(expiredPending, rec.metadata())
				}
				terminal = append(terminal, rec)
			}
		case requestStatusApproved:
			if rec.pickup == nil || !now.Before(rec.pickup.pickupExpiresAt) {
				rec.wipePickupLocked()
				rec.status = requestStatusExpired
				rec.retentionUntil = now.Add(terminalRetention)
				rec.notifyWaitersLocked()
				terminal = append(terminal, rec)
			}
		default:
			if !now.Before(rec.retentionUntil) {
				rec.stopExpiryTimerLocked()
				rec.wipePickupLocked()
				rec.notifyWaitersLocked()
				delete(s.records, id)
			} else {
				terminal = append(terminal, rec)
			}
		}
	}
	if len(terminal) > maxRetainedTerminal {
		sort.Slice(terminal, func(i, j int) bool {
			return terminal[i].retentionUntil.Before(terminal[j].retentionUntil)
		})
		for _, rec := range terminal[:len(terminal)-maxRetainedTerminal] {
			rec.stopExpiryTimerLocked()
			rec.wipePickupLocked()
			rec.notifyWaitersLocked()
			delete(s.records, rec.id)
		}
	}
	return expiredPending
}

func buildDevicePrompt(roomName, requestURL, roomHint string) string {
	return fmt.Sprintf(
		"Connect to my Neko browser room %q (no key in chat):\n"+
			"1. Run: curl -sS -X POST %s -H 'Content-Type: application/json' -d '{\"label\":\"<agent-name>: <brief-task>\"}'\n"+
			"   %sSet a clear \"label\" (who you are + task). Optional: \"ttl_seconds\" (900/3600/28800/86400/604800, default 3600), \"sliding\" (true/false, default false).\n"+
			"2. Send me ONLY the user_code and approval_url to approve in Neko (never put poll_token or bearer token in chat messages, logs, public docs, or git; long-lived/sliding tokens may be atomically saved to your own private 0600 file for reuse across restarts), then follow the returned instructions.",
		roomName, requestURL, roomHint,
	)
}

func shortDevicePrompt(roomName, requestURL string) string {
	return buildDevicePrompt(roomName, requestURL, "")
}

func serviceDevicePrompt(requestURL string) string {
	return buildDevicePrompt("<room>", requestURL, "Replace <room> with the target room name. ")
}

func requestPollingInstructions(roomName, label, userCode, approvalURL, roomURL, pollURL, pollToken string) string {
	displayLabel := label
	if displayLabel == "" {
		displayLabel = "(unset)"
	}
	return fmt.Sprintf(`Approval required for Neko room %q (current identity label: %s).
1. Send the user ONLY this verification code and approval link:
   Verification code: %s
   Approval link: %s
   Tell the user to open the link (or open the room's Agent button in Neko Manager) and approve code %s.
   NEVER share poll_token, Authorization headers, or any received bearer token in chat messages, logs, public docs, or git.
2. Poll GET %s every %d seconds with header:
   Authorization: Bearer %s
3. Keep polling while status is "pending". Stop on "approved" (HTTP 200), "denied" (HTTP 200), or HTTP 410 (expired/consumed/cancelled).
4. To edit this pending request in place (without creating a duplicate request), send PATCH %s with Authorization: Bearer %s and JSON containing any of "label", "ttl_seconds", or "sliding".
5. To withdraw this pending request, send DELETE %s with Authorization: Bearer %s.
6. Every API response returns your current identity in agent_identity and X-Agent-* (and legacy X-Neko-Agent-*) headers.
7. When "approved", capture the one-time response (it cannot be retrieved a second time). Separate disclosure from private local persistence: never put the bearer token in chat messages, logs, public docs, or git, while long-lived / multi-day or sliding-TTL tokens may be atomically saved to your own private 0600 file in your workspace (e.g. .secrets/, gitignored) for reuse across script or process restarts instead of forcing the user to re-approve, then follow the returned CDP instructions.
8. If a human ever needs to view or interact with the browser screen (e.g. CAPTCHA, login, QR code), give them room_url (%s) — this canonical room URL is the exact same base URL used for your CDP connection.`,
		roomName, displayLabel, userCode, approvalURL, userCode,
		pollURL, pollIntervalSeconds, pollToken,
		pollURL, pollToken,
		pollURL, pollToken,
		roomURL)
}
