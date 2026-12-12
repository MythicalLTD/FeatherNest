package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/store"
)

type redis struct{}

const redisConf = "/usr/local/etc/redis/redis.conf"

func (redis) Name() string          { return "redis" }
func (redis) Kind() string          { return "keyvalue" }
func (redis) ContainerPort() int    { return 6379 }
func (redis) DataMount() string     { return "/data" }
func (redis) DumpExtension() string { return "rdb.gz" }

func (redis) DefaultUsername(*store.Instance) string { return "default" }

func (redis) Env(*store.Instance) []string { return nil }

func (redis) Cmd(*store.Instance) []string { return []string{"redis-server", redisConf} }

func (redis) Files(i *store.Instance) []File {
	// Leave headroom under the container limit for replication buffers and
	// the fork used by background saves.
	maxmem := i.Limits.Memory * 3 / 4
	if maxmem < 32 {
		maxmem = 32
	}
	conf := fmt.Sprintf(`# Managed by FeatherNest. Changes are overwritten.
bind 0.0.0.0 ::
protected-mode no
port 6379
dir /data
requirepass %s
appendonly yes
appendfsync everysec
save 3600 1 300 100 60 10000
maxmemory %dmb
maxmemory-policy noeviction
`, i.Password, maxmem)
	return []File{{Name: "redis.conf", Target: redisConf, Content: conf, Mode: 0o644}}
}

func (redis) Healthcheck(*store.Instance) *container.HealthConfig {
	return health("CMD-SHELL", `REDISCLI_AUTH="$(sed -n 's/^requirepass //p' `+redisConf+`)" redis-cli ping | grep -q PONG`)
}

func (redis) cli(i *store.Instance, args ...string) docker.ExecOptions {
	return docker.ExecOptions{Cmd: append([]string{"redis-cli", "--no-auth-warning"}, args...), Env: []string{"REDISCLI_AUTH=" + i.Password}}
}

func (r redis) Ping(ctx context.Context, h Host, i *store.Instance) error {
	out, err := h.Docker.Output(ctx, h.ContainerID, r.cli(i, "ping"))
	if err != nil {
		return err
	}
	if !bytes.Contains([]byte(out), []byte("PONG")) {
		return fmt.Errorf("unexpected PING reply: %q", out)
	}
	return nil
}

func (r redis) RotatePassword(ctx context.Context, h Host, i *store.Instance, pw string) (bool, error) {
	out, err := h.Docker.Output(ctx, h.ContainerID, r.cli(i, "CONFIG", "SET", "requirepass", pw))
	if err != nil {
		return false, err
	}
	if !bytes.Contains([]byte(out), []byte("OK")) {
		return false, fmt.Errorf("CONFIG SET failed: %q", out)
	}
	// The running server already uses the new password; the caller rewrites
	// redis.conf so it survives a restart.
	return true, nil
}

func (r redis) Backup(ctx context.Context, h Host, i *store.Instance, w io.Writer) error {
	script := `set -e; f=/tmp/feathernest-$$.rdb; redis-cli --no-auth-warning --rdb "$f" >&2; cat "$f"; rm -f "$f"`
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{
		Cmd:    []string{"sh", "-c", script},
		Env:    []string{"REDISCLI_AUTH=" + i.Password},
		Stdout: w,
	})
}

// Restore stops the server, swaps in the RDB file and starts it again.
// Redis ignores dump.rdb when appendonly is on, so the server is started
// once with AOF disabled to load the RDB, then AOF is switched back on,
// which rewrites the AOF from the restored dataset.
func (r redis) Restore(ctx context.Context, h Host, i *store.Instance, src io.Reader) error {
	br := bufio.NewReader(src)
	magic, err := br.Peek(5)
	if err != nil || string(magic) != "REDIS" {
		return errors.New("the backup is not a Redis RDB file")
	}
	tmp := filepath.Join(h.DataPath, ".restore.rdb")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, br); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := h.Stop(ctx); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.RemoveAll(filepath.Join(h.DataPath, "appendonlydir")); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(h.DataPath, "appendonly.aof"))
	dst := filepath.Join(h.DataPath, "dump.rdb")
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	// Match the owner of the data directory, which the image chowns to the
	// redis user on start.
	if st, err := os.Stat(h.DataPath); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			_ = os.Chown(dst, int(sys.Uid), int(sys.Gid))
		}
	}

	confPath := filepath.Join(h.ConfigPath, "redis.conf")
	conf, err := os.ReadFile(confPath)
	if err != nil {
		return err
	}
	noAOF := bytes.Replace(conf, []byte("appendonly yes"), []byte("appendonly no"), 1)
	if err := writeInPlace(confPath, noAOF); err != nil {
		return err
	}
	// Whatever happens next, put the real config back.
	defer func() { _ = writeInPlace(confPath, conf) }()
	if err := h.Start(ctx); err != nil {
		return err
	}
	if out, err := h.Docker.Output(ctx, h.ContainerID, r.cli(i, "CONFIG", "SET", "appendonly", "yes")); err != nil {
		return err
	} else if !bytes.Contains([]byte(out), []byte("OK")) {
		return fmt.Errorf("enabling AOF failed: %q", out)
	}
	for {
		out, err := h.Docker.Output(ctx, h.ContainerID, r.cli(i, "INFO", "persistence"))
		if err != nil {
			return err
		}
		if bytes.Contains([]byte(out), []byte("aof_rewrite_in_progress:0")) &&
			bytes.Contains([]byte(out), []byte("aof_rewrite_scheduled:0")) &&
			bytes.Contains([]byte(out), []byte("aof_enabled:1")) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func writeInPlace(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (redis) URI(i *store.Instance, host string, port int) string {
	return "redis://" + userinfo("default", i.Password) + "@" + hostPort(host, port) + "/0"
}
