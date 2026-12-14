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
	auth := newAdminAuth(config)
	var approvalAdapter approvalAdapterMounter
	if mounter, ok := agentHandler.(approvalAdapterMounter); ok {
		approvalAdapter = mounter
	}
	// Room/CDP dispatch must not receive owner cookies or cached form-mode
	// Basic credentials, even when the legacy manager prefix is root.
	proxyHandler = auth.withoutOwnerCredentials(proxyHandler)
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
				if auth.isAuthPath(r.URL.Path) || auth.isAPIPath(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/approval-adapter/") || (auth.prefix != "" && (r.URL.Path == auth.prefix || strings.HasPrefix(r.URL.Path, auth.root()))) {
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
				if auth.mode == "form" && (auth.isAPIPath(r.URL.Path) || auth.isAuthPath(r.URL.Path) ||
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

	cleanRoomPrefix := ""
	if roomConfig != nil && roomConfig.PathPrefix != "" {
		cleanRoomPrefix = strings.TrimSuffix(path.Join("/", path.Clean(roomConfig.PathPrefix)), "/")
	}
	tryRedirectRoomViewer := func(w http.ResponseWriter, r *http.Request) bool {
		if cleanRoomPrefix == "" || cleanRoomPrefix == "/rooms" {
			return false
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		roomName := chi.URLParam(r, "roomName")
		if !agent.IsValidRoomName(roomName) {
			return false
		}
		// Never forward arbitrary query parameters (e.g. ?wait); redirect cleanly
		// to the human room viewer path with Cache-Control: no-store.
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, cleanRoomPrefix+"/"+roomName+"/", http.StatusFound)
		return true
	}

	// Reserve only CDP and Device Approval endpoints: existing room UI/signaling
	// may also live under /rooms/. Keep the full wildcard for the Agent handler.
	router.HandleFunc("/rooms/{roomName}/*", func(w http.ResponseWriter, r *http.Request) {
		rest := chi.URLParam(r, "*")
		if rest == "json" || strings.HasPrefix(rest, "json/") || strings.HasPrefix(rest, "devtools/") ||
			rest == "agent/requests" || strings.HasPrefix(rest, "agent/requests/") ||
			rest == "agent/me" {
			agentHandler.ServeHTTP(w, r)
			return
		}
		if rest == "" && tryRedirectRoomViewer(w, r) {
			return
		}
		proxyHandler.ServeHTTP(w, r)
	})
	router.HandleFunc("/rooms/{roomName}", func(w http.ResponseWriter, r *http.Request) {
		if tryRedirectRoomViewer(w, r) {
			return
		}
		proxyHandler.ServeHTTP(w, r)
	})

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
