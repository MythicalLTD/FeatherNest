// Package manager owns the lifecycle of database instances: it ties the
// store, port pool, volumes, Docker and engines together.
package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apex/log"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	"github.com/google/uuid"

	"github.com/mythicalltd/feathernest/internal/backup"
	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/engine"
	"github.com/mythicalltd/feathernest/internal/ports"
	"github.com/mythicalltd/feathernest/internal/store"
	"github.com/mythicalltd/feathernest/internal/volume"
)

// Errors the API maps to HTTP status codes.
var (
	ErrBusy       = errors.New("another operation is running on this instance")
	ErrNotRunning = errors.New("the instance is not running")
	ErrInvalid    = errors.New("invalid request")
	ErrConflict   = errors.New("conflict")
	ErrCapacity   = errors.New("node is at capacity")
)

// Invalid wraps a validation message so the API answers 422.
func Invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Manager is the central service.
type Manager struct {
	cfg     *config.Configuration
	Docker  *docker.Client
	store   *store.Store
	ports   *ports.Pool
	volumes *volume.Manager
	backups *backup.Store

	locksMu sync.Mutex
	locks   map[string]*sync.Mutex

	statsMu sync.RWMutex
	stats   map[string]Stats

	// ReadyTimeout bounds how long create waits for the engine to accept
	// connections.
	ReadyTimeout time.Duration
}

// New builds a manager from configuration.
func New(cfg *config.Configuration) (*Manager, error) {
	d, err := docker.New(cfg.Docker.Socket)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	st, err := store.Open(filepath.Join(cfg.System.DataDirectory, "instances"))
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	vm, err := volume.New(cfg.System.VolumeDirectory, cfg.System.QuotaMode)
	if err != nil {
		return nil, fmt.Errorf("volumes: %w", err)
	}
	bs, err := backup.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("backups: %w", err)
	}
	return &Manager{
		cfg:          cfg,
		Docker:       d,
		store:        st,
		ports:        ports.New(cfg.Ports.Start, cfg.Ports.End, cfg.Ports.BindAddress),
		volumes:      vm,
		backups:      bs,
		locks:        map[string]*sync.Mutex{},
		stats:        map[string]Stats{},
		ReadyTimeout: 3 * time.Minute,
	}, nil
}

// Config returns the active configuration.
func (m *Manager) Config() *config.Configuration { return m.cfg }

// Store exposes the instance store (read-only use).
func (m *Manager) Store() *store.Store { return m.store }

// Volumes exposes the volume manager.
func (m *Manager) Volumes() *volume.Manager { return m.volumes }

// PortPoolSize returns the pool size.
func (m *Manager) PortPoolSize() int { return m.ports.Size() }

func (m *Manager) lock(id string) (unlock func(), ok bool) {
	m.locksMu.Lock()
	mu, exists := m.locks[id]
	if !exists {
		mu = &sync.Mutex{}
		m.locks[id] = mu
	}
	m.locksMu.Unlock()
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

func (m *Manager) containerName(id string) string { return m.cfg.Docker.ContainerPrefix + id }

func (m *Manager) host(inst *store.Instance) engine.Host {
	return engine.Host{
		Docker:      m.Docker,
		ContainerID: m.containerName(inst.ID),
		DataPath:    m.volumes.DataPath(inst.ID),
		ConfigPath:  m.volumes.ConfigPath(inst.ID),
		Stop:        func(ctx context.Context) error { return m.stopContainer(ctx, inst.ID, 30) },
		Start: func(ctx context.Context) error {
			if err := m.Docker.ContainerStart(ctx, m.containerName(inst.ID), container.StartOptions{}); err != nil {
				return err
			}
			return m.waitReady(ctx, inst)
		},
	}
}

// Boot prepares networks and brings stored instances back in line with
// Docker after a restart of the agent or the host.
func (m *Manager) Boot(ctx context.Context) error {
	if _, err := m.Docker.Ping(ctx); err != nil {
		return fmt.Errorf("docker is not reachable: %w", err)
	}
	if err := m.Docker.EnsureNetwork(ctx, m.cfg.Docker.Network, false); err != nil {
		return fmt.Errorf("network %s: %w", m.cfg.Docker.Network, err)
	}
	if m.cfg.Docker.PrivateNetwork != "" {
		if err := m.Docker.EnsureNetwork(ctx, m.cfg.Docker.PrivateNetwork, false); err != nil {
			return fmt.Errorf("network %s: %w", m.cfg.Docker.PrivateNetwork, err)
		}
	}
	for _, inst := range m.store.List("") {
		l := log.WithField("instance", inst.ID)
		switch inst.State {
		case store.StateCreating, store.StateDeleting, store.StateRestoring:
			// The agent died mid-operation; leave the record for an operator
			// or the panel to retry or delete.
			_, _ = m.store.Update(inst.ID, func(i *store.Instance) error {
				i.StateReason = "interrupted while " + i.State
				if i.State == store.StateRestoring {
					i.State = store.StateStopped
				} else {
					i.State = store.StateError
				}
				return nil
			})
			l.Warn("instance was interrupted mid-operation")
			continue
		}
		if err := m.volumes.Mount(ctx, inst.ID); err != nil {
			l.WithError(err).Error("could not mount volume")
			continue
		}
		if _, err := m.Docker.ContainerInspect(ctx, m.containerName(inst.ID)); client.IsErrNotFound(err) {
			l.Info("container missing, recreating it from the stored definition")
			if err := m.createContainer(ctx, inst); err != nil {
				l.WithError(err).Error("could not recreate container")
				continue
			}
			if inst.State == store.StateRunning {
				if err := m.Docker.ContainerStart(ctx, m.containerName(inst.ID), container.StartOptions{}); err != nil {
					l.WithError(err).Error("could not start recreated container")
				}
			}
		} else if err == nil && inst.State == store.StateRunning {
			// Restart policy normally handles this; make sure anyway.
			_ = m.Docker.ContainerStart(ctx, m.containerName(inst.ID), container.StartOptions{})
		}
	}
	return nil
}

// CreateRequest is the body of POST /api/instances.
type CreateRequest struct {
	ID         string        `json:"id"`
	ServerUUID string        `json:"server_uuid"`
	Name       string        `json:"name"`
	Engine     string        `json:"engine"`
	Image      string        `json:"image"`
	Database   string        `json:"database"`
	Username   string        `json:"username"`
	Password   string        `json:"password"`
	Port       int           `json:"port"`
	Exposure   string        `json:"exposure"`
	Limits     config.Limits `json:"limits"`
}

func (m *Manager) prepare(req CreateRequest) (*store.Instance, engine.Engine, error) {
	if !config.IsKnownEngine(req.Engine) {
		return nil, nil, Invalid("engine must be one of %s", strings.Join(config.AllEngines, ", "))
	}
	eng, err := engine.Get(req.Engine)
	if err != nil {
		return nil, nil, Invalid("%v", err)
	}
	img, err := m.cfg.ResolveImage(req.Engine, req.Image)
	if err != nil {
		return nil, nil, Invalid("%v", err)
	}
	if req.ID == "" {
		req.ID = uuid.NewString()
	}
	req.ID = strings.ToLower(req.ID)
	if !store.ValidID(req.ID) {
		return nil, nil, Invalid("id must be 1-63 characters of a-z, 0-9 and dashes")
	}
	if m.store.Exists(req.ID) {
		return nil, nil, fmt.Errorf("%w: instance %s already exists", ErrConflict, req.ID)
	}
	if max := m.cfg.Limits.MaxInstances; max > 0 && m.store.Count() >= max {
		return nil, nil, fmt.Errorf("%w: this node hosts the maximum of %d instances", ErrCapacity, max)
	}
	limits, err := m.cfg.ClampLimits(req.Limits)
	if err != nil {
		return nil, nil, Invalid("%v", err)
	}
	inst := &store.Instance{
		ID:         req.ID,
		ServerUUID: req.ServerUUID,
		Name:       req.Name,
		Engine:     req.Engine,
		Image:      img,
		Limits:     limits,
		State:      store.StateCreating,
		CreatedAt:  time.Now().UTC(),
		Backups:    []store.Backup{},
	}
	switch {
	case req.Engine == config.EngineRedis:
		inst.Database = "0"
	case req.Database == "":
		inst.Database = engine.IdentifierFromID("db_", req.ID)
	case !engine.ValidIdentifier(req.Database):
		return nil, nil, Invalid("database must start with a letter or underscore and contain only letters, digits and underscores (max 32)")
	default:
		inst.Database = req.Database
	}
	switch {
	case req.Engine == config.EngineRedis:
		inst.Username = "default"
	case req.Username == "":
		inst.Username = eng.DefaultUsername(inst)
	case !engine.ValidIdentifier(req.Username) || strings.EqualFold(req.Username, "root") || strings.EqualFold(req.Username, "feathernest"):
		return nil, nil, Invalid("username is invalid or reserved")
	default:
		inst.Username = req.Username
	}
	if req.Password == "" {
		inst.Password = engine.Password(32)
	} else if !engine.ValidPassword(req.Password) {
		return nil, nil, Invalid("password must be 12-128 characters of letters, digits and ._~+=-")
	} else {
		inst.Password = req.Password
	}
	inst.RootPassword = engine.Password(40)
	switch req.Exposure {
	case "", store.ExposurePublic:
		inst.Exposure = store.ExposurePublic
	case store.ExposurePrivate:
		if m.cfg.Docker.PrivateNetwork == "" {
			return nil, nil, Invalid("private exposure needs docker.private_network to be configured on this node")
		}
		inst.Exposure = store.ExposurePrivate
	default:
		return nil, nil, Invalid("exposure must be public or private")
	}
	return inst, eng, nil
}

// Create provisions a new instance. When wait is false it returns as soon as
// the record exists and finishes in the background.
func (m *Manager) Create(ctx context.Context, req CreateRequest, wait bool) (*store.Instance, error) {
	inst, _, err := m.prepare(req)
	if err != nil {
		return nil, err
	}
	if inst.Exposure == store.ExposurePublic {
		used := m.store.UsedPorts()
		if req.Port != 0 {
			if err := m.ports.Claim(req.Port, used); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrConflict, err)
			}
			inst.Port = req.Port
		} else {
			p, err := m.ports.Allocate(used)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrCapacity, err)
			}
			inst.Port = p
		}
		defer m.ports.Release(inst.Port)
	}
	unlock, _ := m.lock(inst.ID)
	if err := m.store.Put(inst); err != nil {
		unlock()
		return nil, err
	}
	run := func(ctx context.Context) error {
		defer unlock()
		err := m.provision(ctx, inst)
		if err != nil {
			log.WithField("instance", inst.ID).WithError(err).Error("provisioning failed, rolling back")
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_ = m.removeContainer(cctx, inst.ID)
			_ = m.volumes.Remove(cctx, inst.ID)
			if wait {
				_ = m.store.Delete(inst.ID)
			} else {
				_, _ = m.store.Update(inst.ID, func(i *store.Instance) error {
					i.State = store.StateError
					i.StateReason = err.Error()
					return nil
				})
			}
		}
		return err
	}
	if !wait {
		go func() {
			bctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			_ = run(bctx)
		}()
		return inst.Clone(), nil
	}
	if err := run(ctx); err != nil {
		return nil, err
	}
	return m.store.Get(inst.ID)
}

func (m *Manager) provision(ctx context.Context, inst *store.Instance) error {
	if err := m.volumes.Create(ctx, inst.ID, m.diskForVolume(inst)); err != nil {
		return fmt.Errorf("volume: %w", err)
	}
	if err := m.Docker.EnsureImage(ctx, inst.Image, m.cfg.Docker.PullOnCreate); err != nil {
		return err
	}
	if err := m.createContainer(ctx, inst); err != nil {
		return err
	}
	if err := m.Docker.ContainerStart(ctx, m.containerName(inst.ID), container.StartOptions{}); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	if err := m.waitReady(ctx, inst); err != nil {
		return err
	}
	_, err := m.store.Update(inst.ID, func(i *store.Instance) error {
		i.State = store.StateRunning
		i.StateReason = ""
		return nil
	})
	log.WithField("instance", inst.ID).WithField("engine", inst.Engine).Info("instance created")
	return err
}

func (m *Manager) diskForVolume(inst *store.Instance) int64 {
	if m.cfg.System.QuotaMode != config.QuotaLoop {
		return 0
	}
	return inst.Limits.Disk
}

func (m *Manager) writeFiles(inst *store.Instance, eng engine.Engine) ([]string, error) {
	var binds []string
	dir := m.volumes.ConfigPath(inst.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	for _, f := range eng.Files(inst) {
		p := filepath.Join(dir, f.Name)
		// Write in place (no rename) so existing bind mounts see the change.
		fh, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(f.Mode))
		if err != nil {
			return nil, err
		}
		if _, err := fh.WriteString(f.Content); err != nil {
			fh.Close()
			return nil, err
		}
		if err := fh.Close(); err != nil {
			return nil, err
		}
		_ = os.Chmod(p, os.FileMode(f.Mode))
		binds = append(binds, p+":"+f.Target+":ro")
	}
	return binds, nil
}

func (m *Manager) resources(l config.Limits) container.Resources {
	r := container.Resources{}
	if l.CPU > 0 {
		r.NanoCPUs = int64(l.CPU) * 10_000_000
	}
	if l.Memory > 0 {
		r.Memory = l.Memory * 1024 * 1024
		r.MemorySwap = r.Memory
		r.MemoryReservation = r.Memory / 2
	}
	if l.Pids > 0 {
		p := l.Pids
		r.PidsLimit = &p
	}
	return r
}

func (m *Manager) createContainer(ctx context.Context, inst *store.Instance) error {
	eng, err := engine.Get(inst.Engine)
	if err != nil {
		return err
	}
	if err := m.Docker.EnsureImage(ctx, inst.Image, false); err != nil {
		return err
	}
	binds, err := m.writeFiles(inst, eng)
	if err != nil {
		return fmt.Errorf("config files: %w", err)
	}
	binds = append([]string{m.volumes.DataPath(inst.ID) + ":" + eng.DataMount()}, binds...)

	cport := nat.Port(strconv.Itoa(eng.ContainerPort()) + "/tcp")
	cfg := &container.Config{
		Image:        inst.Image,
		Env:          eng.Env(inst),
		Cmd:          eng.Cmd(inst),
		Hostname:     "nest-" + shortID(inst.ID),
		ExposedPorts: nat.PortSet{cport: struct{}{}},
		Healthcheck:  eng.Healthcheck(inst),
		Labels: map[string]string{
			docker.LabelManaged:  "true",
			docker.LabelInstance: inst.ID,
			docker.LabelServer:   inst.ServerUUID,
			docker.LabelEngine:   inst.Engine,
		},
	}
	netName := m.cfg.Docker.Network
	hc := &container.HostConfig{
		Binds:         binds,
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Resources:     m.resources(inst.Limits),
		LogConfig: container.LogConfig{Type: "json-file", Config: map[string]string{
			"max-size": "10m", "max-file": "3",
		}},
		SecurityOpt: []string{"no-new-privileges:true"},
		Init:        boolPtr(false),
	}
	if inst.Exposure == store.ExposurePrivate {
		netName = m.cfg.Docker.PrivateNetwork
	} else {
		hc.PortBindings = nat.PortMap{cport: []nat.PortBinding{{HostIP: m.cfg.Ports.BindAddress, HostPort: strconv.Itoa(inst.Port)}}}
	}
	nc := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		netName: {Aliases: []string{"nest-" + shortID(inst.ID)}},
	}}
	res, err := m.Docker.ContainerCreate(ctx, cfg, hc, nc, nil, m.containerName(inst.ID))
	if err != nil {
		return fmt.Errorf("create container: %w", err)
	}
	_, err = m.store.Update(inst.ID, func(i *store.Instance) error {
		i.ContainerID = res.ID
		return nil
	})
	return err
}

func boolPtr(b bool) *bool { return &b }

func shortID(id string) string {
	id = strings.ReplaceAll(id, "-", "")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// waitReady waits for the container to report healthy and then checks the
// client credentials work.
func (m *Manager) waitReady(ctx context.Context, inst *store.Instance) error {
	eng, err := engine.Get(inst.Engine)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, m.ReadyTimeout)
	defer cancel()
	name := m.containerName(inst.ID)
	var lastErr error
	for {
		info, err := m.Docker.ContainerInspect(ctx, name)
		if err != nil {
			return err
		}
		if info.State != nil {
			if !info.State.Running && info.State.Status == "exited" {
				return fmt.Errorf("container exited with code %d: %s", info.State.ExitCode, m.tailLogs(name))
			}
			healthy := info.State.Health == nil || info.State.Health.Status == "healthy"
			if info.State.Running && healthy {
				if lastErr = eng.Ping(ctx, m.host(inst), inst); lastErr == nil {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("instance did not become ready: %w", lastErr)
			}
			return fmt.Errorf("instance did not become ready in %s: %s", m.ReadyTimeout, m.tailLogs(name))
		case <-time.After(time.Second):
		}
	}
}

func (m *Manager) tailLogs(name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var b strings.Builder
	if err := m.StreamLogs(ctx, name, "20", false, &b); err != nil {
		return "(no logs)"
	}
	s := strings.TrimSpace(b.String())
	if len(s) > 2000 {
		s = s[len(s)-2000:]
	}
	return s
}

// Get returns one instance.
func (m *Manager) Get(id string) (*store.Instance, error) { return m.store.Get(id) }

// List returns all instances, optionally for one server.
func (m *Manager) List(server string) []*store.Instance { return m.store.List(server) }

func (m *Manager) stopContainer(ctx context.Context, id string, timeout int) error {
	err := m.Docker.ContainerStop(ctx, m.containerName(id), container.StopOptions{Timeout: &timeout})
	if client.IsErrNotFound(err) {
		return nil
	}
	return err
}

func (m *Manager) removeContainer(ctx context.Context, id string) error {
	err := m.Docker.ContainerRemove(ctx, m.containerName(id), container.RemoveOptions{Force: true, RemoveVolumes: true})
	if client.IsErrNotFound(err) {
		return nil
	}
	return err
}

// Power runs start, stop, restart or kill.
func (m *Manager) Power(ctx context.Context, id, action string) (*store.Instance, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	unlock, ok := m.lock(id)
	if !ok {
		return nil, ErrBusy
	}
	defer unlock()
	name := m.containerName(id)
	desired := inst.State
	switch action {
	case "start":
		if inst.State == store.StateOverQuota {
			if used, _, err := m.volumes.Usage(id); err == nil && inst.Limits.Disk > 0 && int64(used) >= inst.Limits.Disk*1024*1024 {
				return nil, fmt.Errorf("%w: the instance is still over its disk limit", ErrConflict)
			}
		}
		if err := m.Docker.ContainerStart(ctx, name, container.StartOptions{}); err != nil {
			return nil, err
		}
		if err := m.waitReady(ctx, inst); err != nil {
			return nil, err
		}
		desired = store.StateRunning
	case "stop":
		if err := m.stopContainer(ctx, id, 30); err != nil {
			return nil, err
		}
		desired = store.StateStopped
	case "restart":
		t := 30
		if err := m.Docker.ContainerRestart(ctx, name, container.StopOptions{Timeout: &t}); err != nil {
			return nil, err
		}
		if err := m.waitReady(ctx, inst); err != nil {
			return nil, err
		}
		desired = store.StateRunning
	case "kill":
		if err := m.Docker.ContainerKill(ctx, name, "SIGKILL"); err != nil && !strings.Contains(err.Error(), "is not running") {
			return nil, err
		}
		desired = store.StateStopped
	default:
		return nil, Invalid("action must be start, stop, restart or kill")
	}
	return m.store.Update(id, func(i *store.Instance) error {
		i.State = desired
		i.StateReason = ""
		return nil
	})
}

func (m *Manager) requireRunning(ctx context.Context, id string) error {
	info, err := m.Docker.ContainerInspect(ctx, m.containerName(id))
	if err != nil {
		if client.IsErrNotFound(err) {
			return ErrNotRunning
		}
		return err
	}
	if info.State == nil || !info.State.Running {
		return ErrNotRunning
	}
	return nil
}

// RotatePassword sets a new client password. An empty password generates one.
func (m *Manager) RotatePassword(ctx context.Context, id, password string) (*store.Instance, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	if password == "" {
		password = engine.Password(32)
	} else if !engine.ValidPassword(password) {
		return nil, Invalid("password must be 12-128 characters of letters, digits and ._~+=-")
	}
	unlock, ok := m.lock(id)
	if !ok {
		return nil, ErrBusy
	}
	defer unlock()
	if err := m.requireRunning(ctx, id); err != nil {
		return nil, err
	}
	eng, _ := engine.Get(inst.Engine)
	rewrite, err := eng.RotatePassword(ctx, m.host(inst), inst, password)
	if err != nil {
		return nil, fmt.Errorf("rotate password: %w", err)
	}
	updated, err := m.store.Update(id, func(i *store.Instance) error {
		i.Password = password
		return nil
	})
	if err != nil {
		return nil, err
	}
	if rewrite {
		if _, err := m.writeFiles(updated, eng); err != nil {
			return nil, fmt.Errorf("password changed but config could not be saved: %w", err)
		}
	}
	if err := eng.Ping(ctx, m.host(updated), updated); err != nil {
		return nil, fmt.Errorf("password changed but the new credential does not work: %w", err)
	}
	log.WithField("instance", id).Info("password rotated")
	return updated, nil
}

// UpdateRequest is the body of PATCH /api/instances/{id}.
type UpdateRequest struct {
	Name   *string        `json:"name"`
	Limits *config.Limits `json:"limits"`
	Image  *string        `json:"image"`
}

// Update changes limits, the display name or the image. Memory and image
// changes recreate the container (data stays on the volume) because the
// engines size their caches from the memory limit at start.
func (m *Manager) Update(ctx context.Context, id string, req UpdateRequest) (*store.Instance, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	unlock, ok := m.lock(id)
	if !ok {
		return nil, ErrBusy
	}
	defer unlock()
	next := inst.Clone()
	if req.Name != nil {
		next.Name = *req.Name
	}
	if req.Image != nil && *req.Image != inst.Image {
		img, err := m.cfg.ResolveImage(inst.Engine, *req.Image)
		if err != nil {
			return nil, Invalid("%v", err)
		}
		next.Image = img
	}
	if req.Limits != nil {
		l, err := m.cfg.ClampLimits(*req.Limits)
		if err != nil {
			return nil, Invalid("%v", err)
		}
		next.Limits = l
	}
	if next.Limits.Disk != inst.Limits.Disk && m.volumes.HasImage(id) {
		if next.Limits.Disk < inst.Limits.Disk {
			return nil, Invalid("disk limit can only be increased on this node")
		}
		if err := m.volumes.Resize(ctx, id, next.Limits.Disk); err != nil {
			log.WithField("instance", id).WithError(err).Warn("online resize failed, resizing offline")
			wasRunning := m.requireRunning(ctx, id) == nil
			if err := m.stopContainer(ctx, id, 30); err != nil {
				return nil, err
			}
			if err := m.volumes.ResizeOffline(ctx, id, next.Limits.Disk); err != nil {
				return nil, fmt.Errorf("resize volume: %w", err)
			}
			if wasRunning {
				if err := m.Docker.ContainerStart(ctx, m.containerName(id), container.StartOptions{}); err != nil {
					return nil, err
				}
			}
		}
	}
	recreate := next.Image != inst.Image || next.Limits.Memory != inst.Limits.Memory
	if _, err := m.store.Update(id, func(i *store.Instance) error {
		i.Name, i.Image, i.Limits = next.Name, next.Image, next.Limits
		return nil
	}); err != nil {
		return nil, err
	}
	if recreate {
		running := m.requireRunning(ctx, id) == nil
		if err := m.stopContainer(ctx, id, 30); err != nil {
			return nil, err
		}
		if err := m.removeContainer(ctx, id); err != nil {
			return nil, err
		}
		if err := m.createContainer(ctx, next); err != nil {
			return nil, err
		}
		if running {
			if err := m.Docker.ContainerStart(ctx, m.containerName(id), container.StartOptions{}); err != nil {
				return nil, err
			}
			if err := m.waitReady(ctx, next); err != nil {
				return nil, err
			}
		}
	} else if req.Limits != nil {
		if _, err := m.Docker.ContainerUpdate(ctx, m.containerName(id), container.UpdateConfig{Resources: m.resources(next.Limits)}); err != nil {
			return nil, fmt.Errorf("update container resources: %w", err)
		}
	}
	return m.store.Get(id)
}

// Delete removes the container, the volume and (unless keepBackups) every
// backup of the instance.
func (m *Manager) Delete(ctx context.Context, id string, keepBackups bool) error {
	if _, err := m.store.Get(id); err != nil {
		return err
	}
	unlock, ok := m.lock(id)
	if !ok {
		return ErrBusy
	}
	defer unlock()
	if _, err := m.store.Update(id, func(i *store.Instance) error { i.State = store.StateDeleting; return nil }); err != nil {
		return err
	}
	if err := m.removeContainer(ctx, id); err != nil {
		return fmt.Errorf("remove container: %w", err)
	}
	if err := m.volumes.Remove(ctx, id); err != nil {
		return fmt.Errorf("remove volume: %w", err)
	}
	if !keepBackups {
		if err := m.backups.DeleteAll(ctx, id); err != nil {
			return fmt.Errorf("remove backups: %w", err)
		}
	}
	m.statsMu.Lock()
	delete(m.stats, id)
	m.statsMu.Unlock()
	m.locksMu.Lock()
	delete(m.locks, id)
	m.locksMu.Unlock()
	if err := m.store.Delete(id); err != nil {
		return err
	}
	log.WithField("instance", id).Info("instance deleted")
	return nil
}

// DeleteServer removes every instance that belongs to a server.
func (m *Manager) DeleteServer(ctx context.Context, server string, keepBackups bool) ([]string, error) {
	var deleted []string
	var errs []error
	for _, inst := range m.store.List(server) {
		if err := m.Delete(ctx, inst.ID, keepBackups); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", inst.ID, err))
			continue
		}
		deleted = append(deleted, inst.ID)
	}
	return deleted, errors.Join(errs...)
}

// Connection describes how a client reaches an instance.
type Connection struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
	Username string `json:"username"`
	Password string `json:"password"`
	URI      string `json:"uri"`
	// InternalHost is the alias reachable from other containers on the
	// instance's Docker network.
	InternalHost string `json:"internal_host"`
	InternalPort int    `json:"internal_port"`
	InternalURI  string `json:"internal_uri"`
}

// ConnectionFor builds the connection details of an instance.
func (m *Manager) ConnectionFor(inst *store.Instance) Connection {
	eng, _ := engine.Get(inst.Engine)
	c := Connection{
		Database:     inst.Database,
		Username:     inst.Username,
		Password:     inst.Password,
		InternalHost: "nest-" + shortID(inst.ID),
		InternalPort: eng.ContainerPort(),
	}
	c.InternalURI = eng.URI(inst, c.InternalHost, c.InternalPort)
	if inst.Exposure == store.ExposurePublic {
		c.Host = m.cfg.PublicHost()
		c.Port = inst.Port
		c.URI = eng.URI(inst, c.Host, c.Port)
	} else {
		c.Host, c.Port, c.URI = c.InternalHost, c.InternalPort, c.InternalURI
	}
	return c
}
