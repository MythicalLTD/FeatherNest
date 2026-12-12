package engine

import (
	"net/url"
	"strings"
	"testing"

	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/store"
)

func TestPasswordCharset(t *testing.T) {
	for i := 0; i < 200; i++ {
		p := Password(32)
		if len(p) != 32 || !ValidPassword(p) {
			t.Fatalf("generated password %q is not valid", p)
		}
		if strings.ContainsAny(p, `'"\$;`+"`") {
			t.Fatalf("generated password %q contains a quoting character", p)
		}
	}
}

func TestIdentifiers(t *testing.T) {
	id := IdentifierFromID("db_", "3f2a9c1e-77b0-4c1e-9d2a-0f00aa11bb22")
	if !ValidIdentifier(id) || len(id) > 32 {
		t.Fatalf("bad identifier %q", id)
	}
	for _, bad := range []string{"", "1abc", "a-b", "a'b", "a b", strings.Repeat("a", 33)} {
		if ValidIdentifier(bad) {
			t.Errorf("%q must not be a valid identifier", bad)
		}
	}
	for _, bad := range []string{"short", "has'quote-and-long", "has space in it!!"} {
		if ValidPassword(bad) {
			t.Errorf("%q must not be a valid password", bad)
		}
	}
}

func TestEveryEngineIsRegisteredAndBuildsURIs(t *testing.T) {
	inst := &store.Instance{ID: "abc", Database: "db_abc", Username: "u_abc", Password: "Pass1234Pass1234", RootPassword: "r",
		Limits: config.Limits{Memory: 512, Disk: 1024}}
	schemes := map[string]string{
		config.EngineMariaDB: "mysql", config.EngineMySQL: "mysql", config.EnginePostgres: "postgresql",
		config.EngineRedis: "redis", config.EngineMongoDB: "mongodb",
	}
	for _, name := range config.AllEngines {
		e, err := Get(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if e.ContainerPort() == 0 || e.DataMount() == "" || e.Healthcheck(inst) == nil {
			t.Errorf("%s: incomplete engine definition", name)
		}
		u, err := url.Parse(e.URI(inst, "10.0.0.5", 33001))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if u.Scheme != schemes[name] || u.Port() != "33001" {
			t.Errorf("%s: unexpected URI %s", name, u)
		}
		if pw, _ := u.User.Password(); pw != inst.Password {
			t.Errorf("%s: password missing from URI", name)
		}
	}
}

func TestRedisConfigCarriesPasswordAndMemory(t *testing.T) {
	e, _ := Get(config.EngineRedis)
	inst := &store.Instance{Password: "SecretSecret99", Limits: config.Limits{Memory: 400}}
	files := e.Files(inst)
	if len(files) != 1 || !strings.Contains(files[0].Content, "requirepass SecretSecret99") ||
		!strings.Contains(files[0].Content, "maxmemory 300mb") || !strings.Contains(files[0].Content, "appendonly yes") {
		t.Fatalf("unexpected redis.conf:\n%s", files[0].Content)
	}
}

func TestIPv6HostInURI(t *testing.T) {
	e, _ := Get(config.EnginePostgres)
	inst := &store.Instance{Database: "d", Username: "u", Password: "Pass1234Pass1234"}
	if got := e.URI(inst, "2001:db8::1", 5432); !strings.Contains(got, "@[2001:db8::1]:5432/") {
		t.Fatalf("IPv6 host not bracketed: %s", got)
	}
}
