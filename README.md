# FeatherNest

FeatherNest is a small agent that gives every FeatherPanel server its own
isolated database instance. Each instance is a dedicated container with its
own CPU, memory, PID and disk limits, its own credentials, its own port and
its own backups, instead of a shared database on one big host.

Supported engines:

| Engine   | Default image        | Backup format                  |
|----------|----------------------|--------------------------------|
| MariaDB  | `mariadb:11.8`       | `mariadb-dump` (gzip)          |
| MySQL    | `mysql:8.4`          | `mysqldump` (gzip)             |
| Postgres | `postgres:17-alpine` | `pg_dump` (gzip)               |
| Redis    | `redis:7.4-alpine`   | RDB snapshot (gzip)            |
| MongoDB  | `mongo:8.0`          | `mongodump --archive` (gzip)   |

Each engine sizes its caches from the memory limit (InnoDB buffer pool, shared
buffers, Redis `maxmemory`, WiredTiger cache), so an instance stays inside its
container limit.

## How it works

- **Isolation.** One container per instance on a dedicated bridge network
  (`feathernest0`), `no-new-privileges`, memory with no extra swap, a PID limit
  and a CPU quota. Containers restart on failure (`unless-stopped`) and carry a
  Docker healthcheck.
- **Disk limits.** In `loop` quota mode (the default) every instance gets a
  sparse ext4 image mounted at `volumes/<id>`; the database cannot write past
  its size, and growing the limit resizes the filesystem. `soft` mode measures
  usage and stops instances that go over; `none` disables disk limits.
- **Ports.** Public instances get a host port from a configured pool. Private
  instances get no host port and are reachable only on a private Docker
  network, for example the one FeatherProxy or the game servers use.
- **State.** Instance records live in `/var/lib/feathernest/instances` (one
  `0600` JSON file each). On start the agent remounts volumes and recreates any
  container that went missing; data stays on the volume.
- **Backups** are streamed from the engine's own dump tool, gzip compressed,
  checksummed with SHA-256 and kept locally, in S3-compatible storage, or both.
  A restore checks the checksum before it touches the database.

## Install

Requirements: Linux, Docker 24+, root, and `e2fsprogs` + `util-linux` for the
loop quota (`mkfs.ext4`, `losetup`, `resize2fs`, `e2fsck`).

### From the apt repository (Debian, Ubuntu)

Install Docker Engine from [Docker's apt repository](https://docs.docker.com/engine/install/)
first; the package depends on `docker-ce`. Then add the MythicalSystems
repository, the same one FeatherWings uses:

```sh
sudo apt-get update
sudo apt-get install -y ca-certificates curl gnupg
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://apt.mythicalsystems.org/repository/keys/public.gpg \
  | sudo gpg --dearmor -o /etc/apt/keyrings/mythicalsystems.gpg
sudo chmod a+r /etc/apt/keyrings/mythicalsystems.gpg
ARCH="$(dpkg --print-architecture)"
echo "deb [arch=${ARCH} signed-by=/etc/apt/keyrings/mythicalsystems.gpg] https://apt.mythicalsystems.org/repository/MythicalSystems/ stable main" \
  | sudo tee /etc/apt/sources.list.d/mythicalsystems.list
sudo apt-get update
sudo apt-get install -y feathernest       # stable releases
# or: sudo apt-get install -y feathernest-dev   # build of every commit on main
```

The two packages replace each other, so switching channels is one
`apt-get install`. Then configure and start the agent:

```sh
sudo feathernest configure --public-host db.example.com
sudo systemctl enable --now feathernest
```

### From source

```sh
make build
sudo make install
sudo feathernest configure --public-host db.example.com
sudo systemctl enable --now feathernest
```

`make deb` builds the `.deb` packages into `dist/` (needs
[nfpm](https://nfpm.goreleaser.com/install/)).

`configure` writes `/etc/feathernest/config.yml` with a random token. See
[`config.example.yml`](config.example.yml) for every option. A container image
can be built with the included `Dockerfile`; see
[`docker-compose.example.yml`](docker-compose.example.yml) for the mounts it
needs.

## API

All routes under `/api` need `Authorization: Bearer <token_id>.<token>`.
`api.trusted_ips` can further restrict who may connect.

| Method   | Path                                         | Purpose |
|----------|----------------------------------------------|---------|
| `GET`    | `/health`                                    | Liveness, no auth |
| `GET`    | `/metrics`                                   | Prometheus metrics (auth unless `metrics.require_auth: false`) |
| `GET`    | `/api/system`                                | Version, enabled engines, port pool, limits |
| `GET`    | `/api/instances?server=<uuid>`               | List instances |
| `POST`   | `/api/instances?wait=true`                   | Create (201 when ready, 202 with `wait=false`) |
| `GET`    | `/api/instances/{id}`                        | Details, connection info and live stats |
| `PATCH`  | `/api/instances/{id}`                        | Change name, image or limits |
| `DELETE` | `/api/instances/{id}?keep_backups=false`     | Remove container, volume and backups |
| `POST`   | `/api/instances/{id}/power`                  | `{"action": "start"\|"stop"\|"restart"\|"kill"}` |
| `POST`   | `/api/instances/{id}/rotate-password`        | New password (random, or `{"password": "..."}`) |
| `GET`    | `/api/instances/{id}/logs?tail=200&follow=1` | Container logs, streamed with `follow` |
| `GET`    | `/api/instances/{id}/backups`                | List backups |
| `POST`   | `/api/instances/{id}/backups?wait=true`      | Create a backup |
| `GET`    | `/api/instances/{id}/backups/{backup}/download` | Download a backup (gzip) |
| `DELETE` | `/api/instances/{id}/backups/{backup}`       | Delete a backup |
| `POST`   | `/api/instances/{id}/restore`                | `{"backup_id": "..."}`, or upload a gzip body |
| `GET`    | `/api/servers/{uuid}/instances`              | Instances of one panel server |
| `DELETE` | `/api/servers/{uuid}/instances`              | Remove every instance of a deleted server |

Create request (every field but `engine` is optional):

```json
{
  "id": "6f1c2d3e-...",
  "server_uuid": "a1b2c3d4-...",
  "name": "Main database",
  "engine": "postgres",
  "image": "postgres:16-alpine",
  "database": "app",
  "username": "app",
  "exposure": "public",
  "limits": { "cpu": 100, "memory": 512, "disk": 2048 }
}
```

`cpu` is a percentage of one core, `memory` and `disk` are MiB. Images must be
the engine's default or listed in its `allowed` list. Responses include a
`connection` object with `host`, `port`, `database`, `username`, `password`,
`uri`, and the `internal_*` equivalents for containers on the same Docker
network. Errors return `{"error": "..."}` with 404, 409 (busy or conflict),
422 (invalid input), 504 (engine did not become ready) or 507 (no capacity).

## Metrics

`/metrics` exposes per-instance gauges (`feathernest_instance_up`,
`_healthy`, `_cpu_percent`, `_memory_bytes`, `_memory_limit_bytes`,
`_disk_bytes`, `_disk_limit_bytes`, network counters, backup count) plus the
standard Go and process collectors.

## Development

```sh
make test         # unit tests
make lint         # gofmt + go vet
sudo make integration   # every engine end to end against local Docker
```

`FEATHERNEST_IT_ENGINES=redis,postgres` limits the integration run to some
engines.

## License

MIT
