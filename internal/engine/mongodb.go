package engine

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/docker/docker/api/types/container"

	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/store"
)

type mongodb struct{}

const mongoRoot = "feathernest"

func (mongodb) Name() string          { return "mongodb" }
func (mongodb) Kind() string          { return "document" }
func (mongodb) ContainerPort() int    { return 27017 }
func (mongodb) DataMount() string     { return "/data/db" }
func (mongodb) DumpExtension() string { return "archive.gz" }

func (mongodb) DefaultUsername(i *store.Instance) string { return IdentifierFromID("u_", i.ID) }

func (mongodb) Env(i *store.Instance) []string {
	return []string{
		"MONGO_INITDB_ROOT_USERNAME=" + mongoRoot,
		"MONGO_INITDB_ROOT_PASSWORD=" + i.RootPassword,
		"MONGO_INITDB_DATABASE=" + i.Database,
	}
}

func (mongodb) Cmd(i *store.Instance) []string {
	// WiredTiger's cache defaults to half of the host RAM, which ignores the
	// container limit. Pin it to roughly 40% of the limit.
	cache := float64(i.Limits.Memory) * 0.4 / 1024
	if cache < 0.25 {
		cache = 0.25
	}
	return []string{"mongod", "--bind_ip_all", fmt.Sprintf("--wiredTigerCacheSizeGB=%.2f", cache)}
}

func (mongodb) Files(i *store.Instance) []File {
	// Runs once, on first start, to create the client user scoped to its
	// own database.
	js := fmt.Sprintf(`db.getSiblingDB(%q).createUser({user: %q, pwd: %q, roles: [{role: "dbOwner", db: %q}]});
`, i.Database, i.Username, i.Password, i.Database)
	return []File{{Name: "init-user.js", Target: "/docker-entrypoint-initdb.d/feathernest-user.js", Content: js, Mode: 0o644}}
}

func (mongodb) Healthcheck(*store.Instance) *container.HealthConfig {
	return health("CMD-SHELL", `mongosh --quiet --norc --eval 'db.adminCommand({ping:1}).ok' | grep -q 1`)
}

func (mongodb) rootArgs(i *store.Instance) []string {
	return []string{"-u", mongoRoot, "-p", i.RootPassword, "--authenticationDatabase", "admin"}
}

func (m mongodb) Ping(ctx context.Context, h Host, i *store.Instance) error {
	out, err := h.Docker.Output(ctx, h.ContainerID, docker.ExecOptions{Cmd: []string{
		"mongosh", "--quiet", "--norc", "-u", i.Username, "-p", i.Password, "--authenticationDatabase", i.Database,
		"mongodb://127.0.0.1:27017/" + i.Database, "--eval", "db.runCommand({ping:1}).ok",
	}})
	if err != nil {
		return err
	}
	if !strings.Contains(out, "1") {
		return fmt.Errorf("unexpected ping reply: %q", out)
	}
	return nil
}

func (m mongodb) RotatePassword(ctx context.Context, h Host, i *store.Instance, pw string) (bool, error) {
	eval := fmt.Sprintf("db.getSiblingDB(%q).changeUserPassword(%q, %q)", i.Database, i.Username, pw)
	args := append([]string{"mongosh", "--quiet", "--norc"}, m.rootArgs(i)...)
	args = append(args, "mongodb://127.0.0.1:27017/admin", "--eval", eval)
	// The init script only runs once, but keep it in step with the password.
	return true, h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{Cmd: args})
}

func (m mongodb) Backup(ctx context.Context, h Host, i *store.Instance, w io.Writer) error {
	args := append([]string{"mongodump", "--quiet", "--archive", "--db", i.Database, "--host", "127.0.0.1"}, m.rootArgs(i)...)
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{Cmd: args, Stdout: w})
}

func (m mongodb) Restore(ctx context.Context, h Host, i *store.Instance, r io.Reader) error {
	args := append([]string{"mongorestore", "--quiet", "--archive", "--drop", "--host", "127.0.0.1",
		"--nsInclude", i.Database + ".*"}, m.rootArgs(i)...)
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{Cmd: args, Stdin: r})
}

func (mongodb) URI(i *store.Instance, host string, port int) string {
	return "mongodb://" + userinfo(i.Username, i.Password) + "@" + hostPort(host, port) + "/" + i.Database + "?authSource=" + i.Database
}
