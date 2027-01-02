package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/aggregate"
	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/proxy"
	"github.com/m1k1o/neko-rooms/internal/types"
)

type ServerManagerCtx struct {
	logger    zerolog.Logger
	router    *chi.Mux
	server    *http.Server
	config    *config.Server
	auth      *adminAuth
	aggregate *aggregate.Gateway
}

type approvalAdapterMounter interface {
	MountApprovalAdapter(r chi.Router)
}

func New(ApiManager types.ApiManager, roomConfig *config.Room, config *config.Server, proxyHandler http.Handler, agentHandler http.Handler, aggregation ...*aggregate.Gateway) *ServerManagerCtx {
	logger := log.With().Str("module", "server").Logger()
	authCfg := *config
	if authCfg.Admin.SessionStorePath == "" && roomConfig != nil && roomConfig.StorageEnabled && roomConfig.StorageInternal != "" {
		authCfg.Admin.SessionStorePath = filepath.Join(roomConfig.StorageInternal, "admin-sessions.json")
	}
	auth := newAdminAuth(&authCfg)
	var approvalAdapter approvalAdapterMounter
	if mounter, ok := agentHandler.(approvalAdapterMounter); ok {
		approvalAdapter = mounter
	}
	// Record whether this request carries a valid Owner session BEFORE stripping
	// Owner credentials so on-demand room wake can auto-wake for authenticated
	// Owners without ever forwarding Owner cookies or Basic credentials upstream.
	markOwnerAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authenticated := false
			switch auth.mode {
			case "form", "oidc":
				authenticated = auth.sessionValid(r)
			case "basic":
				user, pass, ok := r.BasicAuth()
				authenticated = ok && auth.validCredentials(user, pass)
			}
			if authenticated {
				r = r.WithContext(proxy.WithOwnerAuthenticated(r.Context(), true))
			}
			next.ServeHTTP(w, r)
		})
	}
	// Room/CDP dispatch must not receive owner cookies or cached form-mode
	// Basic credentials, even when the legacy manager prefix is root.
	proxyHandler = markOwnerAuth(auth.withoutOwnerCredentials(proxyHandler))
	agentHandler = auth.withoutOwnerCredentials(agentHandler)

	router := chi.NewRouter()
	router.Use(middleware.RequestID) // Create a request ID for each request

	// get real users ip
	if config.Proxy {
		router.Use(middleware.RealIP)
	}

	// add http logger
	router.Use(middleware.RequestLogger(&logformatter{logger}))
	router.Use(middleware.Recoverer) // Recover from panics without crashing server

	cleanRoomPrefix := ""
	hasRoomPrefix := false
	if roomConfig != nil && roomConfig.PathPrefix != "" {
		hasRoomPrefix = true
		cleanRoomPrefix = strings.TrimSuffix(path.Join("/", path.Clean(roomConfig.PathPrefix)), "/")
	}
	isAgentSubpath := func(rest string) bool {
		return rest == "json" || strings.HasPrefix(rest, "json/") || strings.HasPrefix(rest, "devtools/") ||
			rest == "agent/requests" || strings.HasPrefix(rest, "agent/requests/") ||
			rest == "agent/me"
	}
	isAgentRequestPath := func(p string) bool {
		for _, prefix := range []string{cleanRoomPrefix, "/rooms"} {
			if prefix == "" && !hasRoomPrefix {
				continue
			}
			fullPrefix := prefix + "/"
			if !strings.HasPrefix(p, fullPrefix) {
				continue
			}
			rest := strings.TrimPrefix(p, fullPrefix)
			roomName, sub, ok := strings.Cut(rest, "/")
			if ok && agent.IsValidRoomName(roomName) && isAgentSubpath(sub) {
				return true
			}
		}
		return false
	}

	var viewerGateway *aggregate.Gateway
	if len(aggregation) != 0 {
		viewerGateway = aggregation[0]
	}
	if viewerGateway != nil {
		// Reserve owned viewer assets before the deprecated root static-file
		// management gate. Owner routes and their credential policy stay intact.
		router.Use(func(next http.Handler) http.Handler {
			viewer := viewerGateway.Middleware(next)
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if auth.isAuthPath(r.URL.Path) || auth.isAPIPath(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/.neko/") || strings.HasPrefix(r.URL.Path, "/approval-adapter/") || isAgentRequestPath(r.URL.Path) || (auth.prefix != "" && (r.URL.Path == auth.prefix || strings.HasPrefix(r.URL.Path, auth.root()))) {
					next.ServeHTTP(w, r)
					return
				}
				viewer.ServeHTTP(w, r)
			})
		})
	}

	// Basic CORS
	if config.CORS {
		// for more ideas, see: https://developer.github.com/v3/#cross-origin-resource-sharing
		router.Use(cors.Handler(cors.Options{
			AllowOriginFunc: func(r *http.Request, origin string) bool {
				if (auth.mode == "form" || auth.mode == "oidc") && (auth.isAPIPath(r.URL.Path) || auth.isAuthPath(r.URL.Path) ||
					(auth.prefix != "" && (r.URL.Path == auth.prefix || strings.HasPrefix(r.URL.Path, auth.root())))) {
					return auth.sameOrigin(r, origin, false)
				}
				return true
			},
			AllowedMethods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
			AllowedHeaders: []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token"},
			ExposedHeaders: []string{
				"X-Agent-Identity-Kind",
				"X-Agent-Id",
				"X-Agent-Scope",
				"X-Agent-Label",
				"X-Agent-Edit-Url",
				"X-Agent-Notice",
				"X-Neko-Agent-Identity-Kind",
				"X-Neko-Agent-Id",
				"X-Neko-Agent-Room",
				"X-Neko-Agent-Label",
				"X-Neko-Agent-Edit-Url",
				"X-Neko-Agent-Notice",
			},
			AllowCredentials: true,
			MaxAge:           300, // Maximum value not ignored by any of major browsers
		}))
	}

	//
	// admin page
	//

	protected := auth.protect

	// DEPRECATED: admin should not be served from the same path as rooms
	if auth.prefix == "" {
		// cache static file paths
		staticFiles := map[string]struct{}{}
		if config.Admin.Static != "" {
			filepath.Walk(config.Admin.Static,
				func(p string, info os.FileInfo, err error) error {
					if err != nil {
						return err
					}
					staticFiles[path.Clean(p)] = struct{}{}
					return nil
				})
		}

		// serve static files
		router.Use(func(next http.Handler) http.Handler {
			// if static files are disabled
			if config.Admin.Static == "" {
				return next
			}

			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Authentication endpoints remain public even if a static file
				// happens to share their name under the deprecated root prefix.
				if auth.isAuthPath(r.URL.Path) {
					next.ServeHTTP(w, r)
					return
				}
				filePath := path.Join(config.Admin.Static, r.URL.Path)

				// check if file exists to serve it
				if _, ok := staticFiles[filePath]; ok {
					// serve protected assets
					protected(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						http.ServeFile(w, r, filePath)
					})).ServeHTTP(w, r)
					return
				}

				next.ServeHTTP(w, r)
			})
		})
	}

	// Serve reversible Neko room UX helper assets (no secrets, outside Owner auth).
	mountRoomUXAssets(router, auth.withoutOwnerCredentials)

	// Register public auth endpoints before the protected UI catch-all.
	auth.mount(router)
	if auth.prefix == "" {
		// serve protected API
		router.With(protected).Route("/api", ApiManager.Mount)
	} else {
		router.With(protected).Get(auth.prefix, func(w http.ResponseWriter, r *http.Request) {
			target := auth.root()
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
		})
		router.With(protected).Route(auth.root(), func(r chi.Router) {
			// serve protected API
			r.Route("/api", ApiManager.Mount)

			// serve static files
			r.Get("/*", func(w http.ResponseWriter, r *http.Request) {
				filePath := chi.URLParam(r, "*")
				if filePath == "" {
					filePath = "index.html"
				}
				filePath = filepath.Clean(filePath)
				filePath = filepath.Join(config.Admin.Static, filePath)
				if _, err := os.Stat(filePath); err == nil {
					http.ServeFile(w, r, filePath)
				} else if errors.Is(err, fs.ErrNotExist) {
					http.NotFound(w, r)
				} else {
					http.Error(w, err.Error(), http.StatusInternalServerError)
				}
			})
		})
	}

	// mount pprof endpoint
	if config.PProf {
		router.Mount("/debug", middleware.Profiler())
		logger.Info().Msgf("with pprof endpoint")
	}

	// mount metrics prometheus endpoint
	if config.Metrics {
		router.Mount("/metrics", promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{}))
		logger.Info().Msgf("with metrics endpoint")
	}

	// Mount Approval Adapter Protocol v1 endpoints outside Owner auth (HMAC-signed
	// or fail-closed 404 when unconfigured), stripped of owner credentials.
	if approvalAdapter != nil {
		router.Route("/approval-adapter/v1", func(r chi.Router) {
			r.Use(auth.withoutOwnerCredentials)
			approvalAdapter.MountApprovalAdapter(r)
		})
	}

	// Unify Agent Device Approval and CDP routes under the canonical human room
	// prefix (<RoomPathPrefix>/<room>/). When RoomPathPrefix is distinct from
	// /rooms, keep silent legacy routing ONLY for /rooms/<room>/(agent|json|devtools)...
	// and return clean 404 Not Found for all other /rooms paths (no 302 redirect
	// and no misleading "Room not found!" wait HTML).
	if cleanRoomPrefix != "" && cleanRoomPrefix != "/rooms" {
		router.HandleFunc(cleanRoomPrefix+"/{roomName}/*", func(w http.ResponseWriter, r *http.Request) {
			if isAgentSubpath(chi.URLParam(r, "*")) {
				agentHandler.ServeHTTP(w, r)
				return
			}
			proxyHandler.ServeHTTP(w, r)
		})
		router.HandleFunc("/rooms/{roomName}/*", func(w http.ResponseWriter, r *http.Request) {
			if isAgentSubpath(chi.URLParam(r, "*")) {
				agentHandler.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		})
		router.HandleFunc("/rooms/{roomName}", http.NotFound)
		router.HandleFunc("/rooms/", http.NotFound)
		router.HandleFunc("/rooms", http.NotFound)
	} else {
		// Reserve only CDP and Device Approval endpoints: existing room UI/signaling
		// may also live under /rooms/ or directly at /<room>/.
		router.HandleFunc("/rooms/{roomName}/*", func(w http.ResponseWriter, r *http.Request) {
			if isAgentSubpath(chi.URLParam(r, "*")) {
				agentHandler.ServeHTTP(w, r)
				return
			}
			proxyHandler.ServeHTTP(w, r)
		})
		router.Handle("/rooms/{roomName}", proxyHandler)
		if hasRoomPrefix && cleanRoomPrefix == "" {
			router.HandleFunc("/{roomName}/*", func(w http.ResponseWriter, r *http.Request) {
				if agent.IsValidRoomName(chi.URLParam(r, "roomName")) && isAgentSubpath(chi.URLParam(r, "*")) {
					agentHandler.ServeHTTP(w, r)
					return
				}
				proxyHandler.ServeHTTP(w, r)
			})
		}
	}

	// handle all remaining paths with proxy
	router.Handle("/*", proxyHandler)

	return &ServerManagerCtx{
		logger: logger,
		router: router,
		server: &http.Server{
			Addr:    config.Bind,
			Handler: router,
		},
		config:    config,
		auth:      auth,
		aggregate: viewerGateway,
	}
}

func (s *ServerManagerCtx) Start() {
	if s.config.Cert != "" && s.config.Key != "" {
		go func() {
			if err := s.server.ListenAndServeTLS(s.config.Cert, s.config.Key); err != http.ErrServerClosed {
				s.logger.Panic().Err(err).Msg("unable to start https server")
			}
		}()
		s.logger.Info().Msgf("https listening on %s", s.server.Addr)
	} else {
		go func() {
			if err := s.server.ListenAndServe(); err != http.ErrServerClosed {
				s.logger.Panic().Err(err).Msg("unable to start http server")
			}
		}()
		s.logger.Info().Msgf("http listening on %s", s.server.Addr)
	}
}

func (s *ServerManagerCtx) Shutdown() error {
	if s.aggregate != nil {
		s.aggregate.Shutdown()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	return s.server.Shutdown(ctx)
}
