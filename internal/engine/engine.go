// Package engine holds the per-database knowledge: environment, health
// checks, credentials rotation and dump/restore commands.
package engine

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"regexp"
	"strconv"

	"github.com/docker/docker/api/types/container"

	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/store"
)

// File is a generated config file bind-mounted read-only into the container.
type File struct {
	// Name is the file name inside the instance's host config directory.
	Name string
	// Target is the absolute path inside the container.
	Target  string
	Content string
	Mode    uint32
}

// Host gives engines access to the container and its volume.
type Host struct {
	Docker      *docker.Client
	ContainerID string
	// DataPath is the host directory mounted at Engine.DataMount().
	DataPath string
	// ConfigPath is the host directory holding the files from Engine.Files.
	ConfigPath string
	// Stop and Start control the container, for engines that can only
	// restore while stopped.
	Stop  func(ctx context.Context) error
	Start func(ctx context.Context) error
}

// Engine describes how to run and manage one database type.
type Engine interface {
	Name() string
	// Kind is "sql", "keyvalue" or "document".
	Kind() string
	ContainerPort() int
	DataMount() string
	Env(i *store.Instance) []string
	// Cmd overrides the image command; nil keeps the default.
	Cmd(i *store.Instance) []string
	Files(i *store.Instance) []File
	Healthcheck(i *store.Instance) *container.HealthConfig
	// Ping checks that the engine accepts the client credentials.
	Ping(ctx context.Context, h Host, i *store.Instance) error
	// RotatePassword changes the client password inside the running engine.
	// Engines that keep the password in a generated file return true for
	// rewriteFiles so the caller refreshes them.
	RotatePassword(ctx context.Context, h Host, i *store.Instance, newPassword string) (rewriteFiles bool, err error)
	// Backup writes an uncompressed dump to w.
	Backup(ctx context.Context, h Host, i *store.Instance, w io.Writer) error
	// Restore replaces the instance data with an uncompressed dump from r.
	Restore(ctx context.Context, h Host, i *store.Instance, r io.Reader) error
	// URI builds a connection string.
	URI(i *store.Instance, host string, port int) string
	// DefaultUsername is used when the create request does not name a user.
	DefaultUsername(i *store.Instance) string
	// DumpExtension is the file extension for this engine's dumps.
	DumpExtension() string
}

var registry = map[string]Engine{}

func register(e Engine) { registry[e.Name()] = e }

// Get returns the engine called name.
func Get(name string) (Engine, error) {
	e, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("unknown engine %q", name)
	}
	return e, nil
}

func init() {
	register(&mariadb{flavor: config.EngineMariaDB})
	register(&mariadb{flavor: config.EngineMySQL})
	register(&postgres{})
	register(&redis{})
	register(&mongodb{})
}

const passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

// Password returns a random password made of characters that never need
// quoting in SQL, shells or URIs.
func Password(n int) string {
	out := make([]byte, n)
	max := big.NewInt(int64(len(passwordAlphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		out[i] = passwordAlphabet[v.Int64()]
	}
	return string(out)
}

var (
	identPattern    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,31}$`)
	passwordPattern = regexp.MustCompile(`^[A-Za-z0-9._~+=-]{12,128}$`)
)

// ValidIdentifier reports whether s is safe as a database or user name.
func ValidIdentifier(s string) bool { return identPattern.MatchString(s) }

// ValidPassword reports whether a caller-supplied password is acceptable.
// The character set keeps passwords safe to embed in SQL and URIs.
func ValidPassword(s string) bool { return passwordPattern.MatchString(s) }

// IdentifierFromID makes a valid identifier out of an instance ID.
func IdentifierFromID(prefix, id string) string {
	clean := make([]byte, 0, len(id))
	for i := 0; i < len(id); i++ {
		ch := id[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9':
			clean = append(clean, ch)
		}
	}
	s := prefix + string(clean)
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

func userinfo(user, pass string) string {
	return url.UserPassword(user, pass).String()
}

func hostPort(host string, port int) string {
	if len(host) > 0 && host[0] != '[' && containsColon(host) {
		host = "[" + host + "]"
	}
	return host + ":" + strconv.Itoa(port)
}

func containsColon(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			return true
		}
	}
	return false
}

// health builds a Docker health config with FeatherNest's timings.
func health(test ...string) *container.HealthConfig {
	return &container.HealthConfig{
		Test:        test,
		Interval:    10e9,
		Timeout:     5e9,
		StartPeriod: 60e9,
		Retries:     6,
	}
}
