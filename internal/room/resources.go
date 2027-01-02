package room

import (
	"context"
	"strings"

	dockerContainer "github.com/docker/docker/api/types/container"

	"github.com/m1k1o/neko-rooms/internal/config"
	"github.com/m1k1o/neko-rooms/internal/types"
)

func hasLiveUpdateDefaults(defaults config.DefaultResources) bool {
	return defaults.Memory > 0 ||
		defaults.MemoryReservation > 0 ||
		defaults.MemorySwap != 0 ||
		defaults.NanoCPUs > 0 ||
		defaults.CPUShares > 0 ||
		defaults.PidsLimit > 0
}

// applyDefaultResources fills unset resource fields on a room creation/recreate
// request from server-wide defaults without overriding explicit non-zero values.
func applyDefaultResources(res types.RoomResources, defaults config.DefaultResources) types.RoomResources {
	if res.Memory == 0 && defaults.Memory > 0 {
		res.Memory = defaults.Memory
	}
	if res.MemoryReservation == 0 && defaults.MemoryReservation > 0 {
		if res.Memory == 0 || defaults.MemoryReservation < res.Memory {
			res.MemoryReservation = defaults.MemoryReservation
		}
	}
	if res.MemorySwap == 0 {
		if defaults.MemorySwap != 0 {
			if res.Memory == 0 || defaults.MemorySwap == -1 || defaults.MemorySwap >= res.Memory {
				res.MemorySwap = defaults.MemorySwap
			} else {
				res.MemorySwap = res.Memory
			}
		} else if res.Memory > 0 {
			// Explicitly disable swap when a memory cap is applied without a
			// higher swap override (avoids Docker defaulting swap to 2*Memory).
			res.MemorySwap = res.Memory
		}
	} else if res.Memory > 0 && res.MemorySwap > 0 && res.MemorySwap < res.Memory {
		res.MemorySwap = res.Memory
	}
	if res.NanoCPUs == 0 && defaults.NanoCPUs > 0 {
		res.NanoCPUs = defaults.NanoCPUs
	}
	if res.CPUShares == 0 && defaults.CPUShares > 0 {
		res.CPUShares = defaults.CPUShares
	}
	if res.PidsLimit == nil && defaults.PidsLimit > 0 {
		v := defaults.PidsLimit
		res.PidsLimit = &v
	}
	if res.ShmSize == 0 && defaults.ShmSize > 0 {
		res.ShmSize = defaults.ShmSize
	}
	if res.OomScoreAdj == nil && defaults.OomScoreAdj != 0 {
		v := defaults.OomScoreAdj
		res.OomScoreAdj = &v
	}
	return res
}

// ReconcileResources inspects every room container belonging to this Manager
// instance (running or stopped, including standalone rooms) and live-applies
// configured default quotas via Docker ContainerUpdate wherever the container
// is currently unlimited. Existing explicit non-zero limits are preserved.
func (manager *RoomManagerCtx) ReconcileResources(ctx context.Context) error {
	if manager.config == nil || !hasLiveUpdateDefaults(manager.config.DefaultResources) {
		return nil
	}
	defaults := manager.config.DefaultResources

	containers, err := manager.listContainers(ctx, nil)
	if err != nil {
		return err
	}

	for _, c := range containers {
		inspected, err := manager.client.ContainerInspect(ctx, c.ID)
		if err != nil {
			manager.logger.Warn().Str("id", c.ID[:min(12, len(c.ID))]).Err(err).
				Msg("reconcile resources: failed to inspect container")
			continue
		}
		if inspected.HostConfig == nil {
			continue
		}
		hc := inspected.HostConfig
		updateRes, applied := buildResourceUpdate(hc, defaults)
		if len(applied) == 0 {
			continue
		}

		roomID := inspected.ID[:min(12, len(inspected.ID))]
		containerName := strings.TrimPrefix(inspected.Name, "/")
		resp, err := manager.client.ContainerUpdate(ctx, inspected.ID, dockerContainer.UpdateConfig{
			Resources: updateRes,
		})
		if err != nil {
			manager.logger.Error().
				Str("id", roomID).
				Str("container", containerName).
				Strs("fields", applied).
				Err(err).
				Msg("reconcile resources: failed to apply default quotas via ContainerUpdate")
			continue
		}
		ev := manager.logger.Info().
			Str("id", roomID).
			Str("container", containerName).
			Strs("applied", applied).
			Int64("memory", updateRes.Memory).
			Int64("memory_reservation", updateRes.MemoryReservation).
			Int64("memory_swap", updateRes.MemorySwap).
			Int64("nano_cpus", updateRes.NanoCPUs).
			Int64("cpu_shares", updateRes.CPUShares)
		if updateRes.PidsLimit != nil {
			ev = ev.Int64("pids_limit", *updateRes.PidsLimit)
		}
		if len(resp.Warnings) > 0 {
			ev = ev.Strs("warnings", resp.Warnings)
		}
		ev.Msg("reconcile resources: applied default container quotas live")
	}

	return nil
}

func buildResourceUpdate(hc *dockerContainer.HostConfig, defaults config.DefaultResources) (dockerContainer.Resources, []string) {
	var update dockerContainer.Resources
	var applied []string

	targetMem := hc.Memory
	if hc.Memory == 0 && defaults.Memory > 0 {
		update.Memory = defaults.Memory
		targetMem = defaults.Memory
		applied = append(applied, "memory")

		if hc.MemorySwap == 0 {
			if defaults.MemorySwap != 0 && (defaults.MemorySwap == -1 || defaults.MemorySwap >= targetMem) {
				update.MemorySwap = defaults.MemorySwap
			} else {
				update.MemorySwap = targetMem
			}
			applied = append(applied, "memory_swap")
		}
	} else if hc.Memory > 0 && hc.MemorySwap == 0 && defaults.MemorySwap != 0 {
		if defaults.MemorySwap == -1 || defaults.MemorySwap >= hc.Memory {
			update.Memory = hc.Memory
			update.MemorySwap = defaults.MemorySwap
			applied = append(applied, "memory_swap")
		}
	}

	if hc.MemoryReservation == 0 && defaults.MemoryReservation > 0 {
		if targetMem == 0 || defaults.MemoryReservation < targetMem {
			update.MemoryReservation = defaults.MemoryReservation
			applied = append(applied, "memory_reservation")
		}
	}

	if hc.NanoCPUs == 0 && defaults.NanoCPUs > 0 {
		update.NanoCPUs = defaults.NanoCPUs
		applied = append(applied, "nano_cpus")
	}

	if hc.CPUShares == 0 && defaults.CPUShares > 0 {
		update.CPUShares = defaults.CPUShares
		applied = append(applied, "cpu_shares")
	}

	if (hc.PidsLimit == nil || *hc.PidsLimit <= 0) && defaults.PidsLimit > 0 {
		v := defaults.PidsLimit
		update.PidsLimit = &v
		applied = append(applied, "pids_limit")
	}

	return update, applied
}
