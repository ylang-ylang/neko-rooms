package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"

	"github.com/m1k1o/neko-rooms/internal/types"
)

const (
	approvalAdapterDefaultServiceID = "neko"
	approvalAdapterMaxBodyBytes     = 16384
	approvalAdapterMaxPromptBytes   = 64 * 1024
	approvalWebhookToleranceSeconds = 300
	approvalEventHTTPTimeout        = 10 * time.Second
	approvalEventMaxAttempts        = 3
	approvalEventQueueSize          = 256
	approvalEventShutdownDrain      = 2 * time.Second
	approvalIdempotencyTTL          = 10 * time.Minute
	approvalIdempotencyMaxEntries   = 1024

	defaultRequesterLabel = "Agent"
	defaultRequestPurpose = "Browser room CDP access"
)

var defaultApprovalEventRetryBackoffs = []time.Duration{
	500 * time.Millisecond,
	1500 * time.Millisecond,
}

type rawBodyContextKey struct{}

type approvalAdapterConfig struct {
	hubBaseURL string
	eventsURL  string
	serviceID  string
	secretKey  []byte
	httpClient *http.Client
}

type approvalAdapter struct {
	enabled     bool
	cfg         approvalAdapterConfig
	now         func() time.Time
	startedAt   time.Time
	idempotency *idempotencyCache
	pusher      *approvalEventPusher
}

func newApprovalAdapter(rawURL, rawServiceID, rawSecret string, customClient *http.Client) (*approvalAdapter, error) {
	hubURL := strings.TrimSpace(rawURL)
	serviceID := strings.TrimSpace(rawServiceID)
	if serviceID == "" {
		serviceID = approvalAdapterDefaultServiceID
	}

	var parsedURL *url.URL
	if hubURL != "" {
		u, err := url.Parse(hubURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
			return nil, errors.New("approval.hub.url must be an absolute HTTP(S) URL without credentials, query or fragment")
		}
		parsedURL = u
	}

	var secretKey []byte
	if rawSecret != "" {
		var err error
		secretKey, err = decodeWebhookSecret(rawSecret)
		if err != nil {
			return nil, err
		}
	}

	nowFn := func() time.Time { return time.Now().UTC() }
	adapter := &approvalAdapter{
		now:         nowFn,
		startedAt:   nowFn().Truncate(time.Second),
		idempotency: newIdempotencyCache(approvalIdempotencyTTL, approvalIdempotencyMaxEntries),
	}

	// Fail closed unless both URL and secret are configured.
	if parsedURL == nil || len(secretKey) == 0 {
		return adapter, nil
	}

	base := strings.TrimRight(parsedURL.String(), "/")
	client := customClient
	if client == nil {
		// Per-attempt timeouts are enforced via reqCtx using pusher.httpTimeout
		// so tests can override the delivery timeout without mutating client state.
		client = &http.Client{}
	}
	adapter.enabled = true
	adapter.cfg = approvalAdapterConfig{
		hubBaseURL: base,
		eventsURL:  base + "/v1/events",
		serviceID:  serviceID,
		secretKey:  secretKey,
		httpClient: client,
	}
	adapter.pusher = newApprovalEventPusher(adapter.cfg, adapter.now)
	return adapter, nil
}

func (a *approvalAdapter) shutdown() {
	if a == nil || a.pusher == nil {
		return
	}
	a.pusher.shutdown()
}

func (m *Manager) ApprovalAdapterEnabled() bool {
	return m != nil && m.adapter != nil && m.adapter.enabled
}

// decodeWebhookSecret derives HMAC key bytes from a Standard Webhooks secret:
// whsec_<base64> decodes standard base64; otherwise raw UTF-8 bytes are used.
func decodeWebhookSecret(secret string) ([]byte, error) {
	if strings.HasPrefix(secret, "whsec_") {
		encoded := strings.TrimPrefix(secret, "whsec_")
		if encoded == "" {
			return nil, errors.New("approval.hub.secret whsec_ payload must not be empty")
		}
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(key) == 0 {
			return nil, errors.New("approval.hub.secret must be valid base64 after whsec_ prefix")
		}
		return key, nil
	}
	if secret == "" {
		return nil, errors.New("approval.hub.secret must not be empty")
	}
	return []byte(secret), nil
}

func computeWebhookHMAC(secretKey []byte, webhookID, timestamp string, rawBody []byte) []byte {
	mac := hmac.New(sha256.New, secretKey)
	_, _ = mac.Write([]byte(webhookID))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write([]byte(timestamp))
	_, _ = mac.Write([]byte("."))
	if len(rawBody) > 0 {
		_, _ = mac.Write(rawBody)
	}
	return mac.Sum(nil)
}

func signWebhookPayload(secretKey []byte, webhookID, timestamp string, rawBody []byte) string {
	digest := computeWebhookHMAC(secretKey, webhookID, timestamp, rawBody)
	return "v1," + base64.StdEncoding.EncodeToString(digest)
}

func verifyWebhookRequest(secretKey []byte, now time.Time, webhookID, timestamp, signatureHeader string, rawBody []byte) error {
	if len(secretKey) == 0 {
		return errors.New("webhook secret is not configured")
	}
	if webhookID == "" || strings.TrimSpace(webhookID) != webhookID {
		return errors.New("missing or invalid webhook-id header")
	}
	if timestamp == "" {
		return errors.New("missing webhook-timestamp header")
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || strconv.FormatInt(ts, 10) != timestamp {
		return errors.New("invalid webhook-timestamp header")
	}
	delta := now.Unix() - ts
	if delta < 0 {
		delta = -delta
	}
	if delta > approvalWebhookToleranceSeconds {
		return errors.New("webhook-timestamp outside allowed replay window")
	}
	if strings.TrimSpace(signatureHeader) == "" {
		return errors.New("missing webhook-signature header")
	}

	expected := computeWebhookHMAC(secretKey, webhookID, timestamp, rawBody)
	for _, entry := range strings.Fields(signatureHeader) {
		if !strings.HasPrefix(entry, "v1,") {
			continue
		}
		provided, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(entry, "v1,"))
		if err != nil {
			continue
		}
		if hmac.Equal(provided, expected) {
			return nil
		}
	}
	return errors.New("invalid webhook-signature")
}

func randomPrefixedID(prefix string) string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UTC().UnixNano())
	}
	return prefix + hex.EncodeToString(buf[:])
}

// splitRequesterAndPurpose splits a sanitized Neko label on the first ASCII ':'
// or fullwidth '：' into (requester, purpose) with clean fallbacks.
func splitRequesterAndPurpose(label string) (string, string) {
	cleaned := strings.TrimSpace(label)
	if cleaned == "" {
		return defaultRequesterLabel, defaultRequestPurpose
	}
	idxASCII := strings.IndexByte(cleaned, ':')
	idxFull := strings.Index(cleaned, "：")
	splitIdx := -1
	sepLen := 0
	if idxASCII >= 0 && (idxFull < 0 || idxASCII < idxFull) {
		splitIdx = idxASCII
		sepLen = 1
	} else if idxFull >= 0 {
		splitIdx = idxFull
		sepLen = len("：")
	}
	if splitIdx < 0 {
		return cleaned, defaultRequestPurpose
	}
	requester := strings.TrimSpace(cleaned[:splitIdx])
	purpose := strings.TrimSpace(cleaned[splitIdx+sepLen:])
	if requester == "" {
		requester = defaultRequesterLabel
	}
	if purpose == "" {
		purpose = defaultRequestPurpose
	}
	return requester, purpose
}

func formatResourceLabel(roomName string) string {
	return "neko/" + roomName
}

// --- Idempotency cache ---

type idempotencyKey struct {
	method string
	path   string
	key    string
}

type idempotencyEntry struct {
	status    int
	body      []byte
	createdAt time.Time
	expiresAt time.Time
}

type idempotencyCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	entries    map[idempotencyKey]idempotencyEntry
}

func newIdempotencyCache(ttl time.Duration, maxEntries int) *idempotencyCache {
	return &idempotencyCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		entries:    make(map[idempotencyKey]idempotencyEntry),
	}
}

func (c *idempotencyCache) get(k idempotencyKey, now time.Time) (int, []byte, bool) {
	if c == nil || k.key == "" {
		return 0, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[k]
	if !ok {
		return 0, nil, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, k)
		return 0, nil, false
	}
	bodyCopy := make([]byte, len(entry.body))
	copy(bodyCopy, entry.body)
	return entry.status, bodyCopy, true
}

func (c *idempotencyCache) put(k idempotencyKey, status int, body []byte, now time.Time) {
	if c == nil || k.key == "" || status >= 500 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for ek, ev := range c.entries {
		if !now.Before(ev.expiresAt) {
			delete(c.entries, ek)
		}
	}
	if len(c.entries) >= c.maxEntries {
		var oldestKey idempotencyKey
		var oldestTime time.Time
		first := true
		for ek, ev := range c.entries {
			if first || ev.createdAt.Before(oldestTime) {
				oldestKey = ek
				oldestTime = ev.createdAt
				first = false
			}
		}
		if !first {
			delete(c.entries, oldestKey)
		}
	}
	bodyCopy := make([]byte, len(body))
	copy(bodyCopy, body)
	c.entries[k] = idempotencyEntry{
		status:    status,
		body:      bodyCopy,
		createdAt: now,
		expiresAt: now.Add(c.ttl),
	}
}

// --- Outbound Event Types & Async Pusher ---

type adapterRequestEventPayload struct {
	RequestID           string         `json:"request_id"`
	Status              string         `json:"status,omitempty"`
	RequesterLabel      string         `json:"requester_label,omitempty"`
	Purpose             string         `json:"purpose,omitempty"`
	ResourceLabel       string         `json:"resource_label,omitempty"`
	UserCode            string         `json:"user_code,omitempty"`
	Scopes              []string       `json:"scopes,omitempty"`
	RequestedTTLSeconds int            `json:"requested_ttl_seconds,omitempty"`
	Sliding             *bool          `json:"sliding,omitempty"`
	ExpiresAt           string         `json:"expires_at,omitempty"`
	ServiceWebURL       string         `json:"service_web_url,omitempty"`
	ResolvedBy          string         `json:"resolved_by,omitempty"`
	Reason              string         `json:"reason,omitempty"`
	Metadata            map[string]any `json:"metadata,omitempty"`
}

type adapterGrantPayload struct {
	GrantID           string  `json:"grant_id"`
	RequestID         string  `json:"request_id,omitempty"`
	ResourceLabel     string  `json:"resource_label,omitempty"`
	RequesterLabel    string  `json:"requester_label,omitempty"`
	Purpose           string  `json:"purpose,omitempty"`
	Status            string  `json:"status"`
	TTLSeconds        int     `json:"ttl_seconds,omitempty"`
	Sliding           *bool   `json:"sliding,omitempty"`
	ExpiresAt         string  `json:"expires_at,omitempty"`
	Revocable         *bool   `json:"revocable,omitempty"`
	RevokedBy         string  `json:"revoked_by,omitempty"`
	Reason            string  `json:"reason,omitempty"`
	AccessCount       *uint64 `json:"access_count,omitempty"`
	ActiveConnections *int    `json:"active_connections,omitempty"`
	LastUsedAt        string  `json:"last_used_at,omitempty"`
}

type approvalEventEnvelope struct {
	EventID    string                      `json:"event_id"`
	EventType  string                      `json:"event_type"`
	OccurredAt string                      `json:"occurred_at"`
	Request    *adapterRequestEventPayload `json:"request,omitempty"`
	Grant      *adapterGrantPayload        `json:"grant,omitempty"`
}

type approvalEventPusher struct {
	cfg           approvalAdapterConfig
	now           func() time.Time
	httpTimeout   time.Duration
	maxAttempts   int
	retryBackoffs []time.Duration
	shutdownDrain time.Duration
	mu            sync.Mutex
	closed        bool
	stopping      chan struct{}
	queue         chan approvalEventEnvelope
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
}

func newApprovalEventPusher(cfg approvalAdapterConfig, nowFn func() time.Time) *approvalEventPusher {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	backoffs := make([]time.Duration, len(defaultApprovalEventRetryBackoffs))
	copy(backoffs, defaultApprovalEventRetryBackoffs)
	p := &approvalEventPusher{
		cfg:           cfg,
		now:           nowFn,
		httpTimeout:   approvalEventHTTPTimeout,
		maxAttempts:   approvalEventMaxAttempts,
		retryBackoffs: backoffs,
		shutdownDrain: approvalEventShutdownDrain,
		stopping:      make(chan struct{}),
		queue:         make(chan approvalEventEnvelope, approvalEventQueueSize),
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
	}
	go p.run()
	return p
}

func (p *approvalEventPusher) setDeliveryPolicy(httpTimeout time.Duration, maxAttempts int, retryBackoffs []time.Duration, shutdownDrain time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if httpTimeout > 0 {
		p.httpTimeout = httpTimeout
	}
	if maxAttempts > 0 {
		p.maxAttempts = maxAttempts
	}
	if retryBackoffs != nil {
		cp := make([]time.Duration, len(retryBackoffs))
		copy(cp, retryBackoffs)
		p.retryBackoffs = cp
	}
	if shutdownDrain > 0 {
		p.shutdownDrain = shutdownDrain
	}
}

func (p *approvalEventPusher) enqueue(evt approvalEventEnvelope) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	select {
	case p.queue <- evt:
	default:
		log.Warn().Str("event_type", evt.EventType).Str("event_id", evt.EventID).Msg("approval hub event queue full; dropping event")
	}
	p.mu.Unlock()
}

func (p *approvalEventPusher) shutdown() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.stopping)
	close(p.queue)
	drainTimeout := p.shutdownDrain
	p.mu.Unlock()

	if drainTimeout <= 0 {
		drainTimeout = approvalEventShutdownDrain
	}
	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		p.cancel()
		<-p.done
	}
}

func (p *approvalEventPusher) run() {
	defer close(p.done)
	for evt := range p.queue {
		if p.ctx.Err() != nil {
			return
		}
		p.deliver(evt)
	}
}

func isRetryableApprovalStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || statusCode >= 500
}

func retryBackoffForAttempt(backoffs []time.Duration, attempt int) time.Duration {
	if len(backoffs) == 0 || attempt <= 0 {
		return 0
	}
	idx := attempt - 1
	if idx >= len(backoffs) {
		idx = len(backoffs) - 1
	}
	if backoffs[idx] < 0 {
		return 0
	}
	return backoffs[idx]
}

func (p *approvalEventPusher) waitBackoff(d time.Duration) bool {
	select {
	case <-p.ctx.Done():
		return false
	case <-p.stopping:
		return false
	default:
	}
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-p.ctx.Done():
		return false
	case <-p.stopping:
		return false
	}
}

func (p *approvalEventPusher) deliverAttempt(eventType string, body []byte, timeout time.Duration, nowFn func() time.Time) (status int, fatal bool, err error) {
	reqCtx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, p.cfg.eventsURL, bytes.NewReader(body))
	if err != nil {
		log.Error().Err(err).Str("event_type", eventType).Msg("failed to construct approval hub event request")
		return 0, true, err
	}
	webhookID := randomPrefixedID("msg_")
	timestamp := strconv.FormatInt(nowFn().Unix(), 10)
	signature := signWebhookPayload(p.cfg.secretKey, webhookID, timestamp, body)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-approval-service", p.cfg.serviceID)
	req.Header.Set("webhook-id", webhookID)
	req.Header.Set("webhook-timestamp", timestamp)
	req.Header.Set("webhook-signature", signature)

	resp, err := p.cfg.httpClient.Do(req)
	if err != nil {
		return 0, false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode, false, nil
}

func (p *approvalEventPusher) deliver(evt approvalEventEnvelope) {
	body, err := json.Marshal(evt)
	if err != nil {
		log.Error().Err(err).Str("event_type", evt.EventType).Msg("failed to encode approval hub event")
		return
	}

	p.mu.Lock()
	httpTimeout := p.httpTimeout
	maxAttempts := p.maxAttempts
	retryBackoffs := append([]time.Duration(nil), p.retryBackoffs...)
	nowFn := p.now
	p.mu.Unlock()

	if httpTimeout <= 0 {
		httpTimeout = approvalEventHTTPTimeout
	}
	if maxAttempts <= 0 {
		maxAttempts = 1
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if p.ctx.Err() != nil {
			return
		}
		status, fatal, attemptErr := p.deliverAttempt(evt.EventType, body, httpTimeout, nowFn)
		if fatal {
			return
		}
		if attemptErr == nil && status >= 200 && status < 300 {
			log.Info().
				Str("module", "approval_adapter").
				Str("event_type", evt.EventType).
				Str("event_id", evt.EventID).
				Int("status", status).
				Int("attempts", attempt).
				Msg("approval hub event delivered")
			return
		}

		// Do not retry non-retryable HTTP status codes (e.g. 400, 401, 403, 404).
		if attemptErr == nil && !isRetryableApprovalStatus(status) {
			log.Warn().
				Str("module", "approval_adapter").
				Int("status", status).
				Str("event_type", evt.EventType).
				Str("event_id", evt.EventID).
				Int("attempts", attempt).
				Msg("approval hub rejected event")
			return
		}

		// All bounded retry attempts exhausted.
		if attempt == maxAttempts {
			if attemptErr != nil {
				log.Warn().
					Str("module", "approval_adapter").
					Err(attemptErr).
					Str("event_type", evt.EventType).
					Str("event_id", evt.EventID).
					Int("attempts", attempt).
					Msg("approval hub event delivery failed")
			} else {
				log.Warn().
					Str("module", "approval_adapter").
					Int("status", status).
					Str("event_type", evt.EventType).
					Str("event_id", evt.EventID).
					Int("attempts", attempt).
					Msg("approval hub rejected event")
			}
			return
		}

		backoff := retryBackoffForAttempt(retryBackoffs, attempt)
		log.Debug().
			Str("module", "approval_adapter").
			Str("event_type", evt.EventType).
			Str("event_id", evt.EventID).
			Int("attempt", attempt).
			Int("max_attempts", maxAttempts).
			Int("status", status).
			Err(attemptErr).
			Dur("backoff", backoff).
			Msg("retrying approval hub event delivery")

		if !p.waitBackoff(backoff) {
			log.Warn().
				Str("module", "approval_adapter").
				Str("event_type", evt.EventType).
				Str("event_id", evt.EventID).
				Int("attempts", attempt).
				Int("status", status).
				Err(attemptErr).
				Msg("approval hub event delivery cancelled during shutdown")
			return
		}
	}
}

func boolPtr(v bool) *bool { return &v }

func buildActiveGrantPayload(meta KeyMetadata, includeUsage bool) adapterGrantPayload {
	requester, purpose := splitRequesterAndPurpose(meta.Label)
	payload := adapterGrantPayload{
		GrantID:        meta.KeyID,
		RequestID:      meta.RequestID,
		ResourceLabel:  formatResourceLabel(meta.RoomName),
		RequesterLabel: requester,
		Purpose:        purpose,
		Status:         "active",
		TTLSeconds:     meta.TTLSeconds,
		Sliding:        boolPtr(meta.Sliding),
		ExpiresAt:      meta.ExpiresAt.UTC().Format(time.RFC3339),
		Revocable:      boolPtr(true),
	}
	if includeUsage {
		accessCount := meta.AccessCount
		activeConns := meta.ActiveConnections
		payload.AccessCount = &accessCount
		payload.ActiveConnections = &activeConns
		if meta.LastUsedAt != nil {
			payload.LastUsedAt = meta.LastUsedAt.UTC().Format(time.RFC3339)
		}
	}
	return payload
}

func buildPendingRequestPayload(meta PendingRequestMetadata, serviceWebURL string, includeStatus bool) adapterRequestEventPayload {
	requester, purpose := splitRequesterAndPurpose(meta.Label)
	payload := adapterRequestEventPayload{
		RequestID:           meta.RequestID,
		RequesterLabel:      requester,
		Purpose:             purpose,
		ResourceLabel:       formatResourceLabel(meta.RoomName),
		UserCode:            meta.UserCode,
		Scopes:              []string{"cdp"},
		RequestedTTLSeconds: meta.RequestedTTLSeconds,
		Sliding:             boolPtr(meta.RequestedSliding),
		ExpiresAt:           meta.ExpiresAt.UTC().Format(time.RFC3339),
		ServiceWebURL:       serviceWebURL,
		Metadata:            cloneMetadataMap(meta.Metadata),
	}
	if includeStatus {
		payload.Status = "pending"
	}
	return payload
}

func (m *Manager) serviceWebURL(r *http.Request, roomName, storedApprovalURL string) string {
	if storedApprovalURL != "" {
		return storedApprovalURL
	}
	if m.publicURL != nil {
		if base, err := m.roomURL(nil, roomName); err == nil {
			return m.approvalURLFromRoomBase(base, roomName)
		}
	}
	if r != nil {
		if base, err := m.roomURL(r, roomName); err == nil {
			return m.approvalURLFromRoomBase(base, roomName)
		}
	}
	return ""
}

func (m *Manager) emitApprovalEvent(eventType string, req *adapterRequestEventPayload, grant *adapterGrantPayload) {
	if !m.ApprovalAdapterEnabled() || m.adapter.pusher == nil {
		return
	}
	m.adapter.pusher.enqueue(approvalEventEnvelope{
		EventID:    randomPrefixedID("evt_"),
		EventType:  eventType,
		OccurredAt: m.adapter.now().UTC().Format(time.RFC3339),
		Request:    req,
		Grant:      grant,
	})
}

func (m *Manager) emitRequestCreated(meta PendingRequestMetadata, serviceWebURL string) {
	payload := buildPendingRequestPayload(meta, serviceWebURL, false)
	m.emitApprovalEvent("request.created", &payload, nil)
}

func (m *Manager) emitRequestUpdated(meta PendingRequestMetadata, serviceWebURL string) {
	payload := buildPendingRequestPayload(meta, serviceWebURL, false)
	m.emitApprovalEvent("request.updated", &payload, nil)
}

func (m *Manager) emitRequestResolved(requestID, status, resolvedBy, reason string, grant *KeyMetadata, metadata map[string]any) {
	reqPayload := &adapterRequestEventPayload{
		RequestID:  requestID,
		Status:     status,
		ResolvedBy: resolvedBy,
		Reason:     reason,
		Metadata:   cloneMetadataMap(metadata),
	}
	var grantPayload *adapterGrantPayload
	if grant != nil {
		gp := buildActiveGrantPayload(*grant, false)
		grantPayload = &gp
	}
	m.emitApprovalEvent("request.resolved", reqPayload, grantPayload)
}

func (m *Manager) emitGrantUpdated(meta KeyMetadata) {
	gp := buildActiveGrantPayload(meta, false)
	m.emitApprovalEvent("grant.updated", nil, &gp)
}

func (m *Manager) emitGrantRevoked(meta KeyMetadata, status, revokedBy, reason string) {
	requester, purpose := splitRequesterAndPurpose(meta.Label)
	gp := &adapterGrantPayload{
		GrantID:        meta.KeyID,
		RequestID:      meta.RequestID,
		ResourceLabel:  formatResourceLabel(meta.RoomName),
		RequesterLabel: requester,
		Purpose:        purpose,
		Status:         status,
		RevokedBy:      revokedBy,
		Reason:         reason,
	}
	m.emitApprovalEvent("grant.revoked", nil, gp)
}

// --- Inbound Adapter Endpoints (Hub -> Service) ---

type adapterErrorResponse struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
	Message string `json:"message"`
}

func writeAdapterJSONBytes(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeAdapterJSON(w http.ResponseWriter, status int, value any) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		fallback := []byte(`{"ok":false,"error":"INTERNAL_ERROR","message":"failed to encode response"}`)
		writeAdapterJSONBytes(w, http.StatusInternalServerError, fallback)
		return fallback
	}
	writeAdapterJSONBytes(w, status, body)
	return body
}

func writeAdapterError(w http.ResponseWriter, status int, code, message string) []byte {
	return writeAdapterJSON(w, status, adapterErrorResponse{
		OK:      false,
		Error:   code,
		Message: message,
	})
}

func (m *Manager) adapterAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.ApprovalAdapterEnabled() {
			writeAdapterError(w, http.StatusNotFound, "NOT_FOUND", "Approval adapter is not configured")
			return
		}
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, approvalAdapterMaxBodyBytes))
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeAdapterError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "Request body too large")
				return
			}
			writeAdapterError(w, http.StatusBadRequest, "INVALID_REQUEST", "Unable to read request body")
			return
		}
		if err := verifyWebhookRequest(
			m.adapter.cfg.secretKey,
			m.adapter.now(),
			r.Header.Get("webhook-id"),
			r.Header.Get("webhook-timestamp"),
			r.Header.Get("webhook-signature"),
			rawBody,
		); err != nil {
			writeAdapterError(w, http.StatusUnauthorized, "UNAUTHORIZED", err.Error())
			return
		}
		ctx := context.WithValue(r.Context(), rawBodyContextKey{}, rawBody)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func rawBodyFromContext(r *http.Request) []byte {
	if raw, ok := r.Context().Value(rawBodyContextKey{}).([]byte); ok {
		return raw
	}
	return nil
}

// MountApprovalAdapter mounts the protocol-neutral Approval Adapter Protocol v1
// endpoints under /approval-adapter/v1 (outside Owner auth).
func (m *Manager) MountApprovalAdapter(r chi.Router) {
	r.Use(m.adapterAuthMiddleware)
	r.Get("/prompt", m.handleAdapterGetPrompt)
	r.Get("/requests", m.handleAdapterListRequests)
	r.Post("/requests/{requestID}/approve", m.handleAdapterApproveRequest)
	r.Post("/requests/{requestID}/deny", m.handleAdapterDenyRequest)
	r.Get("/grants", m.handleAdapterListGrants)
	r.Post("/grants/{grantID}/revoke", m.handleAdapterRevokeGrant)
	r.Patch("/grants/{grantID}", m.handleAdapterUpdateGrant)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		writeAdapterError(w, http.StatusNotFound, "NOT_FOUND", "Approval adapter endpoint not found")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		writeAdapterError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed")
	})
}

type adapterActor struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Source string `json:"source"`
}

type adapterPolicyOverride struct {
	TTLSeconds json.RawMessage `json:"ttl_seconds"`
	Sliding    json.RawMessage `json:"sliding"`
}

type adapterApproveBody struct {
	Actor          *adapterActor          `json:"actor"`
	IdempotencyKey string                 `json:"idempotency_key"`
	PolicyOverride *adapterPolicyOverride `json:"policy_override"`
}

type adapterDenyBody struct {
	Actor          *adapterActor `json:"actor"`
	IdempotencyKey string        `json:"idempotency_key"`
	Reason         string        `json:"reason"`
}

type adapterRevokeBody struct {
	Actor          *adapterActor `json:"actor"`
	IdempotencyKey string        `json:"idempotency_key"`
	Reason         string        `json:"reason"`
}

type adapterUpdateGrantBody struct {
	Actor          *adapterActor   `json:"actor"`
	IdempotencyKey string          `json:"idempotency_key"`
	TTLSeconds     json.RawMessage `json:"ttl_seconds"`
	Sliding        json.RawMessage `json:"sliding"`
}

func decodeSingleObject(raw []byte, dst any, allowEmpty bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return errors.New("request body must be a JSON object")
	}
	if trimmed[0] != '{' {
		return errors.New("request body must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if err := decoder.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("expected a single JSON object")
	}
	return nil
}

func (m *Manager) checkIdempotency(w http.ResponseWriter, r *http.Request, key string) (idempotencyKey, bool) {
	ik := idempotencyKey{
		method: r.Method,
		path:   r.URL.Path,
		key:    strings.TrimSpace(key),
	}
	if ik.key == "" {
		return ik, false
	}
	if status, body, hit := m.adapter.idempotency.get(ik, m.adapter.now()); hit {
		writeAdapterJSONBytes(w, status, body)
		return ik, true
	}
	return ik, false
}

func (m *Manager) finishIdempotent(w http.ResponseWriter, ik idempotencyKey, status int, value any) {
	body := writeAdapterJSON(w, status, value)
	if ik.key != "" {
		m.adapter.idempotency.put(ik, status, body, m.adapter.now())
	}
}

func (m *Manager) handleAdapterGetPrompt(w http.ResponseWriter, r *http.Request) {
	base, err := m.publicRoomPrefixURL(r)
	if err != nil {
		writeAdapterError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	requestURL := base.String() + "<room>/agent/requests"
	prompt := serviceDevicePrompt(requestURL)
	if prompt == "" || len(prompt) > approvalAdapterMaxPromptBytes {
		writeAdapterError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "Agent prompt exceeds protocol limits")
		return
	}
	writeAdapterJSON(w, http.StatusOK, struct {
		OK        bool   `json:"ok"`
		Prompt    string `json:"prompt"`
		UpdatedAt string `json:"updated_at"`
	}{
		OK:        true,
		Prompt:    prompt,
		UpdatedAt: m.adapter.startedAt.UTC().Format(time.RFC3339),
	})
}

func (m *Manager) handleAdapterListRequests(w http.ResponseWriter, r *http.Request) {
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	items := make([]adapterRequestEventPayload, 0)
	if statusFilter == "" || statusFilter == "pending" {
		snapshots := m.approvals.listAllPendingSnapshots()
		items = make([]adapterRequestEventPayload, 0, len(snapshots))
		for _, snap := range snapshots {
			if !snap.publishToHub {
				continue
			}
			webURL := m.serviceWebURL(nil, snap.RoomName, snap.approvalURL)
			items = append(items, buildPendingRequestPayload(snap.PendingRequestMetadata, webURL, true))
		}
	}
	writeAdapterJSON(w, http.StatusOK, struct {
		OK       bool                         `json:"ok"`
		Requests []adapterRequestEventPayload `json:"requests"`
	}{
		OK:       true,
		Requests: items,
	})
}

func (m *Manager) handleAdapterListGrants(w http.ResponseWriter, r *http.Request) {
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	items := make([]adapterGrantPayload, 0)
	if statusFilter == "" || statusFilter == "active" {
		keys := m.registry.listAll()
		items = make([]adapterGrantPayload, 0, len(keys))
		for _, meta := range keys {
			items = append(items, buildActiveGrantPayload(meta, true))
		}
	}
	writeAdapterJSON(w, http.StatusOK, struct {
		OK     bool                  `json:"ok"`
		Grants []adapterGrantPayload `json:"grants"`
	}{
		OK:     true,
		Grants: items,
	})
}

func (m *Manager) handleAdapterApproveRequest(w http.ResponseWriter, r *http.Request) {
	raw := rawBodyFromContext(r)
	var body adapterApproveBody
	if err := decodeSingleObject(raw, &body, true); err != nil {
		writeAdapterError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}

	var ttlOverride *int
	var slidingOverride *bool
	if body.PolicyOverride != nil {
		if body.PolicyOverride.TTLSeconds != nil {
			seconds, err := parseStrictTTL(body.PolicyOverride.TTLSeconds)
			if err != nil {
				writeAdapterError(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
				return
			}
			ttlOverride = &seconds
		}
		if body.PolicyOverride.Sliding != nil {
			sliding, err := parseStrictBool(body.PolicyOverride.Sliding, "sliding")
			if err != nil {
				writeAdapterError(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
				return
			}
			slidingOverride = &sliding
		}
	}

	ik, replayed := m.checkIdempotency(w, r, body.IdempotencyKey)
	if replayed {
		return
	}

	requestID := chi.URLParam(r, "requestID")
	if roomName, _, ok := m.approvals.peekPending(requestID); ok {
		if m.rooms == nil {
			m.finishIdempotent(w, ik, http.StatusNotFound, adapterErrorResponse{
				OK:      false,
				Error:   "NOT_FOUND",
				Message: fmt.Sprintf("Managed room %q not found", roomName),
			})
			return
		}
		entry, err := m.rooms.GetEntryByName(r.Context(), roomName)
		if errors.Is(err, types.ErrRoomNotFound) || (entry == nil && err == nil) {
			m.finishIdempotent(w, ik, http.StatusNotFound, adapterErrorResponse{
				OK:      false,
				Error:   "NOT_FOUND",
				Message: fmt.Sprintf("Managed room %q not found", roomName),
			})
			return
		}
		if err != nil {
			writeAdapterError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Unable to resolve managed room")
			return
		}
	}

	resolveURLs := func(roomName, storedRoomBaseURL string) (string, string, error) {
		var cdpURL string
		if m.publicURL != nil {
			if base, err := m.roomURL(nil, roomName); err == nil {
				cdpURL = base.String()
			}
		}
		if cdpURL == "" && storedRoomBaseURL != "" {
			cdpURL = storedRoomBaseURL
		}
		if cdpURL == "" {
			if base, err := m.roomURL(r, roomName); err == nil {
				cdpURL = base.String()
			} else {
				cdpURL = m.roomPathPrefix + "/" + roomName + "/"
			}
		}
		return cdpURL, m.viewerURLFromCDPURL(cdpURL, roomName), nil
	}

	metadata, err := m.approvals.approveByID(requestID, m.registry, "", ttlOverride, slidingOverride, resolveURLs)
	if err != nil {
		switch {
		case errors.Is(err, errRequestNotFound):
			m.finishIdempotent(w, ik, http.StatusNotFound, adapterErrorResponse{
				OK:      false,
				Error:   "NOT_FOUND",
				Message: "Approval request not found",
			})
		case errors.Is(err, errRequestExpired):
			m.finishIdempotent(w, ik, http.StatusGone, adapterErrorResponse{
				OK:      false,
				Error:   "EXPIRED",
				Message: "Approval request has expired",
			})
		case errors.Is(err, errRequestNotActive):
			m.finishIdempotent(w, ik, http.StatusConflict, adapterErrorResponse{
				OK:      false,
				Error:   "ALREADY_RESOLVED",
				Message: "Approval request is already resolved",
			})
		default:
			writeAdapterError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Unable to issue temporary key")
		}
		return
	}

	logAdapterAudit("request.approve", body.Actor, requestID, metadata.KeyID)
	grant := buildActiveGrantPayload(metadata, false)
	m.finishIdempotent(w, ik, http.StatusOK, struct {
		OK        bool                `json:"ok"`
		Status    string              `json:"status"`
		RequestID string              `json:"request_id"`
		Grant     adapterGrantPayload `json:"grant"`
	}{
		OK:        true,
		Status:    "approved",
		RequestID: requestID,
		Grant:     grant,
	})
}

func (m *Manager) handleAdapterDenyRequest(w http.ResponseWriter, r *http.Request) {
	raw := rawBodyFromContext(r)
	var body adapterDenyBody
	if err := decodeSingleObject(raw, &body, true); err != nil {
		writeAdapterError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}

	ik, replayed := m.checkIdempotency(w, r, body.IdempotencyKey)
	if replayed {
		return
	}

	requestID := chi.URLParam(r, "requestID")
	if err := m.approvals.denyByID(requestID); err != nil {
		switch {
		case errors.Is(err, errRequestNotFound):
			m.finishIdempotent(w, ik, http.StatusNotFound, adapterErrorResponse{
				OK:      false,
				Error:   "NOT_FOUND",
				Message: "Approval request not found",
			})
		case errors.Is(err, errRequestExpired):
			m.finishIdempotent(w, ik, http.StatusGone, adapterErrorResponse{
				OK:      false,
				Error:   "EXPIRED",
				Message: "Approval request has expired",
			})
		case errors.Is(err, errRequestNotActive):
			m.finishIdempotent(w, ik, http.StatusConflict, adapterErrorResponse{
				OK:      false,
				Error:   "ALREADY_RESOLVED",
				Message: "Approval request is already resolved",
			})
		default:
			writeAdapterError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Unable to deny approval request")
		}
		return
	}

	logAdapterAudit("request.deny", body.Actor, requestID, "")
	m.finishIdempotent(w, ik, http.StatusOK, struct {
		OK        bool   `json:"ok"`
		Status    string `json:"status"`
		RequestID string `json:"request_id"`
	}{
		OK:        true,
		Status:    "denied",
		RequestID: requestID,
	})
}

func (m *Manager) handleAdapterRevokeGrant(w http.ResponseWriter, r *http.Request) {
	raw := rawBodyFromContext(r)
	var body adapterRevokeBody
	if err := decodeSingleObject(raw, &body, true); err != nil {
		writeAdapterError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}

	ik, replayed := m.checkIdempotency(w, r, body.IdempotencyKey)
	if replayed {
		return
	}

	grantID := chi.URLParam(r, "grantID")
	if _, ok := m.registry.revokeByID(grantID); !ok {
		m.finishIdempotent(w, ik, http.StatusNotFound, adapterErrorResponse{
			OK:      false,
			Error:   "NOT_FOUND",
			Message: "Grant not found",
		})
		return
	}
	m.approvals.wipePickupForKey(grantID)

	logAdapterAudit("grant.revoke", body.Actor, "", grantID)
	m.finishIdempotent(w, ik, http.StatusOK, struct {
		OK      bool   `json:"ok"`
		Status  string `json:"status"`
		GrantID string `json:"grant_id"`
	}{
		OK:      true,
		Status:  "revoked",
		GrantID: grantID,
	})
}

func (m *Manager) handleAdapterUpdateGrant(w http.ResponseWriter, r *http.Request) {
	raw := rawBodyFromContext(r)
	var body adapterUpdateGrantBody
	if err := decodeSingleObject(raw, &body, false); err != nil {
		writeAdapterError(w, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	if body.TTLSeconds == nil && body.Sliding == nil {
		writeAdapterError(w, http.StatusBadRequest, "INVALID_POLICY", "At least one of ttl_seconds or sliding is required")
		return
	}

	var ttlUpdate *int
	var slidingUpdate *bool
	if body.TTLSeconds != nil {
		seconds, err := parseStrictTTL(body.TTLSeconds)
		if err != nil {
			writeAdapterError(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
			return
		}
		ttlUpdate = &seconds
	}
	if body.Sliding != nil {
		sliding, err := parseStrictBool(body.Sliding, "sliding")
		if err != nil {
			writeAdapterError(w, http.StatusBadRequest, "INVALID_POLICY", err.Error())
			return
		}
		slidingUpdate = &sliding
	}

	ik, replayed := m.checkIdempotency(w, r, body.IdempotencyKey)
	if replayed {
		return
	}

	grantID := chi.URLParam(r, "grantID")
	updated, err := m.registry.updateByID(grantID, ttlUpdate, slidingUpdate)
	if err != nil {
		if errors.Is(err, errKeyNotFound) {
			m.finishIdempotent(w, ik, http.StatusNotFound, adapterErrorResponse{
				OK:      false,
				Error:   "NOT_FOUND",
				Message: "Grant not found",
			})
			return
		}
		writeAdapterError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Unable to update grant")
		return
	}
	m.approvals.syncPickupForKey(updated)

	logAdapterAudit("grant.update", body.Actor, updated.RequestID, updated.KeyID)
	grant := buildActiveGrantPayload(updated, false)
	m.finishIdempotent(w, ik, http.StatusOK, struct {
		OK    bool                `json:"ok"`
		Grant adapterGrantPayload `json:"grant"`
	}{
		OK:    true,
		Grant: grant,
	})
}

func logAdapterAudit(action string, actor *adapterActor, requestID, grantID string) {
	evt := log.Info().Str("module", "approval_adapter").Str("action", action)
	if requestID != "" {
		evt = evt.Str("request_id", requestID)
	}
	if grantID != "" {
		evt = evt.Str("grant_id", grantID)
	}
	if actor != nil {
		if actor.ID != "" {
			evt = evt.Str("actor_id", actor.ID)
		}
		if actor.Label != "" {
			evt = evt.Str("actor_label", actor.Label)
		}
		if actor.Source != "" {
			evt = evt.Str("actor_source", actor.Source)
		}
	}
	evt.Msg("approval adapter action applied")
}
