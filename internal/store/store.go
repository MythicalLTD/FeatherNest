// Package store persists instance records as one JSON file per instance.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mythicalltd/feathernest/internal/config"
)

// Instance states.
const (
	StateCreating   = "creating"
	StateRunning    = "running"
	StateStopped    = "stopped"
	StateRestoring  = "restoring"
	StateOverQuota  = "over_quota"
	StateError      = "error"
	StateDeleting   = "deleting"
	ExposurePublic  = "public"
	ExposurePrivate = "private"
)

// ErrNotFound is returned when an instance does not exist.
var ErrNotFound = errors.New("instance not found")

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidID reports whether id can be used as an instance identifier.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Backup describes one dump of an instance.
type Backup struct {
	ID        string    `json:"id"`
	Engine    string    `json:"engine"`
	Size      int64     `json:"size"`
	Checksum  string    `json:"checksum"`
	Location  string    `json:"location"` // local, s3 or both
	CreatedAt time.Time `json:"created_at"`
	// Completed is false while the dump is still being written.
	Completed bool   `json:"completed"`
	Error     string `json:"error,omitempty"`
}

// Instance is a single isolated database container.
type Instance struct {
	ID         string `json:"id"`
	ServerUUID string `json:"server_uuid,omitempty"`
	Name       string `json:"name,omitempty"`
	Engine     string `json:"engine"`
	Image      string `json:"image"`
	Database   string `json:"database"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	// RootPassword is the engine's administrative password. It never leaves
	// the agent.
	RootPassword string        `json:"root_password"`
	Port         int           `json:"port"`
	Exposure     string        `json:"exposure"`
	Limits       config.Limits `json:"limits"`
	ContainerID  string        `json:"container_id,omitempty"`
	State        string        `json:"state"`
	StateReason  string        `json:"state_reason,omitempty"`
	Backups      []Backup      `json:"backups"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// Clone returns a deep copy so callers can't mutate stored records.
func (i *Instance) Clone() *Instance {
	c := *i
	c.Backups = append([]Backup(nil), i.Backups...)
	return &c
}

// Store keeps instances in memory and mirrors them to disk.
type Store struct {
	mu        sync.RWMutex
	dir       string
	instances map[string]*Instance
}

// Open loads every instance file in dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, instances: map[string]*Instance{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var inst Instance
		if err := json.Unmarshal(b, &inst); err != nil {
			return nil, fmt.Errorf("parse %s: %w", e.Name(), err)
		}
		s.instances[inst.ID] = &inst
	}
	return s, nil
}

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".json") }

// Get returns a copy of an instance.
func (s *Store) Get(id string) (*Instance, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	inst, ok := s.instances[id]
	if !ok {
		return nil, ErrNotFound
	}
	return inst.Clone(), nil
}

// List returns copies of all instances sorted by creation time. When server
// is not empty only that server's instances are returned.
func (s *Store) List(server string) []*Instance {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Instance, 0, len(s.instances))
	for _, inst := range s.instances {
		if server != "" && inst.ServerUUID != server {
			continue
		}
		out = append(out, inst.Clone())
	}
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.Before(out[b].CreatedAt) })
	return out
}

// Count returns how many instances exist.
func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.instances)
}

// Exists reports whether id is taken.
func (s *Store) Exists(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.instances[id]
	return ok
}

// UsedPorts returns every host port held by an instance.
func (s *Store) UsedPorts() map[int]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	used := map[int]bool{}
	for _, inst := range s.instances {
		if inst.Port > 0 {
			used[inst.Port] = true
		}
	}
	return used
}

// Put saves a new or replaced instance.
func (s *Store) Put(inst *Instance) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst.UpdatedAt = time.Now().UTC()
	if err := s.write(inst); err != nil {
		return err
	}
	s.instances[inst.ID] = inst.Clone()
	return nil
}

// Update applies fn to the stored instance and saves the result.
func (s *Store) Update(id string, fn func(*Instance) error) (*Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.instances[id]
	if !ok {
		return nil, ErrNotFound
	}
	next := cur.Clone()
	if err := fn(next); err != nil {
		return nil, err
	}
	next.UpdatedAt = time.Now().UTC()
	if err := s.write(next); err != nil {
		return nil, err
	}
	s.instances[id] = next
	return next.Clone(), nil
}

// Delete removes an instance record.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.instances, id)
	if err := os.Remove(s.path(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *Store) write(inst *Instance) error {
	b, err := json.MarshalIndent(inst, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path(inst.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(inst.ID))
}
