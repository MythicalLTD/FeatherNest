// Package config loads and validates the FeatherNest agent configuration.
package config

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultLocation is where the agent looks for its configuration file.
const DefaultLocation = "/etc/feathernest/config.yml"

// Supported database engines.
const (
	EngineMariaDB  = "mariadb"
	EngineMySQL    = "mysql"
	EnginePostgres = "postgres"
	EngineRedis    = "redis"
	EngineMongoDB  = "mongodb"
)

// AllEngines lists every engine FeatherNest knows about, in display order.
var AllEngines = []string{EngineMariaDB, EngineMySQL, EnginePostgres, EngineRedis, EngineMongoDB}

// Quota modes for instance volumes.
const (
	// QuotaLoop stores every instance on its own ext4 loop image, so the disk
	// limit is enforced by the filesystem itself.
	QuotaLoop = "loop"
	// QuotaSoft stores data in a plain directory and stops the instance when it
	// grows past its limit.
	QuotaSoft = "soft"
	// QuotaNone disables disk limits entirely.
	QuotaNone = "none"
)

// Configuration is the root of config.yml.
type Configuration struct {
	Debug bool `yaml:"debug"`

	// UUID identifies this node to FeatherPanel. It is informational only.
	UUID string `yaml:"uuid"`

	// TokenID and Token form the bearer credential FeatherPanel uses:
	// "Authorization: Bearer <token_id>.<token>".
	TokenID string `yaml:"token_id"`
	Token   string `yaml:"token"`

	API      APIConfiguration      `yaml:"api"`
	Docker   DockerConfiguration   `yaml:"docker"`
	Ports    PortConfiguration     `yaml:"ports"`
	System   SystemConfiguration   `yaml:"system"`
	Limits   LimitConfiguration    `yaml:"limits"`
	Engines  map[string]EngineSpec `yaml:"engines"`
	Backups  BackupConfiguration   `yaml:"backups"`
	Metrics  MetricsConfiguration  `yaml:"metrics"`
	location string
}

// APIConfiguration controls the HTTP listener.
type APIConfiguration struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	SSL  struct {
		Enabled  bool   `yaml:"enabled"`
		CertFile string `yaml:"cert"`
		KeyFile  string `yaml:"key"`
	} `yaml:"ssl"`
	// TrustedIPs restricts which client addresses may call the API. Empty
	// means any address (the token is still required).
	TrustedIPs []string `yaml:"trusted_ips"`
	// MaxBodyMB caps uploaded restore archives.
	MaxBodyMB int64 `yaml:"max_body_mb"`
}

// DockerConfiguration controls how containers are created.
type DockerConfiguration struct {
	Socket string `yaml:"socket"`
	// Network is the bridge network every instance joins. It is created on
	// boot when missing.
	Network string `yaml:"network"`
	// PrivateNetwork is the network that "private" instances join instead of
	// publishing a host port, so only containers on that network (for example
	// FeatherWings servers or FeatherProxy) can reach them.
	PrivateNetwork string `yaml:"private_network"`
	// ContainerPrefix is prepended to every container name.
	ContainerPrefix string `yaml:"container_prefix"`
	// PullOnCreate pulls the image even when it already exists locally.
	PullOnCreate bool `yaml:"pull_on_create"`
}

// PortConfiguration is the pool host ports are allocated from.
type PortConfiguration struct {
	// BindAddress is the host address published ports listen on.
	BindAddress string `yaml:"bind_address"`
	// PublicHost is the hostname or IP handed back to clients in connection
	// strings. Defaults to BindAddress when that is not 0.0.0.0.
	PublicHost string `yaml:"public_host"`
	Start      int    `yaml:"start"`
	End        int    `yaml:"end"`
}

// SystemConfiguration controls on-disk locations.
type SystemConfiguration struct {
	DataDirectory   string `yaml:"data"`
	VolumeDirectory string `yaml:"volumes"`
	BackupDirectory string `yaml:"backups"`
	LogDirectory    string `yaml:"logs"`
	// QuotaMode is one of loop, soft or none.
	QuotaMode string `yaml:"quota_mode"`
	// QuotaCheckInterval is how often (seconds) soft quotas are measured.
	QuotaCheckInterval int `yaml:"quota_check_interval"`
}

// Limits applied to an instance.
type Limits struct {
	// CPU is a percentage of one core: 100 = 1 core, 0 = unlimited.
	CPU int `yaml:"cpu" json:"cpu"`
	// Memory in MiB.
	Memory int64 `yaml:"memory" json:"memory"`
	// Disk in MiB.
	Disk int64 `yaml:"disk" json:"disk"`
	// Pids is the maximum number of processes, 0 = unlimited.
	Pids int64 `yaml:"pids" json:"pids"`
}

// LimitConfiguration holds the defaults and hard ceilings for instances.
type LimitConfiguration struct {
	Default Limits `yaml:"default"`
	Max     Limits `yaml:"max"`
	// MaxInstances caps how many instances this node will host, 0 = unlimited.
	MaxInstances int `yaml:"max_instances"`
}

// EngineSpec describes which images may be used for an engine.
type EngineSpec struct {
	Enabled bool `yaml:"enabled"`
	// Image is the default image when a create request does not pick one.
	Image string `yaml:"image"`
	// Allowed lists every image a create request may ask for. The default
	// image is always allowed.
	Allowed []string `yaml:"allowed"`
}

// BackupConfiguration controls dump retention and remote storage.
type BackupConfiguration struct {
	// Keep is how many backups are retained per instance, 0 = unlimited.
	Keep int `yaml:"keep"`
	// CompressionLevel is the gzip level, 1-9.
	CompressionLevel int      `yaml:"compression_level"`
	S3               S3Config `yaml:"s3"`
}

// S3Config is an optional S3-compatible target backups are copied to.
type S3Config struct {
	Enabled   bool   `yaml:"enabled"`
	Endpoint  string `yaml:"endpoint"`
	Region    string `yaml:"region"`
	Bucket    string `yaml:"bucket"`
	Prefix    string `yaml:"prefix"`
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
	UseSSL    bool   `yaml:"use_ssl"`
	// KeepLocal keeps the local copy after a successful upload.
	KeepLocal bool `yaml:"keep_local"`
}

// MetricsConfiguration controls the Prometheus endpoint.
type MetricsConfiguration struct {
	Enabled bool `yaml:"enabled"`
	// RequireAuth protects /metrics with the API token.
	RequireAuth bool `yaml:"require_auth"`
	// Interval in seconds between resource samples.
	Interval int `yaml:"interval"`
}

// Default returns a configuration with every default filled in.
func Default() *Configuration {
	c := &Configuration{}
	c.applyDefaults()
	return c
}

func (c *Configuration) applyDefaults() {
	if c.API.Host == "" {
		c.API.Host = "0.0.0.0"
	}
	if c.API.Port == 0 {
		c.API.Port = 8090
	}
	if c.API.MaxBodyMB == 0 {
		c.API.MaxBodyMB = 10240
	}
	if c.Docker.Socket == "" {
		c.Docker.Socket = "unix:///var/run/docker.sock"
	}
	if c.Docker.Network == "" {
		c.Docker.Network = "feathernest0"
	}
	if c.Docker.ContainerPrefix == "" {
		c.Docker.ContainerPrefix = "feathernest-"
	}
	if c.Ports.BindAddress == "" {
		c.Ports.BindAddress = "0.0.0.0"
	}
	if c.Ports.Start == 0 && c.Ports.End == 0 {
		c.Ports.Start, c.Ports.End = 33000, 33999
	}
	if c.System.DataDirectory == "" {
		c.System.DataDirectory = "/var/lib/feathernest"
	}
	if c.System.VolumeDirectory == "" {
		c.System.VolumeDirectory = filepath.Join(c.System.DataDirectory, "volumes")
	}
	if c.System.BackupDirectory == "" {
		c.System.BackupDirectory = filepath.Join(c.System.DataDirectory, "backups")
	}
	if c.System.LogDirectory == "" {
		c.System.LogDirectory = "/var/log/feathernest"
	}
	if c.System.QuotaMode == "" {
		c.System.QuotaMode = QuotaLoop
	}
	if c.System.QuotaCheckInterval == 0 {
		c.System.QuotaCheckInterval = 60
	}
	if c.Limits.Default == (Limits{}) {
		c.Limits.Default = Limits{CPU: 100, Memory: 512, Disk: 2048, Pids: 512}
	}
	if c.Backups.CompressionLevel == 0 {
		c.Backups.CompressionLevel = 6
	}
	if c.Backups.Keep == 0 {
		c.Backups.Keep = 10
	}
	if c.Metrics.Interval == 0 {
		c.Metrics.Interval = 15
	}
	if c.Engines == nil {
		c.Engines = map[string]EngineSpec{}
	}
	defaults := map[string]EngineSpec{
		EngineMariaDB:  {Enabled: true, Image: "mariadb:11.8", Allowed: []string{"mariadb:11.4", "mariadb:10.11"}},
		EngineMySQL:    {Enabled: true, Image: "mysql:8.4", Allowed: []string{"mysql:8.0"}},
		EnginePostgres: {Enabled: true, Image: "postgres:17-alpine", Allowed: []string{"postgres:16-alpine", "postgres:15-alpine"}},
		EngineRedis:    {Enabled: true, Image: "redis:7.4-alpine", Allowed: []string{"redis:7.2-alpine"}},
		EngineMongoDB:  {Enabled: true, Image: "mongo:8.0", Allowed: []string{"mongo:7.0"}},
	}
	for name, spec := range defaults {
		if _, ok := c.Engines[name]; !ok {
			c.Engines[name] = spec
		}
	}
}

// Validate checks the configuration for mistakes that would break the agent.
func (c *Configuration) Validate() error {
	var errs []string
	if c.TokenID == "" || c.Token == "" {
		errs = append(errs, "token_id and token are required")
	} else if len(c.Token) < 32 {
		errs = append(errs, "token must be at least 32 characters")
	}
	if c.API.Port < 1 || c.API.Port > 65535 {
		errs = append(errs, "api.port must be between 1 and 65535")
	}
	if c.Ports.Start < 1 || c.Ports.End > 65535 || c.Ports.Start > c.Ports.End {
		errs = append(errs, "ports.start and ports.end must form a valid range")
	}
	if c.Ports.Start <= c.API.Port && c.API.Port <= c.Ports.End {
		errs = append(errs, "api.port must not be inside the instance port pool")
	}
	if net.ParseIP(c.Ports.BindAddress) == nil {
		errs = append(errs, "ports.bind_address must be an IP address")
	}
	switch c.System.QuotaMode {
	case QuotaLoop, QuotaSoft, QuotaNone:
	default:
		errs = append(errs, "system.quota_mode must be loop, soft or none")
	}
	if c.API.SSL.Enabled && (c.API.SSL.CertFile == "" || c.API.SSL.KeyFile == "") {
		errs = append(errs, "api.ssl.cert and api.ssl.key are required when SSL is enabled")
	}
	for _, ip := range c.API.TrustedIPs {
		if net.ParseIP(ip) == nil {
			if _, _, err := net.ParseCIDR(ip); err != nil {
				errs = append(errs, fmt.Sprintf("api.trusted_ips: %q is not an IP or CIDR", ip))
			}
		}
	}
	enabled := 0
	for name, spec := range c.Engines {
		if !IsKnownEngine(name) {
			errs = append(errs, fmt.Sprintf("engines: unknown engine %q", name))
			continue
		}
		if spec.Enabled {
			enabled++
			if spec.Image == "" {
				errs = append(errs, fmt.Sprintf("engines.%s.image is required when enabled", name))
			}
		}
	}
	if enabled == 0 {
		errs = append(errs, "at least one engine must be enabled")
	}
	if c.Backups.CompressionLevel < 1 || c.Backups.CompressionLevel > 9 {
		errs = append(errs, "backups.compression_level must be between 1 and 9")
	}
	if c.Backups.S3.Enabled && (c.Backups.S3.Endpoint == "" || c.Backups.S3.Bucket == "") {
		errs = append(errs, "backups.s3.endpoint and backups.s3.bucket are required when S3 is enabled")
	}
	if len(errs) > 0 {
		return errors.New("invalid configuration: " + strings.Join(errs, "; "))
	}
	return nil
}

// IsKnownEngine reports whether name is a supported engine.
func IsKnownEngine(name string) bool {
	for _, e := range AllEngines {
		if e == name {
			return true
		}
	}
	return false
}

// EnabledEngines returns the enabled engines in display order.
func (c *Configuration) EnabledEngines() []string {
	var out []string
	for _, name := range AllEngines {
		if spec, ok := c.Engines[name]; ok && spec.Enabled {
			out = append(out, name)
		}
	}
	return out
}

// ResolveImage picks the image for an engine. An empty request returns the
// default image; anything else must be the default or in the allowed list.
func (c *Configuration) ResolveImage(engine, requested string) (string, error) {
	spec, ok := c.Engines[engine]
	if !ok || !spec.Enabled {
		return "", fmt.Errorf("engine %q is not enabled on this node", engine)
	}
	if requested == "" || requested == spec.Image {
		return spec.Image, nil
	}
	for _, img := range spec.Allowed {
		if img == requested {
			return img, nil
		}
	}
	return "", fmt.Errorf("image %q is not allowed for engine %q", requested, engine)
}

// PublicHost is the host clients should connect to.
func (c *Configuration) PublicHost() string {
	if c.Ports.PublicHost != "" {
		return c.Ports.PublicHost
	}
	if c.Ports.BindAddress != "0.0.0.0" && c.Ports.BindAddress != "::" {
		return c.Ports.BindAddress
	}
	return "127.0.0.1"
}

// Location is the file this configuration was loaded from.
func (c *Configuration) Location() string { return c.location }

// Load reads, defaults and validates the configuration at path.
func Load(path string) (*Configuration, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	c := &Configuration{}
	if err := yaml.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	c.location = path
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Write saves the configuration to path with owner-only permissions.
func (c *Configuration) Write(path string) error {
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// RandomToken returns a hex string of n random bytes.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ClampLimits fills zero values from the defaults and enforces the maximums.
func (c *Configuration) ClampLimits(l Limits) (Limits, error) {
	d := c.Limits.Default
	if l.CPU == 0 {
		l.CPU = d.CPU
	}
	if l.Memory == 0 {
		l.Memory = d.Memory
	}
	if l.Disk == 0 {
		l.Disk = d.Disk
	}
	if l.Pids == 0 {
		l.Pids = d.Pids
	}
	if l.CPU < 0 || l.Memory < 0 || l.Disk < 0 || l.Pids < 0 {
		return l, errors.New("limits must not be negative")
	}
	if l.Memory > 0 && l.Memory < 64 {
		return l, errors.New("memory limit must be at least 64 MiB")
	}
	if l.Disk > 0 && l.Disk < 128 {
		return l, errors.New("disk limit must be at least 128 MiB")
	}
	m := c.Limits.Max
	if m.CPU > 0 && l.CPU > m.CPU {
		return l, fmt.Errorf("cpu limit exceeds node maximum of %d", m.CPU)
	}
	if m.Memory > 0 && l.Memory > m.Memory {
		return l, fmt.Errorf("memory limit exceeds node maximum of %d MiB", m.Memory)
	}
	if m.Disk > 0 && l.Disk > m.Disk {
		return l, fmt.Errorf("disk limit exceeds node maximum of %d MiB", m.Disk)
	}
	if m.Pids > 0 && l.Pids > m.Pids {
		return l, fmt.Errorf("pids limit exceeds node maximum of %d", m.Pids)
	}
	return l, nil
}

// TLSConfig is the hardened TLS setup used when the API serves HTTPS.
func TLSConfig() *tls.Config {
	return &tls.Config{
		NextProtos: []string{"h2", "http/1.1"},
		MinVersion: tls.VersionTLS12,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		},
		CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
	}
}
