package config

import (
	"fmt"
	"math"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	dockerNames "github.com/docker/docker/daemon/names"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

type Traefik struct {
	Enabled      bool
	Domain       string
	Entrypoint   string
	Certresolver string
	Port         string // deprecated
}

type Room struct {
	NetworkMode             string
	RelayICEServersFrontend string `json:"-"`

	Mux    bool
	EprMin uint16
	EprMax uint16

	NAT1To1IPs           []string
	NekoImages           []string
	NekoPrivilegedImages []string
	PathPrefix           string
	Labels               []string
	WaitEnabled          bool
	StopTimeoutSec       int

	StorageEnabled  bool
	StorageInternal string
	StorageExternal string

	MountsWhitelist []string

	InstanceName    string
	InstanceUrl     *url.URL
	InstanceNetwork string

	DefaultResources DefaultResources

	IdleStopTimeout   time.Duration
	IdleCheckInterval time.Duration
	WakeOnDemand      bool
	WakeTimeout       time.Duration

	Traefik Traefik
}

func (Room) Init(cmd *cobra.Command) error {
	cmd.PersistentFlags().String("network.mode", NetworkModeDirect, "room networking: direct (publish media ports), relay (Neko v3 with frontend TURN), or http (Manager aggregation, private ICE)")
	if err := viper.BindPFlag("network.mode", cmd.PersistentFlags().Lookup("network.mode")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("relay.ice_servers_frontend", "", "JSON array of authenticated frontend RTCIceServers, including a TURN TCP or TLS listener")
	if err := viper.BindPFlag("relay.ice_servers_frontend", cmd.PersistentFlags().Lookup("relay.ice_servers_frontend")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("mux", false, "use mux for connection - needs only one UDP and TCP port per room")
	if err := viper.BindPFlag("mux", cmd.PersistentFlags().Lookup("mux")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("epr", "59000-59999", "limits the pool of ephemeral ports that ICE UDP connections can allocate from")
	if err := viper.BindPFlag("epr", cmd.PersistentFlags().Lookup("epr")); err != nil {
		return err
	}

	cmd.PersistentFlags().StringSlice("nat1to1", []string{}, "sets a list of external IP addresses of 1:1 (D)NAT and a candidate type for which the external IP address is used")
	if err := viper.BindPFlag("nat1to1", cmd.PersistentFlags().Lookup("nat1to1")); err != nil {
		return err
	}

	cmd.PersistentFlags().StringSlice("neko_images", []string{
		"ghcr.io/m1k1o/neko/firefox",
		"ghcr.io/m1k1o/neko/waterfox",
		"ghcr.io/m1k1o/neko/tor-browser",
		"ghcr.io/m1k1o/neko/chromium",
		"ghcr.io/m1k1o/neko/google-chrome",
		"ghcr.io/m1k1o/neko/ungoogled-chromium",
		"ghcr.io/m1k1o/neko/microsoft-edge",
		"ghcr.io/m1k1o/neko/brave",
		"ghcr.io/m1k1o/neko/vivaldi",
		"ghcr.io/m1k1o/neko/opera",
		"ghcr.io/m1k1o/neko/remmina",
		"ghcr.io/m1k1o/neko/vlc",
		"ghcr.io/m1k1o/neko/xfce",
		"ghcr.io/m1k1o/neko/kde",
	}, "neko images to be used")
	if err := viper.BindPFlag("neko_images", cmd.PersistentFlags().Lookup("neko_images")); err != nil {
		return err
	}

	cmd.PersistentFlags().StringSlice("neko_privileged_images", []string{}, "Whitelist of images allowed to be executed with Privileged mode")
	if err := viper.BindPFlag("neko_privileged_images", cmd.PersistentFlags().Lookup("neko_privileged_images")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("path_prefix", "/", "path prefix that is added to every room path")
	if err := viper.BindPFlag("path_prefix", cmd.PersistentFlags().Lookup("path_prefix")); err != nil {
		return err
	}

	cmd.PersistentFlags().StringSlice("labels", []string{}, "additional labels appended to every room")
	if err := viper.BindPFlag("labels", cmd.PersistentFlags().Lookup("labels")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("wait_enabled", true, "enable active waiting for the room")
	if err := viper.BindPFlag("wait_enabled", cmd.PersistentFlags().Lookup("wait_enabled")); err != nil {
		return err
	}

	cmd.PersistentFlags().Int("stop_timeout", 10, "timeout in seconds for stopping the room with SIGTERM, after that SIGKILL is used (0 to disable, -1 to wait forever)")
	if err := viper.BindPFlag("stop_timeout", cmd.PersistentFlags().Lookup("stop_timeout")); err != nil {
		return err
	}

	// Default container resource quotas

	cmd.PersistentFlags().String("default.memory", "", "default hard memory limit for room containers (e.g. 3GiB, 3221225472; empty/0 = unlimited)")
	if err := viper.BindPFlag("default.memory", cmd.PersistentFlags().Lookup("default.memory")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("default.memory_reservation", "", "default soft memory reservation for room containers (e.g. 1536MiB; empty/0 = unlimited)")
	if err := viper.BindPFlag("default.memory_reservation", cmd.PersistentFlags().Lookup("default.memory_reservation")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("default.memory_swap", "", "default memory+swap limit for room containers (e.g. 3GiB, -1 for unlimited swap; empty/0 defaults to memory limit when memory > 0)")
	if err := viper.BindPFlag("default.memory_swap", cmd.PersistentFlags().Lookup("default.memory_swap")); err != nil {
		return err
	}

	cmd.PersistentFlags().Float64("default.cpus", 0, "default CPU quota for room containers in cores (e.g. 2 or 1.5; 0 = unlimited)")
	if err := viper.BindPFlag("default.cpus", cmd.PersistentFlags().Lookup("default.cpus")); err != nil {
		return err
	}

	cmd.PersistentFlags().Int64("default.cpu_shares", 0, "default CPU shares weight for room containers (0 = Docker default)")
	if err := viper.BindPFlag("default.cpu_shares", cmd.PersistentFlags().Lookup("default.cpu_shares")); err != nil {
		return err
	}

	cmd.PersistentFlags().Int64("default.pids_limit", 0, "default maximum PIDs for room containers (0 = unlimited)")
	if err := viper.BindPFlag("default.pids_limit", cmd.PersistentFlags().Lookup("default.pids_limit")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("default.shm_size", "", "default /dev/shm size for room containers (e.g. 512MiB; empty/0 = 2GB legacy API default)")
	if err := viper.BindPFlag("default.shm_size", cmd.PersistentFlags().Lookup("default.shm_size")); err != nil {
		return err
	}

	cmd.PersistentFlags().Int("default.oom_score_adj", 0, "default OOM score adjustment for new room containers (-1000..1000; 0 = unset)")
	if err := viper.BindPFlag("default.oom_score_adj", cmd.PersistentFlags().Lookup("default.oom_score_adj")); err != nil {
		return err
	}

	// Idle auto-stop and on-demand wake

	cmd.PersistentFlags().Duration("idle.stop_timeout", 0, "stop running rooms after this duration with no active human/agent sessions (0 = disabled)")
	if err := viper.BindPFlag("idle.stop_timeout", cmd.PersistentFlags().Lookup("idle.stop_timeout")); err != nil {
		return err
	}

	cmd.PersistentFlags().Duration("idle.check_interval", time.Minute, "interval between idle room checks")
	if err := viper.BindPFlag("idle.check_interval", cmd.PersistentFlags().Lookup("idle.check_interval")); err != nil {
		return err
	}

	cmd.PersistentFlags().Bool("wake.on_demand", false, "enable transparent on-demand wake for stopped rooms (Owner/Agent auto-wake, Guest wake button)")
	if err := viper.BindPFlag("wake.on_demand", cmd.PersistentFlags().Lookup("wake.on_demand")); err != nil {
		return err
	}

	cmd.PersistentFlags().Duration("wake.timeout", 25*time.Second, "maximum time to wait for a stopped room to wake and become ready for CDP")
	if err := viper.BindPFlag("wake.timeout", cmd.PersistentFlags().Lookup("wake.timeout")); err != nil {
		return err
	}

	// Data

	cmd.PersistentFlags().Bool("storage.enabled", true, "whether storage is enabled, where peristent containers data will be stored")
	if err := viper.BindPFlag("storage.enabled", cmd.PersistentFlags().Lookup("storage.enabled")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("storage.external", "", "external absolute path (on the host) to storage folder")
	if err := viper.BindPFlag("storage.external", cmd.PersistentFlags().Lookup("storage.external")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("storage.internal", "/data", "internal absolute path (inside container) to storage folder")
	if err := viper.BindPFlag("storage.internal", cmd.PersistentFlags().Lookup("storage.internal")); err != nil {
		return err
	}

	cmd.PersistentFlags().StringSlice("mounts.whitelist", []string{}, "whitelisted public mounts for containers")
	if err := viper.BindPFlag("mounts.whitelist", cmd.PersistentFlags().Lookup("mounts.whitelist")); err != nil {
		return err
	}

	// Instance

	cmd.PersistentFlags().String("instance.name", "neko-rooms", "unique instance name (if running muliple on the same host)")
	if err := viper.BindPFlag("instance.name", cmd.PersistentFlags().Lookup("instance.name")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("instance.url", "", "instance url that is prefixing room names (if different from `http(s)://{traefik_domain}/`)")
	if err := viper.BindPFlag("instance.url", cmd.PersistentFlags().Lookup("instance.url")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("instance.network", "", "docker network that will be used for this instance to communicate with rooms")
	if err := viper.BindPFlag("instance.network", cmd.PersistentFlags().Lookup("instance.network")); err != nil {
		return err
	}

	// Traefik

	cmd.PersistentFlags().Bool("traefik.enabled", true, "traefik: enabled or disabled")
	if err := viper.BindPFlag("traefik.enabled", cmd.PersistentFlags().Lookup("traefik.enabled")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("traefik.domain", "", "traefik: domain on which will be container hosted (if empty or '*', match all; for neko-rooms as subdomain use '*.domain.tld')")
	if err := viper.BindPFlag("traefik.domain", cmd.PersistentFlags().Lookup("traefik.domain")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("traefik.entrypoint", "web-secure", "traefik: router entrypoint")
	if err := viper.BindPFlag("traefik.entrypoint", cmd.PersistentFlags().Lookup("traefik.entrypoint")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("traefik.certresolver", "", "traefik: certificate resolver for router")
	if err := viper.BindPFlag("traefik.certresolver", cmd.PersistentFlags().Lookup("traefik.certresolver")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("traefik.network", "traefik", "traefik: docker network name (deprecated, use instance.network)")
	if err := viper.BindPFlag("traefik.network", cmd.PersistentFlags().Lookup("traefik.network")); err != nil {
		return err
	}

	cmd.PersistentFlags().String("traefik.port", "", "traefik: external port (deprecated)")
	if err := viper.BindPFlag("traefik.port", cmd.PersistentFlags().Lookup("traefik.port")); err != nil {
		return err
	}

	return nil
}

func (s *Room) Set() {
	s.NetworkMode = viper.GetString("network.mode")
	s.RelayICEServersFrontend = viper.GetString("relay.ice_servers_frontend")
	if err := s.ValidateNetworking(); err != nil {
		panic(fmt.Errorf("invalid room networking configuration: %w", err))
	}

	s.Mux = viper.GetBool("mux")

	min := uint16(59000)
	max := uint16(59999)
	epr := viper.GetString("epr")
	ports := strings.SplitN(epr, "-", -1)
	if len(ports) > 1 {
		start, err := strconv.ParseUint(ports[0], 10, 16)
		if err == nil {
			min = uint16(start)
		}

		end, err := strconv.ParseUint(ports[1], 10, 16)
		if err == nil {
			max = uint16(end)
		}
	}

	if min > max {
		s.EprMin = max
		s.EprMax = min
	} else {
		s.EprMin = min
		s.EprMax = max
	}

	s.NAT1To1IPs = viper.GetStringSlice("nat1to1")
	s.NekoImages = viper.GetStringSlice("neko_images")
	s.NekoPrivilegedImages = viper.GetStringSlice("neko_privileged_images")
	s.PathPrefix = path.Join("/", path.Clean(viper.GetString("path_prefix")))
	s.Labels = viper.GetStringSlice("labels")
	s.WaitEnabled = viper.GetBool("wait_enabled")
	s.StopTimeoutSec = viper.GetInt("stop_timeout")

	mem, err := ParseByteSize(viper.GetString("default.memory"))
	if err != nil {
		panic(fmt.Errorf("invalid default.memory: %w", err))
	}
	memRes, err := ParseByteSize(viper.GetString("default.memory_reservation"))
	if err != nil {
		panic(fmt.Errorf("invalid default.memory_reservation: %w", err))
	}
	memSwap, err := ParseMemorySwap(viper.GetString("default.memory_swap"))
	if err != nil {
		panic(fmt.Errorf("invalid default.memory_swap: %w", err))
	}
	shmSize, err := ParseByteSize(viper.GetString("default.shm_size"))
	if err != nil {
		panic(fmt.Errorf("invalid default.shm_size: %w", err))
	}
	cpus := viper.GetFloat64("default.cpus")
	if math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus < 0 {
		panic(fmt.Errorf("invalid default.cpus: must be non-negative"))
	}
	cpuShares := viper.GetInt64("default.cpu_shares")
	if cpuShares < 0 {
		panic(fmt.Errorf("invalid default.cpu_shares: must be non-negative"))
	}
	pidsLimit := viper.GetInt64("default.pids_limit")
	if pidsLimit < 0 {
		panic(fmt.Errorf("invalid default.pids_limit: must be non-negative"))
	}
	oomScoreAdj := viper.GetInt("default.oom_score_adj")
	if oomScoreAdj < -1000 || oomScoreAdj > 1000 {
		panic(fmt.Errorf("invalid default.oom_score_adj: must be between -1000 and 1000"))
	}
	if mem > 0 && memRes >= mem {
		panic(fmt.Errorf("invalid default.memory_reservation: must be strictly less than default.memory"))
	}
	if mem > 0 && memSwap > 0 && memSwap < mem {
		panic(fmt.Errorf("invalid default.memory_swap: must be >= default.memory or -1"))
	}
	s.DefaultResources = DefaultResources{
		Memory:            mem,
		MemoryReservation: memRes,
		MemorySwap:        memSwap,
		NanoCPUs:          int64(math.Round(cpus * 1e9)),
		CPUShares:         cpuShares,
		PidsLimit:         pidsLimit,
		ShmSize:           shmSize,
		OomScoreAdj:       oomScoreAdj,
	}

	s.IdleStopTimeout = viper.GetDuration("idle.stop_timeout")
	if s.IdleStopTimeout < 0 {
		panic(fmt.Errorf("invalid idle.stop_timeout: must be non-negative"))
	}
	s.IdleCheckInterval = viper.GetDuration("idle.check_interval")
	if s.IdleCheckInterval <= 0 {
		s.IdleCheckInterval = time.Minute
	}
	s.WakeOnDemand = viper.GetBool("wake.on_demand")
	s.WakeTimeout = viper.GetDuration("wake.timeout")
	if s.WakeTimeout <= 0 {
		s.WakeTimeout = 25 * time.Second
	}

	s.StorageEnabled = viper.GetBool("storage.enabled")
	s.StorageInternal = viper.GetString("storage.internal")
	s.StorageExternal = viper.GetString("storage.external")

	if s.StorageInternal != "" && s.StorageExternal != "" {
		s.StorageInternal = filepath.Clean(s.StorageInternal)
		s.StorageExternal = filepath.Clean(s.StorageExternal)

		if !filepath.IsAbs(s.StorageInternal) || !filepath.IsAbs(s.StorageExternal) {
			log.Panic().Msg("invalid `storage.internal` or `storage.external`, must be an absolute path")
		}
	} else {
		log.Warn().Msg("missing `storage.internal` or `storage.external`, storage is unavailable")
		s.StorageEnabled = false
	}

	s.MountsWhitelist = viper.GetStringSlice("mounts.whitelist")
	for _, path := range s.MountsWhitelist {
		path = filepath.Clean(path)

		if !filepath.IsAbs(path) {
			log.Panic().Msg("invalid `mounts.whitelist`, must be an absolute path")
		}
	}

	s.InstanceName = viper.GetString("instance.name")
	if !dockerNames.RestrictedNamePattern.MatchString(s.InstanceName) {
		log.Panic().Msg("invalid `instance.name`, must match " + dockerNames.RestrictedNameChars)
	}

	instanceUrl := viper.GetString("instance.url")
	if instanceUrl != "" {
		var err error
		s.InstanceUrl, err = url.Parse(instanceUrl)
		if err != nil {
			log.Panic().Err(err).Msg("invalid `instance.url`")
		}
	}

	s.InstanceNetwork = viper.GetString("instance.network")

	s.Traefik.Enabled = viper.GetBool("traefik.enabled")
	if s.Traefik.Enabled {
		s.Traefik.Domain = viper.GetString("traefik.domain")
		s.Traefik.Entrypoint = viper.GetString("traefik.entrypoint")
		s.Traefik.Certresolver = viper.GetString("traefik.certresolver")

		// deprecated
		traefikNetwork := viper.GetString("traefik.network")
		if traefikNetwork != "" {
			if s.InstanceNetwork != "" {
				log.Warn().Msg("deprecated `traefik.network` config item is ignored when `instance.network` is set")
			} else {
				log.Warn().Msg("you are using deprecated `traefik.network` config item, you should consider moving to `instance.network`")
				s.InstanceNetwork = traefikNetwork
			}
		}

		// deprecated
		s.Traefik.Port = viper.GetString("traefik.port")
		if s.Traefik.Port != "" {
			if s.InstanceUrl != nil {
				log.Warn().Msg("deprecated `traefik.port` config item is ignored when `instance.url` is set")
			} else {
				log.Warn().Msg("you are using deprecated `traefik.port` config item, you should consider moving to `instance.url`")
			}
		}
	}
}

func (s *Room) GetInstanceUrl() url.URL {
	if s.InstanceUrl != nil {
		return *s.InstanceUrl
	}

	instanceUrl := url.URL{
		Scheme: "http",
		Host:   "127.0.0.1",
		Path:   "/",
	}

	if s.Traefik.Enabled {
		if s.Traefik.Certresolver != "" {
			instanceUrl.Scheme = "https"
		}

		if s.Traefik.Domain != "" && s.Traefik.Domain != "*" {
			instanceUrl.Host = s.Traefik.Domain
		}

		// deprecated
		if s.Traefik.Port != "" {
			instanceUrl.Host += ":" + s.Traefik.Port
		}
	}

	return instanceUrl
}

func (s *Room) GetRoomUrl(roomName string) string {
	if s.EffectiveNetworkMode() == NetworkModeHTTP {
		// The public proxy needs no permanent domain/LAN address in room URLs.
		return path.Join("/", s.PathPrefix, roomName) + "/"
	}
	instanceUrl := s.GetInstanceUrl()

	if after, ok := strings.CutPrefix(instanceUrl.Host, "*."); ok {
		instanceUrl.Host = roomName + "." + after
	} else {
		instanceUrl.Path = path.Join(instanceUrl.Path, s.PathPrefix, roomName) + "/"
	}

	return instanceUrl.String()
}
