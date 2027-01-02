// Package agent grants temporary CDP access to the Chromium already displayed
// in a managed room. It does not create browsers, contexts, pages or containers.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"

	"github.com/m1k1o/neko-rooms/internal/types"
)

type roomLookup interface {
	GetEntryByName(context.Context, string) (*types.RoomEntry, error)
}

type roomWaker interface {
	WakeAndWaitCDP(context.Context, string) error
}

type Manager struct {
	rooms          roomLookup
	registry       *registry
	approvals      *approvalStore
	adapter        *approvalAdapter
	publicURL      *url.URL
	adminPrefix    string
	roomPathPrefix string
	hasRoomPrefix  bool
	wakeOnDemand   bool
	activity       types.ActivityRecorder
	transport      *http.Transport
	dialer         websocket.Dialer
}

type Options struct {
	PublicURL            string
	AdminPathPrefix      string
	RoomPathPrefix       string
	KeyStorePath         string
	ApprovalHubURL       string
	ApprovalHubServiceID string
	ApprovalHubSecret    string
	ApprovalHubClient    *http.Client
	WakeOnDemand         bool
	Activity             types.ActivityRecorder
}

func New(rooms roomLookup, publicURL string, adminPathPrefix ...string) (*Manager, error) {
	rawPrefix := ""
	if len(adminPathPrefix) > 0 {
		rawPrefix = adminPathPrefix[0]
	}
	return NewWithOptions(rooms, Options{
		PublicURL:       publicURL,
		AdminPathPrefix: rawPrefix,
	})
}

func NewWithOptions(rooms roomLookup, opts Options) (*Manager, error) {
	hasRoomPrefix := opts.RoomPathPrefix != ""
	cleanRoomPrefix := "/rooms"
	if hasRoomPrefix {
		cleanRoomPrefix = strings.TrimSuffix(path.Join("/", path.Clean(opts.RoomPathPrefix)), "/")
	}
	var base *url.URL
	if opts.PublicURL != "" {
		var err error
		base, err = url.Parse(opts.PublicURL)
		if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Opaque != "" {
			return nil, errors.New("agent.public_url must be an absolute HTTP(S) public prefix without credentials, query or fragment")
		}
		base.Path = strings.TrimRight(base.Path, "/") + "/"
		base.RawPath = ""
		if hasRoomPrefix && cleanRoomPrefix != "/rooms" && strings.HasSuffix(base.Path, "/rooms/") {
			sitePrefix := strings.TrimSuffix(base.Path, "/rooms/")
			base.Path = sitePrefix + cleanRoomPrefix + "/"
		}
	}
	adapter, err := newApprovalAdapter(opts.ApprovalHubURL, opts.ApprovalHubServiceID, opts.ApprovalHubSecret, opts.ApprovalHubClient)
	if err != nil {
		return nil, err
	}
	rawPrefix := "/"
	if opts.AdminPathPrefix != "" {
		rawPrefix = opts.AdminPathPrefix
	}
	cleanPrefix := strings.TrimSuffix(path.Join("/", path.Clean(rawPrefix)), "/")
	dial := (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	m := &Manager{
		rooms:          rooms,
		adapter:        adapter,
		publicURL:      base,
		adminPrefix:    cleanPrefix,
		roomPathPrefix: cleanRoomPrefix,
		hasRoomPrefix:  hasRoomPrefix,
		wakeOnDemand:   opts.WakeOnDemand,
		activity:       opts.Activity,
		transport: &http.Transport{
			DialContext:           dial,
			ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		},
		dialer: websocket.Dialer{NetDialContext: dial, HandshakeTimeout: 10 * time.Second},
	}
	reg, err := newRegistryWithHooks(
		opts.KeyStorePath,
		func(meta KeyMetadata, reason keyInvalidationReason) {
			if reason == keyInvalidatedExpired {
				m.emitGrantRevoked(meta, "expired", "system", "Grant expired")
			}
		},
		func(meta KeyMetadata) {
			m.emitGrantUpdated(meta)
		},
	)
	if err != nil {
		adapter.shutdown()
		return nil, err
	}
	m.registry = reg
	m.approvals = newApprovalStoreWithHooks(func(meta PendingRequestMetadata) {
		m.emitRequestResolved(meta.RequestID, "expired", "system", "Request expired", nil, meta.Metadata)
	})
	return m, nil
}

func (m *Manager) ActiveKeyCount() int {
	return m.registry.count()
}

// Mount is called only from the existing, admin-protected API mount.
func (m *Manager) Mount(r chi.Router) {
	r.Route("/agent", func(r chi.Router) {
		r.Get("/requests", m.listAllRequests)
		r.Get("/keys", m.listAllKeys)
		r.Route("/rooms/{roomName}", func(r chi.Router) {
			r.Get("/prompt", m.getPrompt)
			r.Route("/requests", func(r chi.Router) {
				r.Get("/", m.listRequests)
				r.Post("/{requestID}/approve", m.approveRequest)
				r.Post("/{requestID}/deny", m.denyRequest)
			})
			r.Route("/keys", func(r chi.Router) {
				r.Get("/", m.listKeys)
				r.Patch("/{keyID}", m.updateKey)
				r.Delete("/{keyID}", m.revokeKey)
			})
		})
	})
}

func (m *Manager) Shutdown() {
	m.approvals.shutdown()
	m.registry.shutdown()
	m.adapter.shutdown()
	m.transport.CloseIdleConnections()
}

func (m *Manager) getPrompt(w http.ResponseWriter, r *http.Request) {
	room := chi.URLParam(r, "roomName")
	if _, ok := m.lookupRoom(w, r, room); !ok {
		return
	}
	base, err := m.roomURL(r, room)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	requestURL := base.String() + "agent/requests"
	roomViewerURL := m.viewerURLFromRoomBase(base, room)
	writeJSON(w, http.StatusOK, struct {
		RoomName   string `json:"room_name"`
		RoomURL    string `json:"room_url"`
		RequestURL string `json:"request_url"`
		Prompt     string `json:"prompt"`
	}{
		RoomName:   room,
		RoomURL:    roomViewerURL,
		RequestURL: requestURL,
		Prompt:     shortDevicePrompt(room, requestURL),
	})
}

func (m *Manager) listAllRequests(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}{Requests: m.approvals.listAllPending()})
}

func (m *Manager) listAllKeys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Keys []KeyMetadata `json:"keys"`
	}{Keys: m.registry.listAll()})
}

func (m *Manager) listRequests(w http.ResponseWriter, r *http.Request) {
	room := chi.URLParam(r, "roomName")
	if _, ok := m.lookupRoom(w, r, room); !ok {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Requests []PendingRequestMetadata `json:"requests"`
	}{Requests: m.approvals.listPending(room)})
}

func parseStrictTTL(raw json.RawMessage) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, fmt.Errorf("ttl_seconds must be an integer between 1 and %d", maxTTLSeconds)
	}
	var seconds int64
	if err := json.Unmarshal(trimmed, &seconds); err != nil || seconds <= 0 || seconds > maxTTLSeconds {
		return 0, fmt.Errorf("ttl_seconds must be an integer between 1 and %d", maxTTLSeconds)
	}
	return int(seconds), nil
}

func parseStrictBool(raw json.RawMessage, field string) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return false, nil
	}
	return false, fmt.Errorf("%s must be a boolean", field)
}

func parseStrictLabel(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("label must be a non-empty string")
	}
	var rawLabel string
	if err := json.Unmarshal(trimmed, &rawLabel); err != nil {
		return "", errors.New("label must be a non-empty string")
	}
	cleaned := sanitizeLabel(rawLabel)
	if cleaned == "" {
		return "", errors.New("label must be a non-empty string")
	}
	return cleaned, nil
}

func (m *Manager) approveRequest(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unable to read request body", http.StatusBadRequest)
		return
	}
	var ttlOverride *int
	var slidingOverride *bool
	label := ""
	if len(bytes.TrimSpace(raw)) > 0 {
		var request *struct {
			TTLSeconds json.RawMessage `json:"ttl_seconds"`
			Sliding    json.RawMessage `json:"sliding"`
			Label      string          `json:"label"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil || request == nil {
			http.Error(w, "expected a JSON object with optional ttl_seconds, sliding and label", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			http.Error(w, "expected a single JSON object", http.StatusBadRequest)
			return
		}
		if request.TTLSeconds != nil {
			seconds, err := parseStrictTTL(request.TTLSeconds)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			ttlOverride = &seconds
		}
		if request.Sliding != nil {
			sliding, err := parseStrictBool(request.Sliding, "sliding")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			slidingOverride = &sliding
		}
		label = request.Label
	}
	room := chi.URLParam(r, "roomName")
	if _, ok := m.lookupRoom(w, r, room); !ok {
		return
	}
	base, err := m.roomURL(r, room)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	requestID := chi.URLParam(r, "requestID")
	roomViewerURL := m.viewerURLFromRoomBase(base, room)
	metadata, reqMetadata, publishToHub, err := m.approvals.approve(room, requestID, label, ttlOverride, slidingOverride, base.String(), roomViewerURL, m.registry)
	if err != nil {
		switch {
		case errors.Is(err, errRequestNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, errRequestExpired):
			http.Error(w, err.Error(), http.StatusGone)
		case errors.Is(err, errRequestNotActive):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, "unable to issue temporary key", http.StatusServiceUnavailable)
		}
		return
	}
	if publishToHub {
		m.emitRequestResolved(requestID, "approved", "web-admin", "Approved on service UI", &metadata, reqMetadata)
	}
	writeJSON(w, http.StatusOK, metadata)
}

func (m *Manager) denyRequest(w http.ResponseWriter, r *http.Request) {
	room := chi.URLParam(r, "roomName")
	if _, ok := m.lookupRoom(w, r, room); !ok {
		return
	}
	requestID := chi.URLParam(r, "requestID")
	reqMetadata, publishToHub, err := m.approvals.deny(room, requestID)
	if err != nil {
		switch {
		case errors.Is(err, errRequestNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, errRequestExpired):
			http.Error(w, err.Error(), http.StatusGone)
		case errors.Is(err, errRequestNotActive):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, "unable to deny approval request", http.StatusServiceUnavailable)
		}
		return
	}
	if publishToHub {
		m.emitRequestResolved(requestID, "denied", "web-admin", "Denied on service UI", nil, reqMetadata)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *Manager) handleCreateRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "creating an approval request requires POST", http.StatusMethodNotAllowed)
		return
	}
	room := chi.URLParam(r, "roomName")
	if !isValidRoomName(room) {
		http.Error(w, "invalid room name", http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unable to read request body", http.StatusBadRequest)
		return
	}
	label := ""
	requestedTTL := defaultTTLSeconds
	requestedSliding := false
	var customMetadata map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		var payload *struct {
			Label      string          `json:"label"`
			TTLSeconds json.RawMessage `json:"ttl_seconds"`
			Sliding    json.RawMessage `json:"sliding"`
			Metadata   json.RawMessage `json:"metadata"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&payload); err != nil || payload == nil {
			http.Error(w, "expected a JSON object with optional label, ttl_seconds, sliding and metadata", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			http.Error(w, "expected a single JSON object", http.StatusBadRequest)
			return
		}
		if payload.TTLSeconds != nil {
			seconds, err := parseStrictTTL(payload.TTLSeconds)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			requestedTTL = seconds
		}
		if payload.Sliding != nil {
			sliding, err := parseStrictBool(payload.Sliding, "sliding")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			requestedSliding = sliding
		}
		if payload.Metadata != nil {
			parsedMeta, err := parseAndValidateMetadata(payload.Metadata)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			customMetadata = parsedMeta
		}
		label = payload.Label
	}
	base, err := m.roomURL(r, room)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	approvalLink := m.approvalURLFromRoomBase(base, room)
	roomViewerURL := m.viewerURLFromRoomBase(base, room)
	publishToHub := false
	roomMissingForHub := false
	if m.ApprovalAdapterEnabled() && m.rooms != nil {
		entry, lookupErr := m.rooms.GetEntryByName(r.Context(), room)
		switch {
		case errors.Is(lookupErr, types.ErrRoomNotFound) || (entry == nil && lookupErr == nil):
			// Preserve external 201 anti-enumeration response, but suppress unapprovable hub card.
			publishToHub = false
			roomMissingForHub = true
		case lookupErr != nil:
			log.Warn().
				Str("module", "approval_adapter").
				Str("room", room).
				Err(lookupErr).
				Msg("unable to verify room existence before hub push; proceeding")
			publishToHub = true
		default:
			publishToHub = true
		}
	}
	meta, pollToken, retryAfter, err := m.approvals.createWithURLs(room, label, requestedTTL, requestedSliding, customMetadata, base.String(), approvalLink, publishToHub)
	if err != nil {
		if errors.Is(err, errTooManyRequests) {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		http.Error(w, "unable to create approval request", http.StatusServiceUnavailable)
		return
	}
	if publishToHub {
		m.emitRequestCreated(meta, approvalLink)
	} else if roomMissingForHub {
		log.Info().
			Str("module", "approval_adapter").
			Str("room", room).
			Str("request_id", meta.RequestID).
			Msg("suppressing approval hub push for non-existent room")
	}
	pollURL := base.String() + "agent/requests/" + meta.RequestID
	identity := m.pendingRequestIdentityWithBase(base.String(), room, meta.RequestID, meta.Label, requestStatusPending)
	setAgentIdentityHeaders(w.Header(), identity)
	writeJSON(w, http.StatusCreated, struct {
		RequestID           string        `json:"request_id"`
		UserCode            string        `json:"user_code"`
		Label               string        `json:"label"`
		RoomURL             string        `json:"room_url"`
		ApprovalURL         string        `json:"approval_url"`
		PollToken           string        `json:"poll_token"`
		PollURL             string        `json:"poll_url"`
		PollIntervalSeconds int           `json:"poll_interval_seconds"`
		RequestedTTLSeconds int           `json:"requested_ttl_seconds"`
		RequestedSliding    bool          `json:"requested_sliding"`
		ExpiresAt           time.Time     `json:"expires_at"`
		Instructions        string        `json:"instructions"`
		AgentIdentity       AgentIdentity `json:"agent_identity"`
	}{
		RequestID:           meta.RequestID,
		UserCode:            meta.UserCode,
		Label:               meta.Label,
		RoomURL:             roomViewerURL,
		ApprovalURL:         approvalLink,
		PollToken:           pollToken,
		PollURL:             pollURL,
		PollIntervalSeconds: pollIntervalSeconds,
		RequestedTTLSeconds: meta.RequestedTTLSeconds,
		RequestedSliding:    meta.RequestedSliding,
		ExpiresAt:           meta.ExpiresAt,
		Instructions:        requestPollingInstructions(room, meta.Label, meta.UserCode, approvalLink, roomViewerURL, pollURL, pollToken),
		AgentIdentity:       identity,
	})
}

func (m *Manager) handleRequestItem(w http.ResponseWriter, r *http.Request, requestID string) {
	switch r.Method {
	case http.MethodGet:
		m.handlePollRequest(w, r, requestID)
	case http.MethodPatch:
		m.handleUpdateRequest(w, r, requestID)
	case http.MethodDelete:
		m.handleCancelRequest(w, r, requestID)
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE")
		http.Error(w, "approval request endpoint requires GET, PATCH, or DELETE", http.StatusMethodNotAllowed)
	}
}

func parsePollWaitDuration(r *http.Request) time.Duration {
	raw := strings.TrimSpace(r.URL.Query().Get("wait"))
	if raw == "" {
		return 0
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		return 0
	}
	if seconds > maxPollWaitSeconds {
		seconds = maxPollWaitSeconds
	}
	return time.Duration(seconds) * time.Second
}

func (m *Manager) handlePollRequest(w http.ResponseWriter, r *http.Request, requestID string) {
	w.Header().Set("Cache-Control", "no-store")
	pollToken, ok := extractBearerToken(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	room := chi.URLParam(r, "roomName")
	wait := parsePollWaitDuration(r)
	res, err := m.approvals.pollWait(r.Context(), room, requestID, pollToken, wait, m.registry)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	switch res.status {
	case requestStatusPending:
		identity := m.pendingRequestIdentity(r, res.roomName, res.requestID, res.label, requestStatusPending)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusOK, struct {
			Status              requestStatus `json:"status"`
			RequestID           string        `json:"request_id"`
			UserCode            string        `json:"user_code"`
			Label               string        `json:"label"`
			RoomURL             string        `json:"room_url"`
			RequestedTTLSeconds int           `json:"requested_ttl_seconds"`
			RequestedSliding    bool          `json:"requested_sliding"`
			ExpiresAt           time.Time     `json:"expires_at"`
			PollIntervalSeconds int           `json:"poll_interval_seconds"`
			AgentIdentity       AgentIdentity `json:"agent_identity"`
		}{
			Status:              res.status,
			RequestID:           res.requestID,
			UserCode:            res.userCode,
			Label:               res.label,
			RoomURL:             m.viewerURL(r, res.roomName),
			RequestedTTLSeconds: res.requestedTTLSeconds,
			RequestedSliding:    res.requestedSliding,
			ExpiresAt:           res.expiresAt,
			PollIntervalSeconds: pollIntervalSeconds,
			AgentIdentity:       identity,
		})
	case requestStatusDenied:
		identity := m.pendingRequestIdentity(r, res.roomName, res.requestID, res.label, requestStatusDenied)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusOK, struct {
			Status        requestStatus `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}{
			Status:        res.status,
			RequestID:     res.requestID,
			AgentIdentity: identity,
		})
	case requestStatusApproved:
		base := res.cdpURL
		if base == "" {
			base = m.roomBaseString(r, res.roomName)
		}
		roomViewerURL := res.roomURL
		if roomViewerURL == "" {
			roomViewerURL = m.viewerURLFromCDPURL(base, res.roomName)
		}
		identity := m.activeKeyIdentityWithBase(base, res.roomName, res.keyID, res.label)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusOK, struct {
			Status        requestStatus `json:"status"`
			RequestID     string        `json:"request_id"`
			KeyID         string        `json:"key_id"`
			RoomName      string        `json:"room_name"`
			RoomURL       string        `json:"room_url"`
			Label         string        `json:"label"`
			CDPURL        string        `json:"cdp_url"`
			Token         string        `json:"token"`
			ExpiresAt     time.Time     `json:"expires_at"`
			TTLSeconds    int           `json:"ttl_seconds"`
			Sliding       bool          `json:"sliding"`
			Instructions  string        `json:"instructions"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}{
			Status:        res.status,
			RequestID:     res.requestID,
			KeyID:         res.keyID,
			RoomName:      res.roomName,
			RoomURL:       roomViewerURL,
			Label:         res.label,
			CDPURL:        res.cdpURL,
			Token:         res.token,
			ExpiresAt:     res.expiresAt,
			TTLSeconds:    res.ttlSeconds,
			Sliding:       res.sliding,
			Instructions:  res.instructions,
			AgentIdentity: identity,
		})
	default:
		identity := m.pendingRequestIdentity(r, res.roomName, res.requestID, res.label, res.status)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusGone, struct {
			Status        requestStatus `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}{
			Status:        res.status,
			RequestID:     res.requestID,
			AgentIdentity: identity,
		})
	}
}

func (m *Manager) handleUpdateRequest(w http.ResponseWriter, r *http.Request, requestID string) {
	pollToken, ok := extractBearerToken(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	room := chi.URLParam(r, "roomName")
	if err := m.approvals.authenticate(room, requestID, pollToken); err != nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unable to read request body", http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		http.Error(w, "expected a JSON object with at least one of label, ttl_seconds, or sliding", http.StatusBadRequest)
		return
	}
	var payload *struct {
		Label      json.RawMessage `json:"label"`
		TTLSeconds json.RawMessage `json:"ttl_seconds"`
		Sliding    json.RawMessage `json:"sliding"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil || payload == nil {
		http.Error(w, "expected a JSON object with optional label, ttl_seconds, and sliding", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		http.Error(w, "expected a single JSON object", http.StatusBadRequest)
		return
	}
	if payload.Label == nil && payload.TTLSeconds == nil && payload.Sliding == nil {
		http.Error(w, "at least one of label, ttl_seconds, or sliding is required", http.StatusBadRequest)
		return
	}
	var labelUpdate *string
	var ttlUpdate *int
	var slidingUpdate *bool
	if payload.Label != nil {
		label, err := parseStrictLabel(payload.Label)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		labelUpdate = &label
	}
	if payload.TTLSeconds != nil {
		seconds, err := parseStrictTTL(payload.TTLSeconds)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ttlUpdate = &seconds
	}
	if payload.Sliding != nil {
		sliding, err := parseStrictBool(payload.Sliding, "sliding")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		slidingUpdate = &sliding
	}
	res, err := m.approvals.updatePending(room, requestID, pollToken, labelUpdate, ttlUpdate, slidingUpdate, m.registry)
	if err != nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	switch res.status {
	case requestStatusPending:
		if res.publishToHub {
			m.emitRequestUpdated(PendingRequestMetadata{
				RequestID:           res.requestID,
				UserCode:            res.userCode,
				RoomName:            res.roomName,
				Label:               res.label,
				RequestedTTLSeconds: res.requestedTTLSeconds,
				RequestedSliding:    res.requestedSliding,
				Metadata:            res.metadata,
				ExpiresAt:           res.expiresAt,
			}, m.serviceWebURL(r, res.roomName, res.approvalURL))
		}
		identity := m.pendingRequestIdentity(r, res.roomName, res.requestID, res.label, requestStatusPending)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusOK, struct {
			Status              requestStatus `json:"status"`
			RequestID           string        `json:"request_id"`
			UserCode            string        `json:"user_code"`
			Label               string        `json:"label"`
			RoomURL             string        `json:"room_url"`
			RequestedTTLSeconds int           `json:"requested_ttl_seconds"`
			RequestedSliding    bool          `json:"requested_sliding"`
			ExpiresAt           time.Time     `json:"expires_at"`
			PollIntervalSeconds int           `json:"poll_interval_seconds"`
			AgentIdentity       AgentIdentity `json:"agent_identity"`
		}{
			Status:              res.status,
			RequestID:           res.requestID,
			UserCode:            res.userCode,
			Label:               res.label,
			RoomURL:             m.viewerURL(r, res.roomName),
			RequestedTTLSeconds: res.requestedTTLSeconds,
			RequestedSliding:    res.requestedSliding,
			ExpiresAt:           res.expiresAt,
			PollIntervalSeconds: pollIntervalSeconds,
			AgentIdentity:       identity,
		})
	case requestStatusApproved:
		base := res.cdpURL
		if base == "" {
			base = m.roomBaseString(r, res.roomName)
		}
		identity := m.activeKeyIdentityWithBase(base, res.roomName, res.keyID, res.label)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusConflict, struct {
			Error         string        `json:"error"`
			Status        requestStatus `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}{
			Error:         fmt.Sprintf("approval request is already approved; poll GET to retrieve the key and update label via PATCH %s/%s/agent/me", m.roomPathPrefix, res.roomName),
			Status:        res.status,
			RequestID:     res.requestID,
			AgentIdentity: identity,
		})
	default:
		identity := m.pendingRequestIdentity(r, res.roomName, res.requestID, res.label, res.status)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusGone, struct {
			Status        requestStatus `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}{
			Status:        res.status,
			RequestID:     res.requestID,
			AgentIdentity: identity,
		})
	}
}

func (m *Manager) handleCancelRequest(w http.ResponseWriter, r *http.Request, requestID string) {
	pollToken, ok := extractBearerToken(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	room := chi.URLParam(r, "roomName")
	res, transitioned, err := m.approvals.cancel(room, requestID, pollToken, m.registry)
	if err != nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		return
	}
	if res.status == requestStatusApproved {
		base := res.cdpURL
		if base == "" {
			base = m.roomBaseString(r, res.roomName)
		}
		identity := m.activeKeyIdentityWithBase(base, res.roomName, res.keyID, res.label)
		setAgentIdentityHeaders(w.Header(), identity)
		writeJSON(w, http.StatusConflict, struct {
			Error         string        `json:"error"`
			Status        requestStatus `json:"status"`
			RequestID     string        `json:"request_id"`
			AgentIdentity AgentIdentity `json:"agent_identity"`
		}{
			Error:         fmt.Sprintf("approval request is already approved; poll GET for the key or edit label via PATCH %s/%s/agent/me", m.roomPathPrefix, res.roomName),
			Status:        res.status,
			RequestID:     res.requestID,
			AgentIdentity: identity,
		})
		return
	}
	identity := m.pendingRequestIdentity(r, res.roomName, res.requestID, res.label, res.status)
	setAgentIdentityHeaders(w.Header(), identity)
	statusCode := http.StatusGone
	if transitioned {
		statusCode = http.StatusOK
		if res.publishToHub {
			m.emitRequestResolved(res.requestID, "cancelled", "requester", "Cancelled by requester", nil, res.metadata)
		}
	}
	writeJSON(w, statusCode, struct {
		Status        requestStatus `json:"status"`
		RequestID     string        `json:"request_id"`
		AgentIdentity AgentIdentity `json:"agent_identity"`
	}{
		Status:        res.status,
		RequestID:     res.requestID,
		AgentIdentity: identity,
	})
}

func (m *Manager) handleAgentMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPatch {
		w.Header().Set("Allow", "GET, PATCH")
		http.Error(w, "agent identity endpoint requires GET or PATCH", http.StatusMethodNotAllowed)
		return
	}
	token, _ := extractBearerToken(r)
	room := chi.URLParam(r, "roomName")
	meta, err := m.registry.inspect(token, room)
	if err != nil {
		status := http.StatusUnauthorized
		if errors.Is(err, errWrongRoom) {
			status = http.StatusForbidden
		} else {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, err.Error(), status)
		return
	}
	setAgentIdentityHeaders(w.Header(), m.activeKeyIdentity(r, meta))
	if r.Method == http.MethodPatch {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "unable to read request body", http.StatusBadRequest)
			return
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			http.Error(w, "expected a JSON object with label", http.StatusBadRequest)
			return
		}
		var payload *struct {
			Label json.RawMessage `json:"label"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&payload); err != nil || payload == nil {
			http.Error(w, "expected a JSON object with only label", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			http.Error(w, "expected a single JSON object", http.StatusBadRequest)
			return
		}
		if payload.Label == nil {
			http.Error(w, "label is required", http.StatusBadRequest)
			return
		}
		label, err := parseStrictLabel(payload.Label)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		meta, err = m.registry.updateLabelByToken(token, room, label)
		if err != nil {
			switch {
			case errors.Is(err, errUnauthorized):
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, err.Error(), http.StatusUnauthorized)
			case errors.Is(err, errWrongRoom):
				http.Error(w, err.Error(), http.StatusForbidden)
			default:
				http.Error(w, "unable to persist label update", http.StatusServiceUnavailable)
			}
			return
		}
		m.approvals.syncPickupForKey(meta)
		m.emitGrantUpdated(meta)
	}
	identity := m.activeKeyIdentity(r, meta)
	setAgentIdentityHeaders(w.Header(), identity)
	writeJSON(w, http.StatusOK, struct {
		KeyID         string        `json:"key_id"`
		RoomName      string        `json:"room_name"`
		RoomURL       string        `json:"room_url"`
		Label         string        `json:"label"`
		ExpiresAt     time.Time     `json:"expires_at"`
		TTLSeconds    int           `json:"ttl_seconds"`
		Sliding       bool          `json:"sliding"`
		AgentIdentity AgentIdentity `json:"agent_identity"`
	}{
		KeyID:         meta.KeyID,
		RoomName:      meta.RoomName,
		RoomURL:       m.viewerURL(r, meta.RoomName),
		Label:         meta.Label,
		ExpiresAt:     meta.ExpiresAt,
		TTLSeconds:    meta.TTLSeconds,
		Sliding:       meta.Sliding,
		AgentIdentity: identity,
	})
}

func (m *Manager) listKeys(w http.ResponseWriter, r *http.Request) {
	room := chi.URLParam(r, "roomName")
	if _, ok := m.lookupRoom(w, r, room); !ok {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Keys []KeyMetadata `json:"keys"`
	}{Keys: m.registry.list(room)})
}

func (m *Manager) updateKey(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unable to read request body", http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		http.Error(w, "expected a JSON object with ttl_seconds and/or sliding", http.StatusBadRequest)
		return
	}
	var payload *struct {
		TTLSeconds json.RawMessage `json:"ttl_seconds"`
		Sliding    json.RawMessage `json:"sliding"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil || payload == nil {
		http.Error(w, "expected a JSON object with ttl_seconds and/or sliding", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		http.Error(w, "expected a single JSON object", http.StatusBadRequest)
		return
	}
	if payload.TTLSeconds == nil && payload.Sliding == nil {
		http.Error(w, "at least one of ttl_seconds or sliding is required", http.StatusBadRequest)
		return
	}
	var ttlUpdate *int
	var slidingUpdate *bool
	if payload.TTLSeconds != nil {
		seconds, err := parseStrictTTL(payload.TTLSeconds)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ttlUpdate = &seconds
	}
	if payload.Sliding != nil {
		sliding, err := parseStrictBool(payload.Sliding, "sliding")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		slidingUpdate = &sliding
	}
	updated, err := m.registry.update(chi.URLParam(r, "roomName"), chi.URLParam(r, "keyID"), ttlUpdate, slidingUpdate)
	if err != nil {
		if errors.Is(err, errKeyNotFound) {
			http.Error(w, "temporary key not found in this room", http.StatusNotFound)
			return
		}
		http.Error(w, "unable to update temporary key", http.StatusServiceUnavailable)
		return
	}
	m.approvals.syncPickupForKey(updated)
	m.emitGrantUpdated(updated)
	writeJSON(w, http.StatusOK, updated)
}

func (m *Manager) revokeKey(w http.ResponseWriter, r *http.Request) {
	// A deleted/recreated container must not prevent revocation of its keys.
	keyID := chi.URLParam(r, "keyID")
	revokedMeta, ok := m.registry.revokeWithMeta(chi.URLParam(r, "roomName"), keyID)
	if !ok {
		http.Error(w, "temporary key not found in this room", http.StatusNotFound)
		return
	}
	m.approvals.wipePickupForKey(keyID)
	m.emitGrantRevoked(revokedMeta, "revoked", "web-admin", "Revoked on service UI")
	w.WriteHeader(http.StatusNoContent)
}

func (m *Manager) lookupRoom(w http.ResponseWriter, r *http.Request, name string) (*types.RoomEntry, bool) {
	entry, err := m.rooms.GetEntryByName(r.Context(), name)
	if errors.Is(err, types.ErrRoomNotFound) || (entry == nil && err == nil) {
		http.Error(w, "managed room not found", http.StatusNotFound)
		return nil, false
	}
	if err != nil {
		http.Error(w, "unable to resolve managed room", http.StatusServiceUnavailable)
		return nil, false
	}
	return entry, true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}

func (m *Manager) publicRoomPrefixURL(r *http.Request) (*url.URL, error) {
	var base url.URL
	if m.publicURL != nil {
		base = *m.publicURL
		return &base, nil
	}
	if r == nil {
		return nil, errors.New("public URL is unavailable without request context")
	}
	base.Scheme = "http"
	if r.TLS != nil {
		base.Scheme = "https"
	}
	base.Host = r.Host
	// Use the first forwarded value, matching the outermost public proxy.
	for _, field := range strings.Split(strings.Split(r.Header.Get("Forwarded"), ",")[0], ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok {
			continue
		}
		value = strings.Trim(value, `"`)
		switch strings.ToLower(key) {
		case "proto":
			base.Scheme = value
		case "host":
			base.Host = value
		}
	}
	if proto := firstHeader(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		base.Scheme = proto
	}
	if host := firstHeader(r.Header.Get("X-Forwarded-Host")); host != "" {
		base.Host = host
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, errors.New("invalid forwarded public scheme")
	}
	hostURL, err := url.Parse(base.Scheme + "://" + base.Host)
	if err != nil || hostURL.Host == "" || hostURL.User != nil || hostURL.Path != "" || hostURL.RawQuery != "" || hostURL.Fragment != "" {
		return nil, errors.New("invalid public host")
	}
	base.Path = m.roomPathPrefix + "/"
	return &base, nil
}

func (m *Manager) roomURL(r *http.Request, room string) (*url.URL, error) {
	base, err := m.publicRoomPrefixURL(r)
	if err != nil {
		return nil, err
	}
	base.Path += room + "/"
	return base, nil
}

func (m *Manager) sitePrefixFromPublicURL() string {
	if m.publicURL == nil {
		return ""
	}
	if m.roomPathPrefix != "" {
		suffix := m.roomPathPrefix + "/"
		if strings.HasSuffix(m.publicURL.Path, suffix) {
			return strings.TrimSuffix(m.publicURL.Path, suffix)
		}
	}
	if strings.HasSuffix(m.publicURL.Path, "/rooms/") {
		return strings.TrimSuffix(m.publicURL.Path, "/rooms/")
	}
	return strings.TrimSuffix(m.publicURL.Path, "/")
}

func (m *Manager) approvalURLFromRoomBase(roomBase *url.URL, room string) string {
	sitePrefix := m.sitePrefixFromPublicURL()
	u := url.URL{
		Scheme:   roomBase.Scheme,
		Host:     roomBase.Host,
		Path:     sitePrefix + m.adminPrefix + "/",
		RawQuery: url.Values{"agent": {room}}.Encode(),
	}
	return u.String()
}

func (m *Manager) viewerURLFromRoomBase(roomBase *url.URL, room string) string {
	if roomBase != nil {
		return roomBase.String()
	}
	return m.roomPathPrefix + "/" + room + "/"
}

func (m *Manager) viewerURLFromCDPURL(cdpURL, room string) string {
	parsed, err := url.Parse(cdpURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return m.roomPathPrefix + "/" + room + "/"
	}
	if m.hasRoomPrefix && m.roomPathPrefix != "/rooms" {
		if suffix := "/rooms/" + room + "/"; strings.HasSuffix(parsed.Path, suffix) {
			sitePrefix := strings.TrimSuffix(parsed.Path, suffix)
			u := url.URL{
				Scheme: parsed.Scheme,
				Host:   parsed.Host,
				Path:   sitePrefix + m.roomPathPrefix + "/" + room + "/",
			}
			return u.String()
		}
	}
	return parsed.String()
}

func (m *Manager) viewerURL(r *http.Request, room string) string {
	return m.roomBaseString(r, room)
}

func firstHeader(value string) string {
	return strings.TrimSpace(strings.Split(value, ",")[0])
}

func agentPrompt(cdpURL, roomURL, token, label string, expires time.Time, ttlSeconds int, sliding bool) string {
	displayLabel := label
	if displayLabel == "" {
		displayLabel = "(unset)"
	}
	if roomURL == "" {
		roomURL = cdpURL
	}
	meURL := cdpURL + "agent/me"
	newTabURL := strings.TrimRight(cdpURL, "/") + "/json/new"
	expiryLine := fmt.Sprintf("Expires: %s (UTC) (TTL: %ds, fixed). Connections close when the key expires, is revoked, or Manager restarts.",
		expires.UTC().Format(time.RFC3339Nano), ttlSeconds)
	if sliding {
		expiryLine = fmt.Sprintf("Expires: %s (UTC) (TTL: %ds, sliding renewal enabled: extends by %ds on active CDP traffic). Connections close when the key expires, is revoked, or Manager restarts.",
			expires.UTC().Format(time.RFC3339Nano), ttlSeconds, ttlSeconds)
	}
	return fmt.Sprintf(`Connect through CDP to the same Chromium currently displayed in this Neko room. Do not launch a browser.
Room & CDP URL (room_url / cdp_url): %s
Temporary authentication header: Authorization: Bearer %s
Current identity label: %s
%s

Human screen viewing:
- If a human needs to view or interact with the browser screen (for example to solve a CAPTCHA, log in, or scan a QR code), give them %s — this room base URL (room_url / cdp_url) is the exact same URL humans open in a browser.

Identity inspection & update:
- Inspect your active key identity: GET %s (Authorization: Bearer %s).
- Update your label whenever your identity does not match or your task purpose changes: PATCH %s with Authorization: Bearer %s and JSON {"label":"<agent-name>: <brief-task>"} (only label can be edited; TTL/sliding are owner-controlled).
- Every API and CDP response returns your current identity via agent_identity JSON and/or X-Agent-* (and legacy X-Neko-Agent-*) HTTP headers.

Node.js (Playwright):
const browser = await chromium.connectOverCDP(%q, { headers: { Authorization: %q } });
const context = browser.contexts()[0];
console.log(context.pages().map((page, index) => ({ index, url: page.url() })));

Python (Playwright async API):
browser = await playwright.chromium.connect_over_cdp(%q, headers={"Authorization": %q})
context = browser.contexts[0]
print([{"index": i, "url": page.url} for i, page in enumerate(context.pages)])

HTTP discovery (including /json/version and /json/list) and the WebSocket handshake must use the same Authorization header above. Never put the key in URL/query parameters or substitute page-global extraHTTPHeaders / extra_http_headers for CDP connection authentication.
To open a new tab via HTTP, send PUT %s (optional ?<url>, with the same Authorization header) or use browser WebSocket Target.createTarget.
Reuse only the existing default context and existing pages. Do not launch, call newContext / new_context, or create another browser or isolated context. First list the current tabs and report them, then wait for my task. Do not act independently.
When I say "pause", stop and reply "paused". Wait until I explicitly say "resume", reply "resuming", then continue. Never resume without that instruction.
Never send raw CDP Browser.close or close the shared context or pages. Do not use cleanup that closes the shared browser. When finished, stop and wait for me to revoke the temporary key.
NEVER echo, print, or paste the Bearer token or poll_token into chat messages, logs, public docs, or git.
Private local persistence (separate from disclosure): long-lived / multi-day or sliding-TTL tokens may be atomically saved to your own private 0600 file in your workspace (e.g. .secrets/, gitignored) for reuse across script or process restarts instead of forcing the user to re-approve.
Do not request Neko login passwords, Manager credentials, or long-lived Basic credentials. Use only this temporary Bearer key.`,
		cdpURL, token, displayLabel, expiryLine,
		roomURL,
		meURL, token, meURL, token,
		cdpURL, "Bearer "+token, cdpURL, "Bearer "+token,
		newTabURL)
}
