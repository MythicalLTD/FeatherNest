package manager

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"time"

	"github.com/apex/log"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/store"
)

// Stats is a resource sample for one instance.
type Stats struct {
	Status      string    `json:"status"` // docker status: running, exited, ...
	Health      string    `json:"health"` // healthy, unhealthy, starting or none
	CPUPercent  float64   `json:"cpu_percent"`
	MemoryBytes uint64    `json:"memory_bytes"`
	MemoryLimit uint64    `json:"memory_limit_bytes"`
	DiskBytes   uint64    `json:"disk_bytes"`
	DiskLimit   uint64    `json:"disk_limit_bytes"`
	NetRxBytes  uint64    `json:"network_rx_bytes"`
	NetTxBytes  uint64    `json:"network_tx_bytes"`
	Uptime      int64     `json:"uptime_seconds"`
	SampledAt   time.Time `json:"sampled_at"`
}

// Sample reads live resource usage for an instance.
func (m *Manager) Sample(ctx context.Context, inst *store.Instance) Stats {
	s := Stats{Status: "missing", Health: "none", SampledAt: time.Now().UTC()}
	name := m.containerName(inst.ID)
	if used, total, err := m.volumes.Usage(inst.ID); err == nil {
		s.DiskBytes = used
		s.DiskLimit = total
		if s.DiskLimit == 0 && inst.Limits.Disk > 0 {
			s.DiskLimit = uint64(inst.Limits.Disk) * 1024 * 1024
		}
	}
	info, err := m.Docker.ContainerInspect(ctx, name)
	if err != nil {
		return s
	}
	if info.State != nil {
		s.Status = info.State.Status
		if info.State.Health != nil {
			s.Health = info.State.Health.Status
		}
		if info.State.Running {
			if t, err := time.Parse(time.RFC3339Nano, info.State.StartedAt); err == nil {
				s.Uptime = int64(time.Since(t).Seconds())
			}
		}
	}
	if info.State == nil || !info.State.Running {
		return s
	}
	resp, err := m.Docker.ContainerStats(ctx, name, false)
	if err != nil {
		return s
	}
	defer resp.Body.Close()
	var v container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return s
	}
	cpuDelta := float64(v.CPUStats.CPUUsage.TotalUsage) - float64(v.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(v.CPUStats.SystemUsage) - float64(v.PreCPUStats.SystemUsage)
	cpus := float64(v.CPUStats.OnlineCPUs)
	if cpus == 0 {
		cpus = float64(len(v.CPUStats.CPUUsage.PercpuUsage))
	}
	if sysDelta > 0 && cpuDelta > 0 {
		s.CPUPercent = cpuDelta / sysDelta * cpus * 100
	}
	mem := v.MemoryStats.Usage
	// Page cache is reclaimable; report what `docker stats` shows.
	if c, ok := v.MemoryStats.Stats["inactive_file"]; ok && c < mem {
		mem -= c
	} else if c, ok := v.MemoryStats.Stats["total_inactive_file"]; ok && c < mem {
		mem -= c
	}
	s.MemoryBytes = mem
	s.MemoryLimit = v.MemoryStats.Limit
	for _, n := range v.Networks {
		s.NetRxBytes += n.RxBytes
		s.NetTxBytes += n.TxBytes
	}
	return s
}

// CachedStats returns the last background sample, or a fresh one when none
// exists or it is older than maxAge.
func (m *Manager) CachedStats(ctx context.Context, inst *store.Instance, maxAge time.Duration) Stats {
	m.statsMu.RLock()
	s, ok := m.stats[inst.ID]
	m.statsMu.RUnlock()
	if ok && time.Since(s.SampledAt) < maxAge {
		return s
	}
	s = m.Sample(ctx, inst)
	m.statsMu.Lock()
	m.stats[inst.ID] = s
	m.statsMu.Unlock()
	return s
}

// AllStats returns the cached samples.
func (m *Manager) AllStats() map[string]Stats {
	m.statsMu.RLock()
	defer m.statsMu.RUnlock()
	out := make(map[string]Stats, len(m.stats))
	for k, v := range m.stats {
		out[k] = v
	}
	return out
}

// RunSampler refreshes stats and enforces soft disk quotas until ctx ends.
func (m *Manager) RunSampler(ctx context.Context) {
	interval := time.Duration(m.cfg.Metrics.Interval) * time.Second
	quotaEvery := time.Duration(m.cfg.System.QuotaCheckInterval) * time.Second
	lastQuota := time.Time{}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		for _, inst := range m.store.List("") {
			if inst.State == store.StateCreating || inst.State == store.StateDeleting {
				continue
			}
			sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			s := m.Sample(sctx, inst)
			cancel()
			m.statsMu.Lock()
			m.stats[inst.ID] = s
			m.statsMu.Unlock()
		}
		if m.cfg.System.QuotaMode == config.QuotaSoft && time.Since(lastQuota) >= quotaEvery {
			lastQuota = time.Now()
			m.enforceSoftQuotas(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Manager) enforceSoftQuotas(ctx context.Context) {
	for _, inst := range m.store.List("") {
		if inst.State != store.StateRunning || inst.Limits.Disk <= 0 {
			continue
		}
		used, _, err := m.volumes.Usage(inst.ID)
		if err != nil || int64(used) < inst.Limits.Disk*1024*1024 {
			continue
		}
		unlock, ok := m.lock(inst.ID)
		if !ok {
			continue
		}
		l := log.WithField("instance", inst.ID)
		l.WithField("used_mb", used/1024/1024).Warn("instance is over its disk limit, stopping it")
		if err := m.stopContainer(ctx, inst.ID, 30); err != nil {
			l.WithError(err).Error("could not stop over-quota instance")
		}
		_, _ = m.store.Update(inst.ID, func(i *store.Instance) error {
			i.State = store.StateOverQuota
			i.StateReason = "disk usage exceeded the limit of " + strconv.FormatInt(i.Limits.Disk, 10) + " MiB"
			return nil
		})
		unlock()
	}
}

// StreamLogs writes container logs to w. tail is a number or "all".
func (m *Manager) StreamLogs(ctx context.Context, containerName, tail string, follow bool, w io.Writer) error {
	rc, err := m.Docker.ContainerLogs(ctx, containerName, container.LogsOptions{
		ShowStdout: true, ShowStderr: true, Follow: follow, Tail: tail, Timestamps: true,
	})
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = stdcopy.StdCopy(w, w, rc)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Logs streams an instance's logs.
func (m *Manager) Logs(ctx context.Context, id, tail string, follow bool, w io.Writer) error {
	if _, err := m.store.Get(id); err != nil {
		return err
	}
	err := m.StreamLogs(ctx, m.containerName(id), tail, follow, w)
	if client.IsErrNotFound(err) {
		return ErrNotRunning
	}
	return err
}
