package room

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/opts"
	dockerContainer "github.com/docker/docker/api/types/container"
	dockerImage "github.com/docker/docker/api/types/image"
	dockerMount "github.com/docker/docker/api/types/mount"
	dockerNetwork "github.com/docker/docker/api/types/network"
	dockerStrslice "github.com/docker/docker/api/types/strslice"
	dockerClient "github.com/docker/docker/client"
	dockerNames "github.com/docker/docker/daemon/names"
	"github.com/docker/go-connections/nat"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"

	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/policies"
	"github.com/m1k1o/neko-rooms/internal/types"
	"github.com/m1k1o/neko-rooms/internal/utils"
)

const (
	frontendPort        = 8080
	templateStoragePath = "./templates"
	privateStoragePath  = "./rooms"
	privateStorageUid   = 1000
	privateStorageGid   = 1000
)

func New(client *dockerClient.Client, config *config.Room) *RoomManagerCtx {
	logger := log.With().Str("module", "room").Logger()

	m := &RoomManagerCtx{
		logger:   logger,
		config:   config,
		client:   client,
		events:   newEvents(config, client),
		activity: NewActivityTracker(),
	}
	m.initMu.Do(m.initRuntimeState)
	return m
}

type RoomManagerCtx struct {
	logger zerolog.Logger
	config *config.Room
	client *dockerClient.Client
	events *events

	// Serializes lifecycle mutations, name/port allocation and clone snapshots.
	// Read-only listing and viewer/CDP traffic remain independent.
	lifecycle sync.Mutex
	cdpDial   func(context.Context, string, string) (net.Conn, error)

	initMu       sync.Once
	activity     *ActivityTracker
	roomLocksMu  sync.Mutex
	roomLocks    map[string]*sync.Mutex
	wakeMu       sync.Mutex
	startFlights map[string]*wakeFlight
	idleCancel   context.CancelFunc
	idleWg       sync.WaitGroup

	// Overridable timings for unit tests.
	idleCheckpointTimeout time.Duration
	cdpReadyPollInterval  time.Duration
}

func (manager *RoomManagerCtx) DefaultShmSize() int64 {
	if manager.config == nil {
		return 0
	}
	return manager.config.DefaultResources.ShmSize
}

func (manager *RoomManagerCtx) Config() types.RoomsConfig {
	return types.RoomsConfig{
		NetworkMode:    manager.config.EffectiveNetworkMode(),
		Connections:    manager.config.EprMax - manager.config.EprMin + 1,
		NekoImages:     manager.config.NekoImages,
		StorageEnabled: manager.config.StorageEnabled,
		UsesMux:        manager.config.Mux,
	}
}

func (manager *RoomManagerCtx) List(ctx context.Context, labels map[string]string) ([]types.RoomEntry, error) {
	containers, err := manager.listContainers(ctx, labels)
	if err != nil {
		return nil, err
	}

	result := make([]types.RoomEntry, 0, len(containers))
	for _, container := range containers {
		entry, err := manager.containerToEntry(container)
		if err != nil {
			return nil, err
		}

		result = append(result, *entry)
	}

	return result, nil
}

func (manager *RoomManagerCtx) ExportAsDockerCompose(ctx context.Context) ([]byte, error) {
	services := map[string]any{}

	dockerCompose := map[string]any{
		"version": "3.8",
		"networks": map[string]any{
			"default": map[string]any{
				"name":     manager.config.InstanceNetwork,
				"external": true,
			},
		},
		"services": services,
	}

	containers, err := manager.listContainers(ctx, nil)
	if err != nil {
		return nil, err
	}

	for _, container := range containers {
		containerJson, err := manager.inspectContainer(ctx, container.ID)
		if err != nil {
			return nil, err
		}

		labels, err := manager.extractLabels(containerJson.Config.Labels)
		if err != nil {
			return nil, err
		}

		containerName := containerJson.Name
		containerName = strings.TrimPrefix(containerName, "/")

		service := map[string]any{}
		services[containerName] = service

		service["image"] = labels.NekoImage
		service["container_name"] = containerName
		service["hostname"] = containerJson.Config.Hostname
		service["restart"] = containerJson.HostConfig.RestartPolicy.Name
		if labels.NetworkMode == config.NetworkModeRelay || labels.NetworkMode == config.NetworkModeHTTP {
			// The adapter is part of private networking, not the image's default
			// command. Preserve it through Compose's own $ interpolation.
			service["entrypoint"] = composeLiteralStrings(containerJson.Config.Entrypoint)
			service["command"] = composeLiteralStrings(containerJson.Config.Cmd)
		}

		// privileged
		if containerJson.HostConfig.Privileged {
			service["privileged"] = true
		}

		// total shm memory usage
		service["shm_size"] = containerJson.HostConfig.ShmSize

		// capabilites
		capAdd := []string{}
		for _, cap := range containerJson.HostConfig.CapAdd {
			capAdd = append(capAdd, string(cap))
		}
		if len(capAdd) > 0 {
			service["cap_add"] = capAdd
		}

		// resources
		if containerJson.HostConfig.CPUShares > 0 {
			service["cpu_shares"] = containerJson.HostConfig.CPUShares
		}
		if containerJson.HostConfig.PidsLimit != nil && *containerJson.HostConfig.PidsLimit > 0 {
			service["pids_limit"] = *containerJson.HostConfig.PidsLimit
		}
		if containerJson.HostConfig.OomScoreAdj != 0 {
			service["oom_score_adj"] = containerJson.HostConfig.OomScoreAdj
		}
		if containerJson.HostConfig.MemorySwap != 0 {
			service["memswap_limit"] = containerJson.HostConfig.MemorySwap
		}
		resources := map[string]any{}
		{
			limits := map[string]string{}
			if containerJson.HostConfig.NanoCPUs > 0 {
				limits["cpus"] = fmt.Sprintf("%f", float64(containerJson.HostConfig.NanoCPUs)/1000000000)
			}
			if containerJson.HostConfig.Memory > 0 {
				limits["memory"] = fmt.Sprintf("%dM", containerJson.HostConfig.Memory/1024/1024)
			}
			if len(limits) > 0 {
				resources["limits"] = limits
			}

			reservations := map[string]any{}
			if containerJson.HostConfig.MemoryReservation > 0 {
				reservations["memory"] = fmt.Sprintf("%dM", containerJson.HostConfig.MemoryReservation/1024/1024)
			}
			deviceRequests := []any{}
			for _, device := range containerJson.HostConfig.DeviceRequests {
				deviceRequests = append(deviceRequests, map[string]any{
					"driver":       device.Driver,
					"count":        device.Count,
					"capabilities": device.Capabilities,
				})
			}
			if len(deviceRequests) > 0 {
				reservations["devices"] = deviceRequests
			}
			if len(reservations) > 0 {
				resources["reservations"] = reservations
			}
		}
		if len(resources) > 0 {
			service["deploy"] = map[string]any{
				"resources": resources,
			}
		}

		// hostname
		if containerJson.Config.Hostname != containerName {
			service["hostname"] = containerJson.Config.Hostname
		}

		// dns
		if len(containerJson.HostConfig.DNS) > 0 {
			service["dns"] = containerJson.HostConfig.DNS
		}

		// ports
		ports := []string{}
		for port, host := range containerJson.HostConfig.PortBindings {
			for _, binding := range host {
				ports = append(ports, fmt.Sprintf("%s:%s", binding.HostPort, port))
			}
		}
		if len(ports) > 0 {
			service["ports"] = ports
		}

		// environment variables
		if len(containerJson.Config.Env) > 0 {
			if labels.NetworkMode == config.NetworkModeRelay || labels.NetworkMode == config.NetworkModeHTTP {
				service["environment"] = composeLiteralStrings(containerJson.Config.Env)
			} else {
				service["environment"] = containerJson.Config.Env
			}
		}

		// volumes
		volumes := []string{}
		for _, mount := range container.Mounts {
			if !mount.RW {
				volumes = append(volumes, fmt.Sprintf("%s:%s:ro", mount.Source, mount.Destination))
			} else {
				volumes = append(volumes, fmt.Sprintf("%s:%s", mount.Source, mount.Destination))
			}
		}
		if len(volumes) > 0 {
			service["volumes"] = volumes
		}

		// devices
		devices := []string{}
		for _, device := range containerJson.HostConfig.Devices {
			devices = append(devices, fmt.Sprintf("%s:%s:%s", device.PathOnHost, device.PathInContainer, device.CgroupPermissions))
		}
		if len(devices) > 0 {
			service["devices"] = devices
		}

		// labels
		labelsArr := []string{}
		for key, val := range containerJson.Config.Labels {
			labelsArr = append(labelsArr, fmt.Sprintf("%s=%s", key, val))
		}
		if len(labelsArr) > 0 {
			service["labels"] = labelsArr
		}
	}

	return yaml.Marshal(dockerCompose)
}

// ValidateSettings is also used before an explicit recreation removes the old
// container, so an unsupported network/API combination cannot destroy it first.
func (manager *RoomManagerCtx) ValidateSettings(ctx context.Context, settings types.RoomSettings) error {
	_, _, err := manager.prepareSettings(ctx, settings)
	return err
}

func (manager *RoomManagerCtx) prepareSettings(ctx context.Context, settings types.RoomSettings) (types.RoomSettings, *dockerImage.InspectResponse, error) {
	if err := manager.config.ValidateNetworking(); err != nil {
		return settings, nil, err
	}
	if settings.Name != "" && !dockerNames.RestrictedNamePattern.MatchString(settings.Name) {
		return settings, nil, fmt.Errorf("invalid container name, must match %s", dockerNames.RestrictedNameChars)
	}

	if !slices.Contains(manager.config.NekoImages, settings.NekoImage) {
		return settings, nil, fmt.Errorf("invalid neko image")
	}

	var image *dockerImage.InspectResponse
	// if api version is not set, try to detect it
	if settings.ApiVersion == 0 {
		inspect, err := manager.client.ImageInspect(ctx, settings.NekoImage)
		if err != nil {
			return settings, nil, err
		}
		image = &inspect

		// based on image label (preferred)
		if val, ok := inspect.Config.Labels["net.m1k1o.neko.api-version"]; ok {
			var err error
			settings.ApiVersion, err = strconv.Atoi(val)
			if err != nil {
				return settings, nil, err
			}
		} else

		// based on opencontainers image url label
		if val, ok := inspect.Config.Labels["org.opencontainers.image.url"]; ok {
			// TODO: this should be removed in future, but since we have a lot of legacy images, we need to support it
			switch val {
			case "https://github.com/m1k1o/neko",
				"https://github.com/m1k1o/neko-apps":
				settings.ApiVersion = 2
			case "https://github.com/demodesk/neko":
				settings.ApiVersion = 3
			}
		}

		// still unable to detect api version
		if settings.ApiVersion == 0 {
			// TODO: this should be removed in future, but since we have a lot of v2 images, we need to support it
			log.Warn().Str("image", settings.NekoImage).Msg("unable to detect api version, fallback to v2")
			settings.ApiVersion = 2
		}
	}

	if err := settings.ValidateNetworkPolicy(manager.config); err != nil {
		return settings, nil, fmt.Errorf("%w: %s", types.ErrInvalidRoomSettings, err)
	}
	if settings.ApiVersion != 2 && settings.ApiVersion != 3 {
		return settings, nil, fmt.Errorf("%w: unsupported API version: %d", types.ErrInvalidRoomSettings, settings.ApiVersion)
	}
	if mode := manager.config.EffectiveNetworkMode(); mode == config.NetworkModeRelay || mode == config.NetworkModeHTTP {
		if image == nil {
			inspect, err := manager.client.ImageInspect(ctx, settings.NekoImage)
			if err != nil {
				return settings, nil, err
			}
			image = &inspect
		}
		if err := validatePrivateSettings(settings, image, mode); err != nil {
			return settings, nil, fmt.Errorf("%w: %s", types.ErrInvalidRoomSettings, err)
		}
	}
	return settings, image, nil
}

func (manager *RoomManagerCtx) Create(ctx context.Context, settings types.RoomSettings) (string, error) {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	return manager.create(ctx, settings, "")
}

func (manager *RoomManagerCtx) create(ctx context.Context, settings types.RoomSettings, cloneOperation string) (id string, resultErr error) {
	settings, image, err := manager.prepareSettings(ctx, settings)
	if err != nil {
		return "", err
	}
	if settings.UserPass == "" {
		pw, err := utils.GeneratePassword(utils.RoomPasswordLength)
		if err != nil {
			return "", err
		}
		settings.UserPass = pw
	}
	if settings.AdminPass == "" {
		for {
			pw, err := utils.GeneratePassword(utils.RoomPasswordLength)
			if err != nil {
				return "", err
			}
			if pw != settings.UserPass {
				settings.AdminPass = pw
				break
			}
		}
	}

	// Profile storage identity is independent of deployment names.
	roomName := settings.Name
	if roomName == "" {
		var err error
		roomName, err = utils.NewUID(8)
		if err != nil {
			return "", err
		}
	}

	settings.Name = roomName
	if _, err := manager.containerByName(ctx, roomName); err == nil {
		return "", types.ErrRoomNameConflict
	} else if !errors.Is(err, types.ErrRoomNotFound) {
		return "", err
	}

	//
	// Allocate ports before creating or forking profile storage.
	//

	portsNeeded := settings.MaxConnections
	if manager.config.Mux {
		portsNeeded = 1
	}

	epr, err := manager.allocatePorts(ctx, portsNeeded)
	if err != nil {
		return "", err
	}

	createdProfile := settings.ProfileID == "" || settings.CloneProfile
	profile, err := manager.prepareProfile(ctx, &settings)
	if err != nil {
		return "", err
	}
	defer func() {
		if resultErr == nil || profile == nil || !createdProfile {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		if err := manager.discardUnboundProfile(cleanup, profile.ID); err != nil && !errors.Is(err, types.ErrProfileInUse) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	containerName := manager.config.InstanceName + "-" + roomName

	// The allocated range is still private per-room capacity in relay mode;
	// only direct mode publishes it on the Docker host.
	portBindings := nat.PortMap{}
	if manager.config.EffectiveNetworkMode() == config.NetworkModeDirect {
		for port := epr.Min; port <= epr.Max; port++ {
			portBindings[nat.Port(fmt.Sprintf("%d/udp", port))] = []nat.PortBinding{
				{
					HostIP:   "0.0.0.0",
					HostPort: fmt.Sprintf("%d", port),
				},
			}

			// expose TCP port as well when using mux
			if manager.config.Mux {
				portBindings[nat.Port(fmt.Sprintf("%d/tcp", port))] = []nat.PortBinding{
					{
						HostIP:   "0.0.0.0",
						HostPort: fmt.Sprintf("%d", port),
					},
				}
			}
		}
	}

	exposedPorts := nat.PortSet{
		nat.Port(fmt.Sprintf("%d/tcp", frontendPort)): struct{}{},
	}

	for port := range portBindings {
		exposedPorts[port] = struct{}{}
	}

	//
	// Set internal labels
	//

	var browserPolicyLabels *BrowserPolicyLabels
	if settings.BrowserPolicy != nil {
		browserPolicyLabels = &BrowserPolicyLabels{
			Type: settings.BrowserPolicy.Type,
			Path: settings.BrowserPolicy.Path,
		}
	}

	labels := manager.serializeLabels(RoomLabels{
		Name: roomName,
		Mux:  manager.config.Mux,
		Epr:  epr,

		NekoImage:   settings.NekoImage,
		ApiVersion:  settings.ApiVersion,
		NetworkMode: manager.config.EffectiveNetworkMode(),

		BrowserPolicy: browserPolicyLabels,
		UserDefined:   settings.Labels,
	})

	//
	// Set traefik labels
	//

	pathPrefix := path.Join("/", manager.config.PathPrefix, roomName)

	if t := manager.config.Traefik; t.Enabled && manager.config.EffectiveNetworkMode() != config.NetworkModeHTTP {
		// create traefik rule
		traefikRule := "PathPrefix(`" + pathPrefix + "`)"
		if t.Domain != "" && t.Domain != "*" {
			// match *.domain.tld as subdomain
			if after, ok := strings.CutPrefix(t.Domain, "*."); ok {
				traefikRule = fmt.Sprintf(
					"Host(`%s.%s`)",
					roomName,
					after,
				)
			} else {
				traefikRule += " && Host(`" + t.Domain + "`)"
			}
		} else {
			traefikRule += " && HostRegexp(`{host:.+}`)"
		}

		labels["traefik.enable"] = "true"
		labels["traefik.http.services."+containerName+"-frontend.loadbalancer.server.port"] = fmt.Sprintf("%d", frontendPort)
		labels["traefik.http.routers."+containerName+".entrypoints"] = t.Entrypoint
		labels["traefik.http.routers."+containerName+".rule"] = traefikRule
		labels["traefik.http.middlewares."+containerName+"-rdr.redirectregex.regex"] = pathPrefix + "$$"
		labels["traefik.http.middlewares."+containerName+"-rdr.redirectregex.replacement"] = pathPrefix + "/"
		labels["traefik.http.middlewares."+containerName+"-prf.stripprefix.prefixes"] = pathPrefix + "/"
		labels["traefik.http.routers."+containerName+".middlewares"] = containerName + "-rdr," + containerName + "-prf"
		labels["traefik.http.routers."+containerName+".service"] = containerName + "-frontend"

		// optional HTTPS
		if t.Certresolver != "" {
			labels["traefik.http.routers."+containerName+".tls"] = "true"
			labels["traefik.http.routers."+containerName+".tls.certresolver"] = t.Certresolver
		}
	} else {
		labels["m1k1o.neko_rooms.proxy.enabled"] = "true"
		labels["m1k1o.neko_rooms.proxy.path"] = pathPrefix
		labels["m1k1o.neko_rooms.proxy.port"] = fmt.Sprintf("%d", frontendPort)
	}

	// add custom labels
	for _, label := range manager.config.Labels {
		// replace dynamic values in labels
		label = strings.ReplaceAll(label, "{containerName}", containerName)
		label = strings.ReplaceAll(label, "{roomName}", roomName)

		if t := manager.config.Traefik; t.Enabled {
			label = strings.ReplaceAll(label, "{traefikEntrypoint}", t.Entrypoint)
			label = strings.ReplaceAll(label, "{traefikCertresolver}", t.Certresolver)
		}

		v := strings.SplitN(label, "=", 2)
		if len(v) != 2 {
			manager.logger.Warn().Str("label", label).Msg("invalid custom label")
			continue
		}

		key, val := v[0], v[1]
		if key == networkModeLabel {
			continue // this label must describe the actual generated network policy
		}
		labels[key] = val
	}

	// Profile and cleanup ownership cannot be overridden by custom labels.
	if profile != nil {
		labels[profileLabel] = profile.ID
	} else {
		delete(labels, profileLabel)
	}
	// Cleanup ownership is authoritative, not an operator label override.
	if cloneOperation != "" {
		labels[cloneOperationLabel] = cloneOperation
	}

	// HTTP aggregation is routed exclusively through Manager, never directly
	// from a Docker-aware edge proxy to a room's native viewer/signaling UI.
	if manager.config.EffectiveNetworkMode() == config.NetworkModeHTTP {
		labels["traefik.enable"] = "false"
	}

	//
	// Set environment variables
	//

	env, err := settings.ToEnv(
		manager.config,
		types.PortSettings{
			FrontendPort: frontendPort,
			EprMin:       epr.Min,
			EprMax:       epr.Max,
		})
	if err != nil {
		return "", err
	}

	//
	// Set browser policies
	//

	// Clones already have the exact read-only policy mount from GetSettings;
	// reuse it rather than rewriting a source policy or dropping its content.
	if settings.BrowserPolicy != nil && cloneOperation == "" {
		if !manager.config.StorageEnabled {
			return "", fmt.Errorf("policies cannot be specified, because storage is disabled or unavailable")
		}

		policyJson, err := policies.Generate(settings.BrowserPolicy.Content, settings.BrowserPolicy.Type)
		if err != nil {
			return "", err
		}

		// create policy path (+ also get host path)
		policyPath := fmt.Sprintf("/%s-%s-policy.json", roomName, settings.BrowserPolicy.Type)
		templateInternalPath := path.Join(manager.config.StorageInternal, templateStoragePath)
		policyInternalPath := path.Join(templateInternalPath, policyPath)

		// create dir if does not exist
		if _, err := os.Stat(templateInternalPath); os.IsNotExist(err) {
			if err := os.MkdirAll(templateInternalPath, os.ModePerm); err != nil {
				return "", err
			}
		}

		// write policy to file
		if err := os.WriteFile(policyInternalPath, []byte(policyJson), 0644); err != nil {
			return "", err
		}

		// mount policy file
		settings.Mounts = append(settings.Mounts, types.RoomMount{
			Type:          types.MountTemplate,
			HostPath:      policyPath,
			ContainerPath: settings.BrowserPolicy.Path,
		})
	}

	//
	// Set container mounts
	//

	paths := map[string]bool{}
	mounts := []dockerMount.Mount{}
	for _, mount := range settings.Mounts {
		// ignore duplicates
		if _, ok := paths[mount.ContainerPath]; ok {
			continue
		}

		readOnly := false

		hostPath := filepath.Clean(mount.HostPath)
		containerPath := filepath.Clean(mount.ContainerPath)

		if !filepath.IsAbs(hostPath) || !filepath.IsAbs(containerPath) {
			return "", fmt.Errorf("mount paths must be absolute")
		}

		switch mount.Type {
		case types.MountPrivate:
			if !manager.config.StorageEnabled {
				return "", fmt.Errorf("private mounts cannot be specified, because storage is disabled or unavailable")
			}

			// ensure that target exists with correct permissions
			internalPath := path.Join(manager.config.StorageInternal, profile.Root, hostPath)
			if _, err := os.Stat(internalPath); os.IsNotExist(err) {
				if err := os.MkdirAll(internalPath, os.ModePerm); err != nil {
					return "", err
				}

				if err := utils.ChownR(internalPath, privateStorageUid, privateStorageGid); err != nil {
					return "", err
				}
			}

			// prefix host path
			hostPath = path.Join(manager.config.StorageExternal, profile.Root, hostPath)
		case types.MountTemplate:
			if !manager.config.StorageEnabled {
				return "", fmt.Errorf("template mounts cannot be specified, because storage is disabled or unavailable")
			}

			// readonly template data
			readOnly = true

			// prefix host path
			hostPath = path.Join(manager.config.StorageExternal, templateStoragePath, hostPath)
		case types.MountProtected, types.MountPublic:
			// readonly if mount type is protected
			readOnly = mount.Type == types.MountProtected

			// public whitelisted mounts
			var isAllowed = false
			for _, path := range manager.config.MountsWhitelist {
				if strings.HasPrefix(hostPath, path) {
					isAllowed = true
					break
				}
			}

			if !isAllowed {
				return "", fmt.Errorf("mount path is not whitelisted in config")
			}
		default:
			return "", fmt.Errorf("unknown mount type %q", mount.Type)
		}

		mounts = append(mounts,
			dockerMount.Mount{
				Type:        dockerMount.TypeBind,
				Source:      hostPath,
				Target:      containerPath,
				ReadOnly:    readOnly,
				Consistency: dockerMount.ConsistencyDefault,

				BindOptions: &dockerMount.BindOptions{
					Propagation:  dockerMount.PropagationRPrivate,
					NonRecursive: false,
				},
			},
		)

		paths[mount.ContainerPath] = true
	}

	//
	// Set container device requests
	//

	var deviceRequests []dockerContainer.DeviceRequest

	if len(settings.Resources.Gpus) > 0 {
		gpuOpts := opts.GpuOpts{}

		// convert to csv
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		if err := w.Write(settings.Resources.Gpus); err != nil {
			return "", err
		}
		w.Flush()

		// set GPU opts
		if err := gpuOpts.Set(buf.String()); err != nil {
			return "", err
		}

		deviceRequests = append(deviceRequests, gpuOpts.Value()...)
	}

	//
	// Set container devices
	//

	var devices []dockerContainer.DeviceMapping
	for _, device := range settings.Resources.Devices {
		devices = append(devices, dockerContainer.DeviceMapping{
			PathOnHost:        device,
			PathInContainer:   device,
			CgroupPermissions: "rwm",
		})
	}

	//
	// Set container configs
	//

	hostname := containerName
	if settings.Hostname != "" {
		hostname = settings.Hostname
	}

	config := &dockerContainer.Config{
		// Hostname
		Hostname: hostname,
		// Domainname is preventing from running container on LXC (Proxmox)
		// https://www.gitmemory.com/issue/docker/for-linux/743/524569376
		// Domainname: containerName,
		// List of exposed ports
		ExposedPorts: exposedPorts,
		// List of environment variable to set in the container
		Env: env,
		// Name of the image as it was passed by the operator (e.g. could be symbolic)
		Image: settings.NekoImage,
		// List of labels set to this container
		Labels: labels,
	}

	if mode := manager.config.EffectiveNetworkMode(); mode == "relay" || mode == "http" {
		config.Entrypoint, config.Cmd = privateContainerCommand(image, mode)
	}

	if manager.config != nil {
		settings.Resources = applyDefaultResources(settings.Resources, manager.config.DefaultResources)
	}
	oomScoreAdj := 0
	if settings.Resources.OomScoreAdj != nil {
		oomScoreAdj = *settings.Resources.OomScoreAdj
	}

	hostConfig := &dockerContainer.HostConfig{
		// Port mapping between the exposed port (container) and the host
		PortBindings: portBindings,
		// Configuration of the logs for this container
		LogConfig: dockerContainer.LogConfig{
			Type:   "json-file",
			Config: map[string]string{},
		},
		// Restart policy to be used for the container
		RestartPolicy: dockerContainer.RestartPolicy{
			Name: "unless-stopped",
		},
		// List of kernel capabilities to add to the container
		CapAdd: dockerStrslice.StrSlice{
			"SYS_ADMIN",
		},
		// Total shm memory usage
		ShmSize: settings.Resources.ShmSize,
		// OOM killer score adjustment
		OomScoreAdj: oomScoreAdj,
		// Mounts specs used by the container
		Mounts: mounts,
		// Resources contains container's resources (cgroups config, ulimits...)
		Resources: dockerContainer.Resources{
			CPUShares:         settings.Resources.CPUShares,
			NanoCPUs:          settings.Resources.NanoCPUs,
			Memory:            settings.Resources.Memory,
			MemoryReservation: settings.Resources.MemoryReservation,
			MemorySwap:        settings.Resources.MemorySwap,
			PidsLimit:         settings.Resources.PidsLimit,
			DeviceRequests:    deviceRequests,
			Devices:           devices,
		},
		// DNS
		DNS: settings.DNS,
		// Privileged
		Privileged: slices.Contains(manager.config.NekoPrivilegedImages, settings.NekoImage),
	}

	networkingConfig := &dockerNetwork.NetworkingConfig{
		EndpointsConfig: map[string]*dockerNetwork.EndpointSettings{
			manager.config.InstanceNetwork: {},
		},
	}

	// Creating the actual container
	container, err := manager.client.ContainerCreate(
		ctx,
		config,
		hostConfig,
		networkingConfig,
		nil,
		containerName,
	)

	if err != nil {
		return "", err
	}

	if _, err := manager.reconcileProfiles(ctx); err != nil {
		return "", err
	}
	return container.ID[:12], nil
}

func (manager *RoomManagerCtx) GetEntry(ctx context.Context, id string) (*types.RoomEntry, error) {
	// we don't support id shorter than 12 chars
	// because they can be ambiguous
	if len(id) < 12 {
		return nil, types.ErrRoomNotFound
	}

	container, err := manager.containerById(ctx, id)
	if err != nil {
		return nil, err
	}

	return manager.containerToEntry(*container)
}

func (manager *RoomManagerCtx) GetEntryByName(ctx context.Context, name string) (*types.RoomEntry, error) {
	container, err := manager.containerByName(ctx, name)
	if err != nil {
		return nil, err
	}

	return manager.containerToEntry(*container)
}

func (manager *RoomManagerCtx) Remove(ctx context.Context, id string) error {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	return manager.remove(ctx, id)
}

func (manager *RoomManagerCtx) remove(ctx context.Context, id string) error {
	if _, err := manager.reconcileProfiles(ctx); err != nil {
		return err
	}
	if err := manager.stop(ctx, id); err != nil {
		return err
	}
	// Remove only the deployment; its durable profile is a separate resource.
	var err error
	// Remove the actual container
	err = manager.client.ContainerRemove(ctx, id, dockerContainer.RemoveOptions{
		RemoveVolumes: true,
		Force:         true,
	})

	if err != nil {
		return err
	}
	_, err = manager.reconcileProfiles(ctx)
	return err
}

func (manager *RoomManagerCtx) GetSettings(ctx context.Context, id string) (*types.RoomSettings, error) {
	container, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return nil, err
	}

	labels, err := manager.extractLabels(container.Config.Labels)
	if err != nil {
		return nil, err
	}

	profile, err := manager.containerProfile(container)
	if err != nil {
		return nil, err
	}
	privateStorageRoot := path.Join(manager.config.StorageExternal, privateStoragePath, labels.Name)
	if profile != nil {
		privateStorageRoot = path.Join(manager.config.StorageExternal, profile.Root)
	}
	templateStorageRoot := path.Join(manager.config.StorageExternal, templateStoragePath)

	mounts := []types.RoomMount{}
	for _, mount := range container.Mounts {
		mountType := types.MountPublic
		hostPath := mount.Source

		if relative, ok := storageRelativePath(privateStorageRoot, hostPath); ok && manager.config.StorageEnabled {
			mountType = types.MountPrivate
			hostPath = relative
		} else if relative, ok := storageRelativePath(templateStorageRoot, hostPath); ok && !mount.RW && manager.config.StorageEnabled {
			mountType = types.MountTemplate
			hostPath = relative
		} else if !mount.RW {
			mountType = types.MountProtected
		}

		mounts = append(mounts, types.RoomMount{
			Type:          mountType,
			HostPath:      hostPath,
			ContainerPath: mount.Destination,
		})
	}

	var browserPolicy *types.BrowserPolicy
	if labels.BrowserPolicy != nil {
		browserPolicy = &types.BrowserPolicy{
			Type: labels.BrowserPolicy.Type,
			Path: labels.BrowserPolicy.Path,
		}

		var policyMount *types.RoomMount
		for _, mount := range mounts {
			if mount.ContainerPath == labels.BrowserPolicy.Path {
				policyMount = &mount
				break
			}
		}

		// TODO: Refactor.
		if policyMount != nil && policyMount.Type == types.MountTemplate {
			templateInternalPath := path.Join(manager.config.StorageInternal, templateStoragePath, policyMount.HostPath)
			if _, err := os.Stat(templateInternalPath); !os.IsNotExist(err) {
				if data, err := os.ReadFile(templateInternalPath); err == nil {
					if content, err := policies.Parse(string(data), labels.BrowserPolicy.Type); err == nil {
						browserPolicy.Content = *content
					}
				}
			}
		}
	}

	var roomResources types.RoomResources
	if container.HostConfig != nil {
		gpus := []string{}
		for _, req := range container.HostConfig.DeviceRequests {
			var isGpu bool
			var caps []string
			for _, cc := range req.Capabilities {
				for _, c := range cc {
					if c == "gpu" {
						isGpu = true
						continue
					}
					caps = append(caps, c)
				}
			}
			if !isGpu {
				continue
			}

			if req.Count > 1 {
				gpus = append(gpus, fmt.Sprintf("count=%d", req.Count))
			} else if req.Count == -1 {
				gpus = append(gpus, "all")
			}
			if req.Driver != "" {
				gpus = append(gpus, fmt.Sprintf("driver=%s", req.Driver))
			}
			if len(req.DeviceIDs) > 0 {
				gpus = append(gpus, fmt.Sprintf("device=%s", strings.Join(req.DeviceIDs, ",")))
			}
			if len(caps) > 0 {
				gpus = append(gpus, fmt.Sprintf("capabilities=%s", strings.Join(caps, ",")))
			}
			var opts []string
			for key, val := range req.Options {
				opts = append(opts, fmt.Sprintf("%s=%s", key, val))
			}
			if len(opts) > 0 {
				gpus = append(gpus, fmt.Sprintf("options=%s", strings.Join(opts, ",")))
			}
		}

		devices := []string{}
		for _, dev := range container.HostConfig.Devices {
			// TODO: dev.CgroupPermissions
			if dev.PathOnHost == dev.PathInContainer {
				devices = append(devices, dev.PathOnHost)
			} else {
				devices = append(devices, fmt.Sprintf("%s:%s", dev.PathOnHost, dev.PathInContainer))
			}
		}

		var pidsLimit *int64
		if container.HostConfig.PidsLimit != nil && *container.HostConfig.PidsLimit != 0 {
			v := *container.HostConfig.PidsLimit
			pidsLimit = &v
		}
		var oomScoreAdj *int
		if container.HostConfig.OomScoreAdj != 0 {
			v := container.HostConfig.OomScoreAdj
			oomScoreAdj = &v
		}

		roomResources = types.RoomResources{
			CPUShares:         container.HostConfig.CPUShares,
			NanoCPUs:          container.HostConfig.NanoCPUs,
			ShmSize:           container.HostConfig.ShmSize,
			Memory:            container.HostConfig.Memory,
			MemoryReservation: container.HostConfig.MemoryReservation,
			MemorySwap:        container.HostConfig.MemorySwap,
			PidsLimit:         pidsLimit,
			OomScoreAdj:       oomScoreAdj,
			Gpus:              gpus,
			Devices:           devices,
		}
	}

	settings := types.RoomSettings{
		ApiVersion:     labels.ApiVersion,
		Name:           labels.Name,
		NekoImage:      labels.NekoImage,
		NetworkMode:    labels.NetworkMode,
		MaxConnections: labels.Epr.Max - labels.Epr.Min + 1,
		Labels:         labels.UserDefined,
		Mounts:         mounts,
		Resources:      roomResources,
		Hostname:       container.Config.Hostname,
		DNS:            container.HostConfig.DNS,
		BrowserPolicy:  browserPolicy,
	}

	if profile != nil {
		settings.ProfileID = profile.ID
		settings.ProfileName = profile.Name
	}
	if labels.Mux {
		settings.MaxConnections = 0
	}

	err = settings.FromEnv(labels.ApiVersion, container.Config.Env)
	return &settings, err
}

func (manager *RoomManagerCtx) GetStats(ctx context.Context, id string) (*types.RoomStats, error) {
	container, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return nil, err
	}

	labels, err := manager.extractLabels(container.Config.Labels)
	if err != nil {
		return nil, err
	}

	settings := types.RoomSettings{}
	err = settings.FromEnv(labels.ApiVersion, container.Config.Env)
	if err != nil {
		return nil, err
	}

	var stats types.RoomStats
	switch labels.ApiVersion {
	case 2:
		output, err := manager.containerExec(ctx, id, []string{
			"wget", "-q", "-O-", "http://127.0.0.1:8080/stats?pwd=" + url.QueryEscape(settings.AdminPass),
		})
		if err != nil {
			return nil, err
		}

		if err := json.Unmarshal([]byte(output), &stats); err != nil {
			return nil, err
		}
	case 3:
		output, err := manager.containerExec(ctx, id, []string{
			"wget", "-q", "-O-", "http://127.0.0.1:8080/api/sessions?token=" + url.QueryEscape(settings.AdminPass),
		})
		if err != nil {
			return nil, err
		}

		var sessions []struct {
			ID      string `json:"id"`
			Profile struct {
				Name    string `json:"name"`
				IsAdmin bool   `json:"is_admin"`
			} `json:"profile"`
			State struct {
				IsConnected       bool       `json:"is_connected"`
				NotConnectedSince *time.Time `json:"not_connected_since"`
			} `json:"state"`
		}

		if err := json.Unmarshal([]byte(output), &sessions); err != nil {
			return nil, err
		}

		// create empty array so that it's not null in json
		stats.Members = []*types.RoomMember{}

		for _, session := range sessions {
			if session.State.IsConnected {
				stats.Connections++
				// append members
				stats.Members = append(stats.Members, &types.RoomMember{
					ID:    session.ID,
					Name:  session.Profile.Name,
					Admin: session.Profile.IsAdmin,
					Muted: false, // not supported
				})
			} else if session.State.NotConnectedSince != nil {
				// populate last admin left time
				if session.Profile.IsAdmin && (stats.LastAdminLeftAt == nil || (*session.State.NotConnectedSince).After(*stats.LastAdminLeftAt)) {
					stats.LastAdminLeftAt = session.State.NotConnectedSince
				}
				// populate last user left time
				if !session.Profile.IsAdmin && (stats.LastUserLeftAt == nil || (*session.State.NotConnectedSince).After(*stats.LastUserLeftAt)) {
					stats.LastUserLeftAt = session.State.NotConnectedSince
				}
			}
		}

		// parse started time
		if container.State.StartedAt != "" {
			stats.ServerStartedAt, err = time.Parse(time.RFC3339, container.State.StartedAt)
			if err != nil {
				return nil, err
			}
		}

		// TODO: settings & host
	default:
		return nil, fmt.Errorf("unsupported API version: %d", labels.ApiVersion)
	}

	return &stats, nil
}

func (manager *RoomManagerCtx) Start(ctx context.Context, id string) error {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	return manager.start(ctx, id)
}

func (manager *RoomManagerCtx) start(ctx context.Context, id string) error {
	return manager.startWithProfile(ctx, id, false)
}

// Live clones require a complete buffered-state replay. Ordinary deployments
// must stay available even if their optional checkpoint cannot be replayed.
func (manager *RoomManagerCtx) startWithProfile(ctx context.Context, id string, requireCheckpoint bool) error {
	registry, err := manager.reconcileProfiles(ctx)
	if err != nil {
		return err
	}
	container, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return err
	}
	profile := profileForContainer(registry, container.Config.Labels, container.Mounts, manager.config.StorageExternal)
	if profile != nil && profile.RoomID != container.ID[:12] {
		return types.ErrProfileInUse
	}
	if container.State.Paused {
		return manager.client.ContainerUnpause(ctx, id)
	}
	if container.State.Running {
		return nil
	}
	if err := manager.client.ContainerStart(ctx, id, dockerContainer.StartOptions{}); err != nil {
		return err
	}
	if err := manager.restoreProfile(ctx, id, profile); err != nil {
		if requireCheckpoint {
			return fmt.Errorf("restore persistent profile identity: %w", err)
		}
		// Mounted profile files remain the primary durable identity. A buffered
		// state supplement must not terminate an otherwise healthy browser.
		// restoreProfile retains its private checkpoint on failure for recovery.
		manager.logger.Warn().Str("id", id).Err(err).
			Msg("persistent profile checkpoint restoration failed; deployment remains running and checkpoint retained")
	}
	return nil
}

func (manager *RoomManagerCtx) Stop(ctx context.Context, id string) error {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	if _, err := manager.reconcileProfiles(ctx); err != nil {
		return err
	}
	return manager.stop(ctx, id)
}
func (manager *RoomManagerCtx) stop(ctx context.Context, id string) error {
	container, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return err
	}
	profile, err := manager.containerProfile(container)
	if err != nil {
		return err
	}
	if err := manager.checkpointProfile(ctx, container, profile); err != nil {
		return err
	}
	if container.State.Paused {
		if err := manager.client.ContainerUnpause(ctx, id); err != nil {
			return err
		}
	}
	return manager.client.ContainerStop(ctx, id, dockerContainer.StopOptions{Signal: "SIGTERM", Timeout: &manager.config.StopTimeoutSec})
}
func (manager *RoomManagerCtx) Restart(ctx context.Context, id string) error {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	if _, err := manager.reconcileProfiles(ctx); err != nil {
		return err
	}
	if err := manager.stop(ctx, id); err != nil {
		return err
	}
	return manager.start(ctx, id)
}

func (manager *RoomManagerCtx) Pause(ctx context.Context, id string) error {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	_, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return err
	}

	// Pause the actual container
	return manager.client.ContainerPause(ctx, id)
}

// events

func (manager *RoomManagerCtx) EventsLoopStart() {
	manager.lifecycle.Lock()
	_, err := manager.reconcileProfiles(context.Background())
	manager.lifecycle.Unlock()
	if err != nil {
		manager.logger.Error().Err(err).Msg("cannot reconcile persistent profiles")
	}
	if err := manager.ReconcileResources(context.Background()); err != nil {
		manager.logger.Error().Err(err).Msg("cannot reconcile default room resource quotas")
	}
	manager.events.Start()
	manager.startIdleLoop()
}

func (manager *RoomManagerCtx) EventsLoopStop() error {
	manager.stopIdleLoop()
	return manager.events.Shutdown()
}

func (manager *RoomManagerCtx) Events(ctx context.Context) (<-chan types.RoomEvent, <-chan error) {
	return manager.events.Events(ctx)
}

// Recreate holds the same lifecycle lock across release and rebinding, so another
// request cannot claim the profile between removing and replacing a deployment.
func (manager *RoomManagerCtx) Recreate(ctx context.Context, id string, settings types.RoomSettings, start bool) (*types.RoomEntry, error) {
	manager.lifecycle.Lock()
	defer manager.lifecycle.Unlock()
	if err := manager.ValidateSettings(ctx, settings); err != nil {
		return nil, err
	}
	registry, err := manager.reconcileProfiles(ctx)
	if err != nil {
		return nil, err
	}
	source, err := manager.inspectContainer(ctx, id)
	if err != nil {
		return nil, err
	}
	if settings.CloneProfile {
		return nil, fmt.Errorf("%w: clone_profile is not supported during recreate", types.ErrInvalidRoomSettings)
	}
	if settings.ProfileID != "" {
		profile := findProfile(registry, settings.ProfileID)
		if profile == nil {
			return nil, types.ErrProfileNotFound
		}
		if profile.RoomID != "" && profile.RoomID != source.ID[:12] {
			return nil, types.ErrProfileInUse
		}
	}
	if err := manager.remove(ctx, id); err != nil {
		return nil, err
	}
	replacement, err := manager.create(ctx, settings, "")
	if err != nil {
		return nil, err
	}
	if start {
		if err := manager.start(ctx, replacement); err != nil {
			return nil, err
		}
	}
	return manager.GetEntry(ctx, replacement)
}
