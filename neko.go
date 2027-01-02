package neko_rooms

import (
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/docker/docker/client"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"

	"github.com/m1k1o/neko-rooms/internal/agent"
	"github.com/m1k1o/neko-rooms/internal/aggregate"
	"github.com/m1k1o/neko-rooms/internal/api"
	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/proxy"
	"github.com/m1k1o/neko-rooms/internal/pull"
	"github.com/m1k1o/neko-rooms/internal/room"
	"github.com/m1k1o/neko-rooms/internal/server"
)

const Header = `&34
               __                                              
   ____  ___  / /______        _________  ____  ____ ___  _____
  / __ \/ _ \/ //_/ __ \      / ___/ __ \/ __ \/ __ '__ \/ ___/
 / / / /  __/ ,< / /_/ /_____/ /  / /_/ / /_/ / / / / / (__  ) 
/_/ /_/\___/_/|_|\____/_____/_/   \____/\____/_/ /_/ /_/____/  
                                                               
&1&37                    by m1k1o                   &33%s v%s&0
`

var (
	//
	buildDate = "dev"
	//
	gitCommit = "dev"
	//
	gitBranch = "dev"

	// Major version when you make incompatible API changes,
	major = "1"
	// Minor version when you add functionality in a backwards-compatible manner, and
	minor = "0"
	// Patch version when you make backwards-compatible bug fixes.
	patch = "0"
)

var Service *MainCtx

func init() {
	Service = &MainCtx{
		Version: &Version{
			Major:     major,
			Minor:     minor,
			Patch:     patch,
			GitCommit: gitCommit,
			GitBranch: gitBranch,
			BuildDate: buildDate,
			GoVersion: runtime.Version(),
			Compiler:  runtime.Compiler,
			Platform:  fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		},
		Configs: &Configs{
			Root:   &config.Root{},
			Server: &config.Server{},
			Room:   &config.Room{},
		},
	}
}

type Version struct {
	Major     string
	Minor     string
	Patch     string
	GitCommit string
	GitBranch string
	BuildDate string
	GoVersion string
	Compiler  string
	Platform  string
}

func (i *Version) String() string {
	return fmt.Sprintf("%s.%s.%s %s", i.Major, i.Minor, i.Patch, i.GitCommit)
}

func (i *Version) Details() string {
	return fmt.Sprintf(
		"%s\n%s\n%s\n%s\n%s\n%s\n%s\n",
		fmt.Sprintf("Version %s.%s.%s", i.Major, i.Minor, i.Patch),
		fmt.Sprintf("GitCommit %s", i.GitCommit),
		fmt.Sprintf("GitBranch %s", i.GitBranch),
		fmt.Sprintf("BuildDate %s", i.BuildDate),
		fmt.Sprintf("GoVersion %s", i.GoVersion),
		fmt.Sprintf("Compiler %s", i.Compiler),
		fmt.Sprintf("Platform %s", i.Platform),
	)
}

type Configs struct {
	Root   *config.Root
	Server *config.Server
	Room   *config.Room
}

type MainCtx struct {
	Version *Version
	Configs *Configs

	logger           zerolog.Logger
	roomManager      *room.RoomManagerCtx
	pullManager      *pull.PullManagerCtx
	apiManager       *api.ApiManagerCtx
	agentManager     *agent.Manager
	aggregateManager *aggregate.Gateway
	proxyManager     *proxy.ProxyManagerCtx
	serverManager    *server.ServerManagerCtx
}

func (main *MainCtx) Preflight() {
	main.logger = log.With().Str("service", "neko_rooms").Logger()
}

func (main *MainCtx) Start() {
	client, err := client.NewClientWithOpts(
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		main.logger.Panic().Err(err).Msg("unable to connect to docker client")
	} else {
		main.logger.Info().
			Str("version", client.ClientVersion()).
			Msg("successfully connected to docker client (API negotiation enabled)")
	}

	main.roomManager = room.New(
		client,
		main.Configs.Room,
	)
	main.roomManager.EventsLoopStart()

	main.pullManager = pull.New(
		client,
		main.Configs.Room.NekoImages,
	)

	keyStorePath := ""
	if main.Configs.Room.StorageEnabled && main.Configs.Room.StorageInternal != "" {
		keyStorePath = filepath.Join(main.Configs.Room.StorageInternal, "agent-keys.json")
	}
	main.agentManager, err = agent.NewWithOptions(main.roomManager, agent.Options{
		PublicURL:            main.Configs.Server.AgentPublicURL,
		AdminPathPrefix:      main.Configs.Server.Admin.PathPrefix,
		RoomPathPrefix:       main.Configs.Room.PathPrefix,
		KeyStorePath:         keyStorePath,
		ApprovalHubURL:       main.Configs.Server.ApprovalHub.URL,
		ApprovalHubServiceID: main.Configs.Server.ApprovalHub.ServiceID,
		ApprovalHubSecret:    main.Configs.Server.ApprovalHub.Secret,
		WakeOnDemand:         main.Configs.Room.WakeOnDemand,
		Activity:             main.roomManager.Activity(),
	})
	if err != nil {
		main.logger.Panic().Err(err).Msg("invalid Agent CDP configuration")
	}
	if keyStorePath != "" {
		main.logger.Info().
			Str("path", keyStorePath).
			Int("loaded_keys", main.agentManager.ActiveKeyCount()).
			Msg("persistent agent key store enabled")
	} else {
		main.logger.Warn().Msg("persistent agent key store disabled (storage unavailable); approved keys will stay in memory only")
	}
	if main.agentManager.ApprovalAdapterEnabled() {
		main.logger.Info().
			Str("hub_url", main.Configs.Server.ApprovalHub.URL).
			Str("service_id", main.Configs.Server.ApprovalHub.ServiceID).
			Msg("approval adapter v1 enabled")
	} else {
		main.logger.Info().Msg("approval adapter v1 disabled (hub url or secret not configured)")
	}

	main.apiManager = api.New(
		main.roomManager,
		main.pullManager,
		main.agentManager,
	)

	ownerAuthStatusURL := ""
	if mode, err := main.Configs.Server.Admin.AuthenticationMode(); err == nil && mode != "none" {
		adminPrefix := strings.TrimSuffix(path.Join("/", main.Configs.Server.Admin.PathPrefix), "/")
		ownerAuthStatusURL = adminPrefix + "/auth/status"
	}
	main.proxyManager = proxy.NewWithOptions(
		main.roomManager,
		proxy.Options{
			WaitEnabled:        main.Configs.Room.WaitEnabled,
			WakeOnDemand:       main.Configs.Room.WakeOnDemand,
			TrustProxy:         main.Configs.Server.Proxy,
			OwnerAuthStatusURL: ownerAuthStatusURL,
			Activity:           main.roomManager.Activity(),
		},
	)
	main.proxyManager.Start()

	main.aggregateManager = server.NewAggregation(main.roomManager, main.Configs.Room, main.Configs.Server, aggregate.PionFactory{})
	main.aggregateManager.WatchRooms(main.roomManager)

	main.serverManager = server.New(
		main.apiManager,
		main.Configs.Room,
		main.Configs.Server,
		main.proxyManager,
		main.agentManager,
		main.aggregateManager,
	)
	main.serverManager.Start()
}

func (main *MainCtx) Shutdown() {
	var err error

	// http.Server.Shutdown does not close hijacked WebSockets. Flush persisted
	// key metadata and close open WebSockets before draining HTTP requests.
	main.agentManager.Shutdown()

	err = main.serverManager.Shutdown()
	main.logger.Err(err).Msg("server manager shutdown")

	err = main.proxyManager.Shutdown()
	main.logger.Err(err).Msg("proxy manager shutdown")

	err = main.pullManager.Shutdown()
	main.logger.Err(err).Msg("pull manager shutdown")

	err = main.roomManager.EventsLoopStop()
	main.logger.Err(err).Msg("room events loop shutdown")
}

func (main *MainCtx) ServeCommand(cmd *cobra.Command, args []string) {
	main.logger.Info().Msg("starting neko_rooms server")
	main.Start()
	main.logger.Info().Msg("neko_rooms ready")

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	sig := <-quit

	main.logger.Warn().Msgf("received %s, attempting graceful shutdown.", sig)
	main.Shutdown()
	main.logger.Info().Msg("shutdown complete")
}
