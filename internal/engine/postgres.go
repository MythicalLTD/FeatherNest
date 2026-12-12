package engine

import (
	"context"
	"fmt"
	"io"

	"github.com/docker/docker/api/types/container"

	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/store"
)

type postgres struct{}

func (postgres) Name() string          { return "postgres" }
func (postgres) Kind() string          { return "sql" }
func (postgres) ContainerPort() int    { return 5432 }
func (postgres) DataMount() string     { return "/var/lib/postgresql/data" }
func (postgres) DumpExtension() string { return "sql.gz" }

func (postgres) DefaultUsername(i *store.Instance) string { return IdentifierFromID("u_", i.ID) }

func (postgres) Env(i *store.Instance) []string {
	return []string{
		"POSTGRES_USER=" + i.Username,
		"POSTGRES_PASSWORD=" + i.Password,
		"POSTGRES_DB=" + i.Database,
		// A subdirectory keeps initdb happy even if the mount root holds
		// anything, and makes the layout identical on every image version.
		"PGDATA=/var/lib/postgresql/data/pgdata",
		"POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256",
	}
}

func (postgres) Cmd(i *store.Instance) []string {
	shared := i.Limits.Memory / 4
	if shared < 16 {
		shared = 16
	}
	return []string{"postgres",
		"-c", fmt.Sprintf("shared_buffers=%dMB", shared),
		"-c", "max_connections=100",
		"-c", "listen_addresses=*",
	}
}

func (postgres) Files(*store.Instance) []File { return nil }

func (postgres) Healthcheck(*store.Instance) *container.HealthConfig {
	return health("CMD-SHELL", `pg_isready -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"`)
}

// local runs psql over the unix socket, which the official image trusts.
func (postgres) local(i *store.Instance, db string, args ...string) []string {
	return append([]string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", i.Username, "-d", db}, args...)
}

func (p postgres) Ping(ctx context.Context, h Host, i *store.Instance) error {
	// Go over TCP with the password so a wrong credential is caught.
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{
		Cmd: []string{"psql", "-X", "-h", "127.0.0.1", "-U", i.Username, "-d", i.Database, "-c", "SELECT 1"},
		Env: []string{"PGPASSWORD=" + i.Password},
	})
}

func (p postgres) RotatePassword(ctx context.Context, h Host, i *store.Instance, pw string) (bool, error) {
	q := fmt.Sprintf(`ALTER ROLE "%s" WITH PASSWORD '%s'`, i.Username, pw)
	return false, h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{Cmd: p.local(i, i.Database, "-c", q)})
}

func (p postgres) Backup(ctx context.Context, h Host, i *store.Instance, w io.Writer) error {
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{
		Cmd:    []string{"pg_dump", "-U", i.Username, "-d", i.Database, "--no-owner", "--no-privileges", "--quote-all-identifiers"},
		Stdout: w,
	})
}

func (p postgres) Restore(ctx context.Context, h Host, i *store.Instance, r io.Reader) error {
	// Drop and recreate the database from the maintenance database so the
	// result matches the dump exactly.
	steps := []string{
		fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, i.Database),
		fmt.Sprintf(`CREATE DATABASE "%s" OWNER "%s"`, i.Database, i.Username),
	}
	for _, q := range steps {
		if err := h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{Cmd: p.local(i, "postgres", "-c", q)}); err != nil {
			return err
		}
	}
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{Cmd: p.local(i, i.Database), Stdin: r})
}

func (postgres) URI(i *store.Instance, host string, port int) string {
	return "postgresql://" + userinfo(i.Username, i.Password) + "@" + hostPort(host, port) + "/" + i.Database
}
