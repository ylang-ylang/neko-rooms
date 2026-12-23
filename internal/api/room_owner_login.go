package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/m1k1o/neko-rooms/internal/types"
)

const (
	ownerLoginUsername    = "admin"
	ownerLoginDefaultPort = "8080"
	ownerLoginMaxBody     = 64 << 10
)

var validContainerHostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// SetRoomLoginEndpoint overrides how roomOwnerLogin builds the upstream room
// login URL and HTTP client. Intended for tests.
func (manager *ApiManagerCtx) SetRoomLoginEndpoint(client *http.Client, fn func(entry *types.RoomEntry) (string, error)) {
	if client != nil {
		manager.httpClient = client
	}
	manager.roomLoginURL = fn
}

func defaultRoomLoginURL(entry *types.RoomEntry) (string, error) {
	if entry == nil || !validContainerHostRe.MatchString(entry.ID) {
		return "", errors.New("room has invalid internal container ID")
	}
	port := ownerLoginDefaultPort
	if p := strings.TrimSpace(entry.ContainerLabels["m1k1o.neko_rooms.proxy.port"]); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("room has invalid internal proxy port")
		}
		port = strconv.Itoa(n)
	}
	return fmt.Sprintf("http://%s:%s/api/login", entry.ID, port), nil
}

// roomOwnerLogin exchanges the authenticated Owner session for a room-scoped
// Neko admin session token by performing a server-side POST /api/login against
// the room container's internal HTTP endpoint. AdminPass is never returned or logged.
func (manager *ApiManagerCtx) roomOwnerLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	roomParam := strings.TrimSpace(chi.URLParam(r, "roomId"))
	if roomParam == "" {
		http.Error(w, "room identifier is required", http.StatusBadRequest)
		return
	}

	entry, err := manager.rooms.GetEntryByName(r.Context(), roomParam)
	if errors.Is(err, types.ErrRoomNotFound) && len(roomParam) >= 12 {
		entry, err = manager.rooms.GetEntry(r.Context(), roomParam)
	}
	if err != nil {
		if errors.Is(err, types.ErrRoomNotFound) {
			http.Error(w, "room not found", http.StatusNotFound)
		} else {
			manager.logger.Error().Err(err).Str("room", roomParam).Msg("owner-login: failed to resolve room")
			http.Error(w, "unable to resolve room", http.StatusInternalServerError)
		}
		return
	}
	if !entry.Running || entry.Paused {
		http.Error(w, "room is not running", http.StatusServiceUnavailable)
		return
	}

	settings, err := manager.rooms.GetSettings(r.Context(), entry.ID)
	if err != nil {
		if errors.Is(err, types.ErrRoomNotFound) {
			http.Error(w, "room not found", http.StatusNotFound)
		} else {
			manager.logger.Error().Err(err).Str("room", entry.Name).Msg("owner-login: failed to read room settings")
			http.Error(w, "unable to read room settings", http.StatusInternalServerError)
		}
		return
	}
	if settings == nil || settings.AdminPass == "" {
		http.Error(w, "room admin password is not configured", http.StatusBadGateway)
		return
	}

	urlBuilder := manager.roomLoginURL
	if urlBuilder == nil {
		urlBuilder = defaultRoomLoginURL
	}
	loginURL, err := urlBuilder(entry)
	if err != nil {
		manager.logger.Error().Err(err).Str("room", entry.Name).Msg("owner-login: invalid room endpoint")
		http.Error(w, "room endpoint unavailable", http.StatusBadGateway)
		return
	}

	payload, err := json.Marshal(struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{
		Username: ownerLoginUsername,
		Password: settings.AdminPass,
	})
	if err != nil {
		http.Error(w, "unable to encode room login request", http.StatusInternalServerError)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, loginURL, bytes.NewReader(payload))
	if err != nil {
		http.Error(w, "unable to create room login request", http.StatusBadGateway)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	client := manager.httpClient
	if client == nil {
		client = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		manager.logger.Warn().Err(err).Str("room", entry.Name).Msg("owner-login: upstream room login request failed")
		http.Error(w, "room login endpoint unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, ownerLoginMaxBody+1))
	if err != nil || len(body) > ownerLoginMaxBody {
		manager.logger.Warn().Str("room", entry.Name).Int("status", resp.StatusCode).Msg("owner-login: unreadable upstream response")
		http.Error(w, "invalid room login response", http.StatusBadGateway)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		manager.logger.Warn().Str("room", entry.Name).Int("status", resp.StatusCode).Msg("owner-login: upstream room login rejected")
		http.Error(w, "room login failed", http.StatusBadGateway)
		return
	}

	var upstream struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &upstream); err != nil || strings.TrimSpace(upstream.Token) == "" {
		manager.logger.Warn().Str("room", entry.Name).Msg("owner-login: upstream response missing session token")
		http.Error(w, "room login did not return a session token", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Token    string `json:"token"`
		Username string `json:"username"`
	}{
		Token:    upstream.Token,
		Username: ownerLoginUsername,
	})
}
