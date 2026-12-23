package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/types"
)

type ApiManagerCtx struct {
	logger       zerolog.Logger
	rooms        types.RoomManager
	pull         types.PullManager
	agent        *agent.Manager
	httpClient   *http.Client
	roomLoginURL func(entry *types.RoomEntry) (string, error)
}

func New(rooms types.RoomManager, pull types.PullManager, agent *agent.Manager) *ApiManagerCtx {
	return &ApiManagerCtx{
		logger: log.With().Str("module", "api").Logger(),
		rooms:  rooms,
		pull:   pull,
		agent:  agent,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (manager *ApiManagerCtx) Mount(r chi.Router) {
	manager.agent.Mount(r)

	//
	// config
	//

	r.Get("/config/rooms", manager.configRooms)

	//
	// pull
	//

	r.Route("/pull", func(r chi.Router) {
		r.Get("/", manager.pullStatus)
		r.Get("/sse", manager.pullStatusSSE)
		r.Post("/", manager.pullStart)
		r.Delete("/", manager.pullStop)
	})

	//
	// rooms
	//

	r.Get("/profiles", manager.profilesList)
	r.Post("/profiles", manager.profileCreate)
	r.Delete("/profiles/{profileId}", manager.profileDelete)

	r.Get("/rooms", manager.roomsList)
	r.Post("/rooms", manager.roomCreate)

	r.Route("/rooms/{roomId}", func(r chi.Router) {
		r.Get("/", manager.roomGetEntry)
		r.Get("/by-name", manager.roomGetEntryByName)

		r.Get("/settings", manager.roomGetSettings)
		r.Get("/stats", manager.roomGetStats)

		r.Delete("/", manager.roomGenericAction(manager.rooms.Remove))
		r.Post("/start", manager.roomGenericAction(manager.rooms.Start))
		r.Post("/stop", manager.roomGenericAction(manager.rooms.Stop))
		r.Post("/restart", manager.roomGenericAction(manager.rooms.Restart))
		r.Post("/pause", manager.roomGenericAction(manager.rooms.Pause))
		r.Post("/recreate", manager.roomRecreate)
		r.Post("/clone", manager.roomClone)
		r.Post("/owner-login", manager.roomOwnerLogin)
	})

	r.Get("/docker-compose.yaml", manager.dockerCompose)

	//
	// events
	//

	r.Get("/events", manager.events)
}
