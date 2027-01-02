package proxy

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/m1k1o/neko-rooms/internal/room"
	"github.com/m1k1o/neko-rooms/internal/types"
	"github.com/m1k1o/neko-rooms/pkg/prefix"
)

type ownerAuthContextKey struct{}

// WithOwnerAuthenticated records whether the incoming request carried a valid
// Owner session before Owner credentials were stripped from headers/cookies.
func WithOwnerAuthenticated(ctx context.Context, authenticated bool) context.Context {
	return context.WithValue(ctx, ownerAuthContextKey{}, authenticated)
}

// IsOwnerAuthenticated reports whether WithOwnerAuthenticated(ctx, true) was set.
func IsOwnerAuthenticated(ctx context.Context) bool {
	v, _ := ctx.Value(ownerAuthContextKey{}).(bool)
	return v
}

// RoomWaker abstracts on-demand asynchronous room wake for the proxy lobby.
type RoomWaker interface {
	WakeAsync(id string)
	IsWaking(id string) bool
}

type Options struct {
	WaitEnabled        bool
	WakeOnDemand       bool
	TrustProxy         bool
	OwnerAuthStatusURL string
	Activity           types.ActivityRecorder
	Waker              RoomWaker
}

type entry struct {
	id       string
	roomName string
	running  bool
	ready    bool
	paused   bool
	handler  http.Handler
}

type wait struct {
	subs   int
	signal chan struct{}
}

type ProxyManagerCtx struct {
	logger zerolog.Logger
	mu     sync.RWMutex
	ctx    context.Context
	cancel func()

	waitMu             sync.RWMutex
	waitChans          map[string]*wait
	waitEnabled        bool
	wakeOnDemand       bool
	trustProxy         bool
	ownerAuthStatusURL string

	rooms    *room.RoomManagerCtx
	waker    RoomWaker
	activity types.ActivityRecorder
	handlers prefix.Tree[*entry]
}

func New(rooms *room.RoomManagerCtx, waitEnabled bool) *ProxyManagerCtx {
	return NewWithOptions(rooms, Options{WaitEnabled: waitEnabled})
}

func NewWithOptions(rooms *room.RoomManagerCtx, opts Options) *ProxyManagerCtx {
	waker := opts.Waker
	if waker == nil && rooms != nil {
		waker = rooms
	}
	activity := opts.Activity
	if activity == nil && rooms != nil {
		activity = rooms.Activity()
	}
	return &ProxyManagerCtx{
		logger:    log.With().Str("module", "proxy").Logger(),
		waitChans: map[string]*wait{},

		rooms:              rooms,
		waker:              waker,
		activity:           activity,
		waitEnabled:        opts.WaitEnabled,
		wakeOnDemand:       opts.WakeOnDemand,
		trustProxy:         opts.TrustProxy,
		ownerAuthStatusURL: opts.OwnerAuthStatusURL,
		handlers:           prefix.NewTree[*entry](),
	}
}

func (p *ProxyManagerCtx) Start() {
	p.ctx, p.cancel = context.WithCancel(context.Background())

	go func() {
		err := p.Refresh()
		if err != nil {
			p.logger.Err(err).Msg("unable to refresh containers")
		}

		msgs, errs := p.rooms.Events(p.ctx)

		for {
			select {
			case err, ok := <-errs:
				if !ok {
					return
				}

				p.logger.Err(err).Msg("room event error")
			case msg, ok := <-msgs:
				enabled, pPath, port, ok := p.parseLabels(msg.ContainerLabels)
				if !ok {
					break
				}

				host := msg.ID + ":" + port

				p.logger.Info().
					Str("action", string(msg.Action)).
					Str("path", pPath).
					Str("host", host).
					Msg("got room event")

				// terminate waiting for room ready event
				if p.waitEnabled && msg.Action == types.RoomEventReady {
					p.waitMu.Lock()
					ch, ok := p.waitChans[pPath]
					if ok {
						close(ch.signal)
						delete(p.waitChans, pPath)
					}
					p.waitMu.Unlock()
				}

				roomName := msg.ContainerLabels["m1k1o.neko_rooms.name"]
				if roomName == "" {
					roomName = path.Base(pPath)
				}

				p.mu.Lock()
				switch msg.Action {
				case types.RoomEventCreated:
					p.handlers.Insert(pPath, &entry{
						id:       msg.ID,
						roomName: roomName,
						running:  false,
					})
				case types.RoomEventStarted:
					p.handlers.Insert(pPath, &entry{
						id:       msg.ID,
						roomName: roomName,
						running:  true,
						ready:    false,
					})
				case types.RoomEventReady:
					e := &entry{
						id:       msg.ID,
						roomName: roomName,
						running:  true,
						ready:    true,
					}

					// if proxying is disabled
					if enabled {
						e.handler = p.newProxyHandler(pPath, host)
					}

					p.handlers.Insert(pPath, e)
				case types.RoomEventStopped:
					p.handlers.Insert(pPath, &entry{
						id:       msg.ID,
						roomName: roomName,
						running:  false,
					})
				case types.RoomEventPaused:
					p.handlers.Insert(pPath, &entry{
						id:       msg.ID,
						roomName: roomName,
						running:  false,
						paused:   true,
					})
				case types.RoomEventDestroyed:
					p.handlers.Remove(pPath)
				}
				p.mu.Unlock()
			}
		}
	}()
}

func (p *ProxyManagerCtx) Shutdown() error {
	p.cancel()
	return p.ctx.Err()
}

func (p *ProxyManagerCtx) Refresh() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	rooms, err := p.rooms.List(p.ctx, nil)
	if err != nil {
		return err
	}

	p.handlers = prefix.NewTree[*entry]()

	for _, room := range rooms {
		enabled, path, port, ok := p.parseLabels(room.ContainerLabels)
		if !ok {
			continue
		}

		host := room.ID + ":" + port

		entry := &entry{
			id:       room.ID,
			roomName: room.Name,
			running:  room.Running,
			ready:    room.IsReady,
			paused:   room.Paused,
		}

		// if proxying is enabled and room is ready
		if enabled && room.IsReady {
			entry.handler = p.newProxyHandler(path, host)
		}

		p.handlers.Insert(path, entry)
	}

	return nil
}

func (p *ProxyManagerCtx) parseLabels(labels map[string]string) (enabled bool, path string, port string, ok bool) {
	var enabledStr string
	enabledStr, ok = labels["m1k1o.neko_rooms.proxy.enabled"]
	if !ok {
		return
	}

	enabledBool, err := strconv.ParseBool(enabledStr)
	enabled = enabledBool && err == nil

	path, ok = labels["m1k1o.neko_rooms.proxy.path"]
	if !ok {
		return
	}

	port, ok = labels["m1k1o.neko_rooms.proxy.port"]
	return
}

func (p *ProxyManagerCtx) newProxyHandler(prefix, host string) http.Handler {
	handler := httputil.NewSingleHostReverseProxy(&url.URL{
		Scheme: "http",
		Host:   host,
	})
	handler.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		p.logger.Err(err).Str("prefix", prefix).Msg("proxy error")
		http.Error(w, "unable to connect to room", http.StatusBadGateway)
	}
	return http.StripPrefix(prefix, handler)
}

func (p *ProxyManagerCtx) waitForPath(w http.ResponseWriter, r *http.Request, path string) {
	p.logger.Debug().Str("path", path).Msg("adding new wait handler")

	p.waitMu.Lock()
	ch, ok := p.waitChans[path]
	if !ok {
		ch = &wait{
			subs:   1,
			signal: make(chan struct{}),
		}
		p.waitChans[path] = ch
	} else {
		p.waitChans[path].subs += 1
	}
	p.waitMu.Unlock()

	select {
	case <-ch.signal:
		w.Write([]byte("ready"))
	case <-r.Context().Done():
		http.Error(w, r.Context().Err().Error(), http.StatusRequestTimeout)

		p.waitMu.Lock()
		ch.subs -= 1
		if ch.subs <= 0 {
			delete(p.waitChans, path)
		}
		p.waitMu.Unlock()
		p.logger.Debug().Str("path", path).Msg("wait handler removed")
	case <-p.ctx.Done():
		w.Write([]byte("shutdown"))
	}
}

func proxyRequestOrigin(r *http.Request, trustProxy bool) *url.URL {
	origin := &url.URL{Scheme: "http", Host: r.Host}
	if r.TLS != nil {
		origin.Scheme = "https"
	}
	if trustProxy {
		if proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); proto == "https" {
			origin.Scheme = "https"
		}
		if host := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); host != "" {
			origin.Host = host
		}
	}
	return origin
}

func proxyOriginPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func proxySameOrigin(r *http.Request, value string, referer bool, trustProxy bool) bool {
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if !referer && (u.Path != "" || u.RawQuery != "" || u.ForceQuery) {
		return false
	}
	want := proxyRequestOrigin(r, trustProxy)
	return u.Scheme == want.Scheme && strings.EqualFold(u.Hostname(), want.Hostname()) && proxyOriginPort(u) == proxyOriginPort(want)
}

func checkSameOriginWake(w http.ResponseWriter, r *http.Request, trustProxy bool) bool {
	origins := r.Header.Values("Origin")
	valid := false
	if len(origins) != 0 {
		valid = len(origins) == 1 && proxySameOrigin(r, origins[0], false, trustProxy)
	} else if referers := r.Header.Values("Referer"); len(referers) == 1 {
		valid = proxySameOrigin(r, referers[0], true, trustProxy)
	}
	if !valid {
		http.Error(w, "same-origin Origin or Referer required", http.StatusForbidden)
	}
	return valid
}

func (p *ProxyManagerCtx) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cleanPath := path.Clean(r.URL.Path)

	// get proxy by room name
	p.mu.RLock()
	proxy, prefix, ok := p.handlers.Match(cleanPath)
	p.mu.RUnlock()

	// Explicit same-origin POST ?wake=1 trigger for sleeping rooms.
	if p.wakeOnDemand && ok && cleanPath == prefix && r.Method == http.MethodPost && r.URL.Query().Has("wake") {
		if !checkSameOriginWake(w, r, p.trustProxy) {
			return
		}
		if proxy.paused {
			RoomPaused(w, r, p.waitEnabled)
			return
		}
		if proxy.running && proxy.ready {
			http.Redirect(w, r, prefix+"/", http.StatusSeeOther)
			return
		}
		if p.waker != nil {
			p.waker.WakeAsync(proxy.id)
		}
		http.Redirect(w, r, prefix+"/?waking=1", http.StatusSeeOther)
		return
	}

	// if room is not ready
	if !ok || !proxy.running || !proxy.ready {
		// blocking until room is ready
		if r.URL.Query().Has("wait") && p.waitEnabled {
			waitKey := cleanPath
			if ok {
				waitKey = prefix
			}
			p.waitForPath(w, r, waitKey)
			return
		}

		if !ok {
			RoomNotFound(w, r, p.waitEnabled)
		} else if proxy.paused {
			RoomPaused(w, r, p.waitEnabled)
		} else if !proxy.running {
			if p.wakeOnDemand {
				isSafeGet := r.Method == http.MethodGet || r.Method == http.MethodHead
				if isSafeGet && IsOwnerAuthenticated(r.Context()) {
					if p.waker != nil {
						p.waker.WakeAsync(proxy.id)
					}
					RoomWaking(w, r, p.waitEnabled)
				} else if isSafeGet && r.URL.Query().Get("waking") == "1" && p.waker != nil && p.waker.IsWaking(proxy.id) {
					RoomWaking(w, r, p.waitEnabled)
				} else {
					RoomSleeping(w, r, p.ownerAuthStatusURL)
				}
			} else {
				RoomNotRunning(w, r, p.waitEnabled)
			}
		} else {
			if p.wakeOnDemand && r.URL.Query().Get("waking") == "1" {
				RoomWaking(w, r, p.waitEnabled)
			} else {
				RoomNotReady(w, r, p.waitEnabled)
			}
		}
		return
	}

	// Fast-path ?wait probe if room became ready before wait request arrived.
	if r.URL.Query().Has("wait") && p.waitEnabled && cleanPath == prefix {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ready"))
		return
	}

	// Strip transient ?waking=1 query once the room is ready.
	if cleanPath == prefix && r.Method == http.MethodGet && r.URL.Query().Has("waking") {
		q := r.URL.Query()
		q.Del("waking")
		target := prefix + "/"
		if encoded := q.Encode(); encoded != "" {
			target += "?" + encoded
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}

	// redirect to room ending with /
	if cleanPath == prefix && !strings.HasSuffix(r.URL.Path, "/") {
		r.URL.Path = cleanPath + "/"
		http.Redirect(w, r, r.URL.String(), http.StatusTemporaryRedirect)
		return
	}

	// if not proxying, just return room ready
	if proxy.handler == nil {
		RoomReady(w, r)
		return
	}

	if p.activity != nil && proxy.roomName != "" {
		p.activity.Touch(proxy.roomName)
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			p.activity.BeginHumanSession(proxy.roomName)
			defer p.activity.EndHumanSession(proxy.roomName)
		}
	}

	// handle by proxy
	proxy.handler.ServeHTTP(w, r)
}
