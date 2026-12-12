package engine

import (
	"context"
	"fmt"
	"io"

	"github.com/docker/docker/api/types/container"

	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/docker"
	"github.com/mythicalltd/feathernest/internal/store"
)

// mariadb covers both MariaDB and MySQL, which share the wire protocol and
// almost every administrative command.
type mariadb struct {
	flavor string
}

func (m *mariadb) Name() string          { return m.flavor }
func (m *mariadb) Kind() string          { return "sql" }
func (m *mariadb) ContainerPort() int    { return 3306 }
func (m *mariadb) DataMount() string     { return "/var/lib/mysql" }
func (m *mariadb) DumpExtension() string { return "sql.gz" }
func (m *mariadb) isMySQL() bool         { return m.flavor == config.EngineMySQL }

func (m *mariadb) client() string {
	if m.isMySQL() {
		return "mysql"
	}
	return "mariadb"
}

func (m *mariadb) dumper() string {
	if m.isMySQL() {
		return "mysqldump"
	}
	return "mariadb-dump"
}

func (m *mariadb) DefaultUsername(i *store.Instance) string { return IdentifierFromID("u_", i.ID) }

func (m *mariadb) Env(i *store.Instance) []string {
	p := "MARIADB_"
	if m.isMySQL() {
		p = "MYSQL_"
	}
	env := []string{
		p + "ROOT_PASSWORD=" + i.RootPassword,
		p + "DATABASE=" + i.Database,
		p + "USER=" + i.Username,
		p + "PASSWORD=" + i.Password,
	}
	if !m.isMySQL() {
		// Keep the image's healthcheck user and run upgrades automatically
		// when an operator moves the instance to a newer allowed image.
		env = append(env, "MARIADB_AUTO_UPGRADE=1")
	}
	return env
}

func (m *mariadb) Cmd(i *store.Instance) []string {
	// Size the buffer pool to the memory limit so the container is not
	// OOM-killed under load. Half the limit leaves room for connections.
	pool := i.Limits.Memory / 2
	if pool < 32 {
		pool = 32
	}
	args := []string{
		"--innodb-buffer-pool-size=" + fmt.Sprintf("%dM", pool),
		"--max-connections=150",
		"--character-set-server=utf8mb4",
	}
	if m.isMySQL() {
		args = append(args, "--collation-server=utf8mb4_0900_ai_ci", "--skip-name-resolve")
		return append([]string{"mysqld"}, args...)
	}
	args = append(args, "--collation-server=utf8mb4_unicode_ci", "--skip-name-resolve")
	return append([]string{"mariadbd"}, args...)
}

func (m *mariadb) Files(*store.Instance) []File { return nil }

func (m *mariadb) Healthcheck(*store.Instance) *container.HealthConfig {
	if m.isMySQL() {
		return health("CMD-SHELL", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysqladmin ping -h 127.0.0.1 -uroot --silent`)
	}
	return health("CMD", "healthcheck.sh", "--connect", "--innodb_initialized")
}

func (m *mariadb) rootExec(cmd []string, stdin io.Reader, stdout io.Writer, i *store.Instance) docker.ExecOptions {
	return docker.ExecOptions{Cmd: cmd, Env: []string{"MYSQL_PWD=" + i.RootPassword}, Stdin: stdin, Stdout: stdout}
}

func (m *mariadb) sql(ctx context.Context, h Host, i *store.Instance, query string) error {
	return h.Docker.Run(ctx, h.ContainerID, m.rootExec([]string{m.client(), "-uroot", "-h127.0.0.1", "-e", query}, nil, nil, i))
}

func (m *mariadb) Ping(ctx context.Context, h Host, i *store.Instance) error {
	return h.Docker.Run(ctx, h.ContainerID, docker.ExecOptions{
		Cmd: []string{m.client(), "-u" + i.Username, "-h127.0.0.1", "-D", i.Database, "-e", "SELECT 1"},
		Env: []string{"MYSQL_PWD=" + i.Password},
	})
}

func (m *mariadb) RotatePassword(ctx context.Context, h Host, i *store.Instance, pw string) (bool, error) {
	q := fmt.Sprintf("ALTER USER '%s'@'%%' IDENTIFIED BY '%s'; FLUSH PRIVILEGES;", i.Username, pw)
	return false, m.sql(ctx, h, i, q)
}

func (m *mariadb) Backup(ctx context.Context, h Host, i *store.Instance, w io.Writer) error {
	args := []string{m.dumper(), "-uroot", "-h127.0.0.1", "--single-transaction", "--quick",
		"--routines", "--events", "--triggers", "--hex-blob", "--databases", i.Database}
	if m.isMySQL() {
		args = append(args, "--set-gtid-purged=OFF", "--no-tablespaces")
	}
	return h.Docker.Run(ctx, h.ContainerID, m.rootExec(args, nil, w, i))
}

func (m *mariadb) Restore(ctx context.Context, h Host, i *store.Instance, r io.Reader) error {
	// Recreate the schema so tables added after the backup disappear too.
	// Grants live in the mysql schema and survive the drop.
	reset := fmt.Sprintf("DROP DATABASE IF EXISTS `%s`; CREATE DATABASE `%s` CHARACTER SET utf8mb4;", i.Database, i.Database)
	if err := m.sql(ctx, h, i, reset); err != nil {
		return err
	}
	return h.Docker.Run(ctx, h.ContainerID, m.rootExec([]string{m.client(), "-uroot", "-h127.0.0.1", "--binary-mode"}, r, nil, i))
}

func (m *mariadb) URI(i *store.Instance, host string, port int) string {
	return "mysql://" + userinfo(i.Username, i.Password) + "@" + hostPort(host, port) + "/" + i.Database
}
