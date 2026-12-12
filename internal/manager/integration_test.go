//go:build integration

// Integration tests run every engine end to end against a real Docker daemon:
// create, write, backup, change, restore, rotate the password, delete.
// Run as root with `make integration`.
package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/store"
)

type probe struct {
	write, mutate, read func(i *store.Instance) ([]string, []string)
}

func sh(script string) []string { return []string{"sh", "-c", script} }

var probes = map[string]probe{
	config.EngineMariaDB: sqlProbe("mariadb"),
	config.EngineMySQL:   sqlProbe("mysql"),
	config.EnginePostgres: {
		write: func(i *store.Instance) ([]string, []string) {
			return sh(`psql -h 127.0.0.1 -U "$U" -d "$D" -tAc "CREATE TABLE t(v int); INSERT INTO t VALUES (42)"`), pgEnv(i)
		},
		mutate: func(i *store.Instance) ([]string, []string) {
			return sh(`psql -h 127.0.0.1 -U "$U" -d "$D" -tAc "DELETE FROM t"`), pgEnv(i)
		},
		read: func(i *store.Instance) ([]string, []string) {
			return sh(`psql -h 127.0.0.1 -U "$U" -d "$D" -tAc "SELECT coalesce(sum(v),0) FROM t"`), pgEnv(i)
		},
	},
	config.EngineRedis: {
		write: func(i *store.Instance) ([]string, []string) {
			return []string{"redis-cli", "SET", "k", "42"}, []string{"REDISCLI_AUTH=" + i.Password}
		},
		mutate: func(i *store.Instance) ([]string, []string) {
			return []string{"redis-cli", "FLUSHALL"}, []string{"REDISCLI_AUTH=" + i.Password}
		},
		read: func(i *store.Instance) ([]string, []string) {
			return []string{"redis-cli", "GET", "k"}, []string{"REDISCLI_AUTH=" + i.Password}
		},
	},
	config.EngineMongoDB: {
		write:  mongo(`db.t.insertOne({v: 42}).acknowledged`),
		mutate: mongo(`db.t.deleteMany({}).acknowledged`),
		read:   mongo(`(db.t.findOne() || {v: 0}).v`),
	},
}

func sqlProbe(client string) probe {
	run := func(q string) func(i *store.Instance) ([]string, []string) {
		return func(i *store.Instance) ([]string, []string) {
			return sh(client + ` -h 127.0.0.1 -u"$U" -N -B "$D" -e "` + q + `"`), []string{"U=" + i.Username, "D=" + i.Database, "MYSQL_PWD=" + i.Password}
		}
	}
	return probe{
		write:  run("CREATE TABLE t(v INT); INSERT INTO t VALUES (42)"),
		mutate: run("DELETE FROM t"),
		read:   run("SELECT COALESCE(SUM(v),0) FROM t"),
	}
}

func pgEnv(i *store.Instance) []string {
	return []string{"U=" + i.Username, "D=" + i.Database, "PGPASSWORD=" + i.Password}
}

func mongo(js string) func(i *store.Instance) ([]string, []string) {
	return func(i *store.Instance) ([]string, []string) {
		return sh(`mongosh --quiet -u "$U" -p "$P" --authenticationDatabase "$D" "$D" --eval "` + js + `"`),
			[]string{"U=" + i.Username, "P=" + i.Password, "D=" + i.Database}
	}
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("integration tests need root for loop mounts")
	}
	dir := t.TempDir()
	cfg := config.Default()
	cfg.TokenID, cfg.Token = "it", strings.Repeat("t", 64)
	cfg.Docker.Network = "feathernest-it"
	cfg.Docker.ContainerPrefix = "feathernest-it-"
	cfg.Ports.Start, cfg.Ports.End = 35000, 35099
	cfg.System.DataDirectory = dir
	cfg.System.VolumeDirectory = filepath.Join(dir, "volumes")
	cfg.System.BackupDirectory = filepath.Join(dir, "backups")
	cfg.System.LogDirectory = filepath.Join(dir, "logs")
	if os.Getenv("FEATHERNEST_IT_QUOTA") != "" {
		cfg.System.QuotaMode = os.Getenv("FEATHERNEST_IT_QUOTA")
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := m.Boot(ctx); err != nil {
		t.Fatal(err)
	}
	return m
}

func execIn(t *testing.T, d *docker.Client, inst *store.Instance, cmd, env []string) string {
	t.Helper()
	out, err := d.Output(context.Background(), inst.ContainerID, docker.ExecOptions{Cmd: cmd, Env: env})
	if err != nil {
		t.Fatalf("%v: %v", cmd, err)
	}
	return strings.TrimSpace(out)
}

func TestEnginesEndToEnd(t *testing.T) {
	m := newTestManager(t)
	only := os.Getenv("FEATHERNEST_IT_ENGINES")
	for _, name := range config.AllEngines {
		if only != "" && !strings.Contains(","+only+",", ","+name+",") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			p := probes[name]
			id := "it-" + name

			inst, err := m.Create(ctx, CreateRequest{ID: id, ServerUUID: "it-server", Engine: name,
				Limits: config.Limits{CPU: 100, Memory: 512, Disk: 1024}}, true)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { _ = m.Delete(context.Background(), id, false) })
			if inst.State != store.StateRunning {
				t.Fatalf("state = %s", inst.State)
			}

			cmd, env := p.write(inst)
			execIn(t, m.Docker, inst, cmd, env)
			b, err := m.Backup(ctx, id, true)
			if err != nil || !b.Completed || b.Size == 0 {
				t.Fatalf("backup: %+v %v", b, err)
			}
			cmd, env = p.mutate(inst)
			execIn(t, m.Docker, inst, cmd, env)
			if _, err := m.Restore(ctx, id, b.ID, nil); err != nil {
				t.Fatalf("restore: %v", err)
			}
			inst, _ = m.Get(id)
			cmd, env = p.read(inst)
			if got := execIn(t, m.Docker, inst, cmd, env); got != "42" {
				t.Fatalf("after restore read %q, want 42", got)
			}

			old := inst.Password
			if inst, err = m.RotatePassword(ctx, id, ""); err != nil || inst.Password == old {
				t.Fatalf("rotate: %v", err)
			}
			cmd, env = p.read(inst)
			if got := execIn(t, m.Docker, inst, cmd, env); got != "42" {
				t.Fatalf("new password read %q, want 42", got)
			}

			if _, err := m.Power(ctx, id, "restart"); err != nil {
				t.Fatalf("restart: %v", err)
			}
			if err := m.Delete(ctx, id, false); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if m.store.Exists(id) {
				t.Fatal("instance record survived delete")
			}
			if _, err := os.Stat(m.volumes.DataPath(id)); !os.IsNotExist(err) {
				t.Fatal("volume survived delete")
			}
		})
	}
}
