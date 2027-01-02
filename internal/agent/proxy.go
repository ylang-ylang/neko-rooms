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
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"github.com/m1k1o/neko-rooms/internal/types"
)

const (
	maxDiscoveryBodyBytes = 16 << 20
	maxPlainTextBodyBytes = 64 << 10
)

var containerID = regexp.MustCompile(`^[0-9a-f]{12}$`)

func extractBearerToken(r *http.Request) (string, bool) {
	authorization := r.Header.Values("Authorization")
	if len(authorization) != 1 {
		return "", false
	}
	parts := strings.Fields(authorization[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

// ServeHTTP is mounted outside native admin authentication. It never reads
// Basic credentials, cookies or query parameters to authenticate an agent.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := chi.URLParam(r, "*")
	if rest == "agent/requests" {
		m.handleCreateRequest(w, r)
		return
	}
	if rest == "agent/me" {
		m.handleAgentMe(w, r)
		return
	}
	if strings.HasPrefix(rest, "agent/requests/") {
		requestID := strings.TrimPrefix(rest, "agent/requests/")
		if requestID == "" || strings.Contains(requestID, "/") {
			http.NotFound(w, r)
			return
		}
		m.handleRequestItem(w, r, requestID)
		return
	}

	token, _ := extractBearerToken(r)
	room := chi.URLParam(r, "roomName")
	record, session, err := m.registry.acquire(r.Context(), token, room)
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
	defer m.registry.release(record, session)
	r = r.WithContext(session.ctx)

	if m.activity != nil {
		m.activity.BeginAgentSession(room)
		defer m.activity.EndAgentSession(room)
	}

	meta := m.registry.metadataOf(record)
	identity := m.activeKeyIdentity(r, meta)
	setAgentIdentityHeaders(w.Header(), identity)

	// Always resolve the stable name anew through the instance-label-scoped
	// room manager, for BOTH discovery and WebSocket handshakes.
	entry, ok := m.lookupRoom(w, r, room)
	if !ok {
		return
	}
	if entry.Paused {
		http.Error(w, "managed room is stopped or paused", http.StatusServiceUnavailable)
		return
	}
	if !entry.Running {
		waker, canWake := m.rooms.(roomWaker)
		if !m.wakeOnDemand || !canWake {
			http.Error(w, "managed room is stopped or paused", http.StatusServiceUnavailable)
			return
		}
		if !containerID.MatchString(entry.ID) {
			http.Error(w, "managed room has an invalid container ID", http.StatusBadGateway)
			return
		}
		if err := waker.WakeAndWaitCDP(r.Context(), entry.ID); err != nil {
			if errors.Is(err, types.ErrRoomPaused) {
				http.Error(w, "managed room is stopped or paused", http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "unable to wake managed room for CDP", http.StatusServiceUnavailable)
			return
		}
		entry, ok = m.lookupRoom(w, r, room)
		if !ok {
			return
		}
		if !entry.Running || entry.Paused {
			http.Error(w, "managed room is stopped or paused", http.StatusServiceUnavailable)
			return
		}
	}
	if !containerID.MatchString(entry.ID) {
		http.Error(w, "managed room has an invalid container ID", http.StatusBadGateway)
		return
	}
	upstreamPath := "/" + chi.URLParam(r, "*")
	if upstreamPath == "/json/new" {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, PUT")
			http.Error(w, "CDP /json/new requires GET or PUT", http.StatusMethodNotAllowed)
			return
		}
	} else if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "CDP discovery and WebSocket connections require GET", http.StatusMethodNotAllowed)
		return
	}
	upstream := &url.URL{
		Scheme: "http", Host: entry.ID + ":9223",
		Path: upstreamPath, RawQuery: r.URL.RawQuery,
	}
	if isDevToolsPath(upstreamPath) && websocket.IsWebSocketUpgrade(r) {
		upstream.Scheme = "ws"
		m.proxyWebSocket(w, r, room, record, session, upstream, identity)
		return
	}
	if upstreamPath != "/json" && !strings.HasPrefix(upstreamPath, "/json/") {
		http.Error(w, "CDP endpoint not found", http.StatusNotFound)
		return
	}
	base, err := m.roomURL(r, room)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.proxyDiscovery(w, r, upstream, base)
}

func isDevToolsPath(path string) bool {
	for _, prefix := range []string{"/devtools/browser/", "/devtools/page/"} {
		if strings.HasPrefix(path, prefix) && len(path) > len(prefix) {
			return true
		}
	}
	return false
}

func isJSONDiscoveryPath(path string) bool {
	switch path {
	case "/json", "/json/", "/json/list", "/json/version", "/json/protocol", "/json/new":
		return true
	default:
		return false
	}
}

func looksLikeHTML(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '<' {
		return true
	}
	lower := bytes.ToLower(trimmed)
	for _, marker := range [][]byte{
		[]byte("<!doctype"),
		[]byte("<html"),
		[]byte("<head"),
		[]byte("<body"),
		[]byte("<script"),
		[]byte("<form"),
	} {
		if bytes.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func decodeSingleJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return value, nil
}

func writePlainText(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (m *Manager) proxyDiscovery(w http.ResponseWriter, r *http.Request, upstream, public *url.URL) {
	request, err := http.NewRequestWithContext(r.Context(), r.Method, upstream.String(), nil)
	if err != nil {
		http.Error(w, "unable to build Chromium CDP request", http.StatusBadGateway)
		return
	}
	// Start from fresh headers: neither the temporary key nor native admin,
	// Neko, proxy or cookie credentials ever reach Chromium.
	request.Host = "127.0.0.1:9222"
	request.Header.Set("Accept", "application/json, text/plain;q=0.9")
	client := &http.Client{
		Transport: m.transport,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		http.Error(w, "Chromium CDP discovery is unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()

	if response.StatusCode >= 200 && response.StatusCode < 300 {
		body, err := io.ReadAll(io.LimitReader(response.Body, maxDiscoveryBodyBytes+1))
		if err != nil || len(body) > maxDiscoveryBodyBytes {
			http.Error(w, "Chromium CDP returned an unreadable response", http.StatusBadGateway)
			return
		}
		if isJSONDiscoveryPath(upstream.Path) {
			// JSON discovery endpoints must return valid JSON, never a login page, redirect, or HTML.
			discovery, err := decodeSingleJSON(body)
			if err != nil {
				http.Error(w, "Chromium CDP returned invalid discovery JSON", http.StatusBadGateway)
				return
			}
			if err := rewriteDebuggerURLs(discovery, public); err != nil {
				http.Error(w, "Chromium CDP returned an invalid debugger URL", http.StatusBadGateway)
				return
			}
			writeJSON(w, response.StatusCode, discovery)
			return
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			if discovery, err := decodeSingleJSON(body); err == nil {
				if err := rewriteDebuggerURLs(discovery, public); err != nil {
					http.Error(w, "Chromium CDP returned an invalid debugger URL", http.StatusBadGateway)
					return
				}
				writeJSON(w, response.StatusCode, discovery)
				return
			}
		}
		if len(body) > maxPlainTextBodyBytes || looksLikeHTML(body) {
			http.Error(w, "Chromium CDP returned an invalid response", http.StatusBadGateway)
			return
		}
		writePlainText(w, response.StatusCode, body)
		return
	}

	// Forward genuine Chromium CDP 4xx errors (e.g. 405 on GET /json/new, 404
	// on unknown target ID) when the body is safe plain text or JSON; convert
	// auth/redirect/HTML responses (never Chromium CDP) and 5xx into 502.
	if response.StatusCode >= 400 && response.StatusCode < 500 &&
		response.StatusCode != http.StatusUnauthorized &&
		response.StatusCode != http.StatusForbidden &&
		response.StatusCode != http.StatusProxyAuthRequired &&
		response.Header.Get("Location") == "" {
		body, err := io.ReadAll(io.LimitReader(response.Body, maxPlainTextBodyBytes+1))
		if err == nil && len(body) <= maxPlainTextBodyBytes && !looksLikeHTML(body) {
			if response.StatusCode == http.StatusMethodNotAllowed {
				if allow := strings.TrimSpace(response.Header.Get("Allow")); allow != "" {
					w.Header().Set("Allow", allow)
				} else if upstream.Path == "/json/new" {
					w.Header().Set("Allow", http.MethodPut)
				}
			}
			trimmed := bytes.TrimSpace(body)
			if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
				if parsed, err := decodeSingleJSON(body); err == nil {
					writeJSON(w, response.StatusCode, parsed)
					return
				}
			}
			writePlainText(w, response.StatusCode, body)
			return
		}
	}

	http.Error(w, fmt.Sprintf("Chromium CDP returned HTTP %d", response.StatusCode), http.StatusBadGateway)
}

func rewriteDebuggerURLs(value any, public *url.URL) error {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			switch key {
			case "webSocketDebuggerUrl":
				raw, ok := item.(string)
				if !ok {
					return errors.New("debugger URL is not a string")
				}
				external, err := rewriteWebSocketDebuggerURL(raw, public)
				if err != nil {
					return err
				}
				v[key] = external
			case "devtoolsFrontendUrl":
				raw, ok := item.(string)
				if !ok {
					return errors.New("devtoolsFrontendUrl is not a string")
				}
				rewritten, err := rewriteDevToolsFrontendURL(raw, public)
				if err != nil {
					return err
				}
				v[key] = rewritten
			default:
				if err := rewriteDebuggerURLs(item, public); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, item := range v {
			if err := rewriteDebuggerURLs(item, public); err != nil {
				return err
			}
		}
	}
	return nil
}

func rewriteWebSocketDebuggerURL(raw string, public *url.URL) (string, error) {
	upstream, err := url.Parse(raw)
	if err != nil || !isDevToolsPath(upstream.Path) {
		return "", errors.New("unsupported debugger path")
	}
	external := *public
	external.Scheme = "ws"
	if public.Scheme == "https" {
		external.Scheme = "wss"
	}
	external.Path += strings.TrimPrefix(upstream.Path, "/")
	external.RawQuery = upstream.RawQuery
	return external.String(), nil
}

func rewriteDevToolsFrontendURL(raw string, public *url.URL) (string, error) {
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("invalid devtoolsFrontendUrl")
	}
	if parsed.RawQuery == "" {
		return raw, nil
	}
	parts := strings.Split(parsed.RawQuery, "&")
	changed := false
	for i, part := range parts {
		k, val, hasEq := strings.Cut(part, "=")
		if !hasEq || (k != "ws" && k != "wss") {
			continue
		}
		unescaped, err := url.QueryUnescape(val)
		if err != nil {
			return "", errors.New("invalid devtoolsFrontendUrl ws parameter")
		}
		targetRaw := unescaped
		if !strings.Contains(targetRaw, "://") {
			targetRaw = "ws://" + targetRaw
		}
		upstream, err := url.Parse(targetRaw)
		if err != nil || !isDevToolsPath(upstream.Path) {
			return "", errors.New("unsupported devtoolsFrontendUrl debugger path")
		}
		extKey := "ws"
		if public.Scheme == "https" {
			extKey = "wss"
		}
		extTarget := public.Host + public.Path + strings.TrimPrefix(upstream.Path, "/")
		if upstream.RawQuery != "" {
			extTarget += "?" + upstream.RawQuery
		}
		parts[i] = extKey + "=" + extTarget
		changed = true
	}
	if !changed {
		return raw, nil
	}
	parsed.RawQuery = strings.Join(parts, "&")
	return parsed.String(), nil
}

func (m *Manager) proxyWebSocket(w http.ResponseWriter, r *http.Request, room string, record *keyRecord, session *session, upstreamURL *url.URL, identity AgentIdentity) {
	dialer := m.dialer
	dial := dialer.NetDialContext
	dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		// Gorilla's context only bounds the dial/deadline, not cancellation of
		// its subsequent HTTP upgrade read. Own the raw socket before that read.
		if !session.attachUpstream(conn) {
			return nil, errUnauthorized
		}
		return conn, nil
	}
	upstream, _, err := dialer.DialContext(session.ctx, upstreamURL.String(), http.Header{
		"Host": {"127.0.0.1:9222"},
	})
	if err != nil {
		if session.ctx.Err() != nil {
			http.Error(w, errUnauthorized.Error(), http.StatusUnauthorized)
		} else {
			http.Error(w, "Chromium CDP WebSocket is unavailable", http.StatusBadGateway)
		}
		return
	}
	upgrader := websocket.Upgrader{
		HandshakeTimeout: 5 * time.Second,
		// Authorization is exclusively an explicit Bearer header, never an
		// ambient browser cookie, so agents may use their own Origin.
		CheckOrigin: func(*http.Request) bool { return true },
		Error: func(w http.ResponseWriter, r *http.Request, status int, reason error) {
			if session.ctx.Err() != nil {
				status, reason = http.StatusUnauthorized, errUnauthorized
			}
			http.Error(w, reason.Error(), status)
		},
	}
	wsHeaders := http.Header{}
	setAgentIdentityHeaders(wsHeaders, identity)
	client, err := upgrader.Upgrade(&sessionResponseWriter{ResponseWriter: w, session: session}, r, wsHeaders)
	if err != nil {
		return
	}

	// Keep the handler alive for the SOCKET lifetime. A request context alone
	// does not own hijacked connections; registry teardown closes both ends.
	done := make(chan struct{})
	go func() {
		relayWebSocket(upstream, client, func() {
			m.registry.touch(record)
			if m.activity != nil {
				m.activity.Touch(room)
			}
		})
		session.close()
		close(done)
	}()
	relayWebSocket(client, upstream, nil)
	session.close()
	<-done
}

func relayWebSocket(destination, source *websocket.Conn, onMessage func()) {
	for {
		kind, reader, err := source.NextReader()
		if err != nil {
			return
		}
		writer, err := destination.NextWriter(kind)
		if err != nil {
			return
		}
		if _, err := io.Copy(writer, reader); err != nil {
			// Abort both sockets rather than flush a truncated CDP message.
			return
		}
		if err := writer.Close(); err != nil {
			return
		}
		if onMessage != nil {
			onMessage()
		}
	}
}
