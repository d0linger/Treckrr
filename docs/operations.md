# Operating Treckrr

Procedures for running a Treckrr installation: backups and restores, release
images, monitoring, reverse proxies and the hardened deployment. Start with the
[README](../README.md) for installation and configuration.

- [Data volumes](#data-volumes)
- [Backups](#backups)
  - [Rotating the backup key](#rotating-the-backup-key)
  - [Rehearsing a restore](#rehearsing-a-restore)
  - [Restore](#restore)
  - [Archive size and S3](#archive-size-and-s3)
- [Verified release images](#verified-release-images)
- [Health, readiness and metrics](#health-readiness-and-metrics)
- [Running behind a reverse proxy](#running-behind-a-reverse-proxy)
- [Rootless and hardened deployment](#rootless-and-hardened-deployment)
- [Database role](#database-role)

Related: [upgrade validation](upgrade-validation.md) ·
[database role and recovery](../deploy/database-role.md) ·
[backup schedules and restore rehearsals](operations-observability.md) ·
[security policy](../SECURITY.md)

---

## Data volumes

- **Docker** with Compose v2. No Go, Node or Postgres needed on the host — everything builds and runs in containers.
- **RAM**: the compose files cap the app at 768 MB and Postgres at 1 GB, so keep ~1.8 GB free. Idle use is roughly 15 MB and 31 MB.
- **Port 8080** published on the host (`HOST_PORT`). The database port is not published.
- Migrations run automatically at startup and are forward-only — **take a backup before upgrading**.

Use the [upgrade validation procedure](upgrade-validation.md) for a production
backup rehearsal, a read-only comparison of existing business values, and cutover
and recovery checks.

The default database is PostgreSQL 18 Alpine. PostgreSQL 18 mounts the named
volume or host bind directory at `/var/lib/postgresql`. The image uses
`/var/lib/postgresql/18/docker` for the cluster.

Persist these two named volumes:

| Volume | Contents |
| --- | --- |
| `pgdata` | PostgreSQL 18 data directory — all business data |
| `backups` | Encrypted dumps, `status.json`, and private plaintext scratch files while a backup or restore is running |

Backups next to the database are not backups: set the **S3_\*** variables, or copy
only `treckrr-*.dump.enc` (and, if useful, `status.json`) to another machine.
Do not mirror the volume wholesale: `.treckrr-plain-*.tmp` files are private but
temporarily contain plaintext database archives during backup and restore work.

---

## Backups

Backups are AES-256-GCM encrypted with `BACKUP_ENCRYPTION_KEY`; an empty key
disables them. The backup schedule is a cron expression set in the admin Backup
panel, not an environment variable.

### Rotating the backup key

Changing `BACKUP_ENCRYPTION_KEY` on its own orphans every existing dump: new
backups use the new key, older ones can no longer be opened. Rotate instead:

```bash
# Stop every app instance/scheduler before rotating; keep the database running.
docker compose stop app
# BACKUP_ENCRYPTION_KEY = new key, BACKUP_ENCRYPTION_KEY_OLD = previous key.
# Use docker-compose.ghcr.yml as the base instead when that is your deployment.
docker compose -f docker-compose.yml -f compose.rotate-key.yml run --rm --no-deps app rotate-key
```

Every **local** dump is re-encrypted, verified as restorable **with the new key**, and only
then replaced atomically. A dump that fails verification is left untouched and
reported, so a partial run degrades to "some files still use the old key" — never
to an unreadable archive. Such a run exits non-zero even when other dumps were
rotated; only a zero exit means no local dump needs the old key anymore. The
command is resumable: run it again after fixing whatever failed. Remove `BACKUP_ENCRYPTION_KEY_OLD` from the deployment environment
after success, then recreate the app with its new key. **Do not destroy the old
key**: S3, off-host copies and object versions are not rotated by this command.
Keep a versioned recovery-key record in separate secure storage for as long as
any archive still needs it. Rehearse a representative retained remote archive
with its original key before retiring any key. The previous key is deliberately
mapped only by the CLI override, not into the long-running app.

The same applies to `ENCRYPTION_SECRET` (TOTP secrets at rest): pin it to the old
value before rotating `SESSION_SECRET`.

### Rehearsing a restore

The backup panel's "restore tested" status used to be stamped by a table-of-contents
read — that proves the file is a well-formed archive, not that it loads. Set
`BACKUP_REHEARSE_URL` to a Postgres URL that may create and drop a scratch
database, then:

```bash
docker compose run --rm app rehearse-restore
```

It restores the newest dump into a unique `treckrr_rehearsal_<random>` database, checks the applied
migrations and the money tables, drops the scratch database and reports timings.
Only this stamps `restore_tested`; the cheap per-backup check now reports itself
separately as `archive_verified`.

Use a dedicated rehearsal server/role with CREATE DATABASE permission, not a
production database owner. The scratch name is unique per invocation; existing
databases are never dropped to make room. Status-file persistence failures make
the command fail even when the restore drill itself succeeded.

`BACKUP_REHEARSE_CRON` schedules isolated rehearsals; see
[backup schedules and restore rehearsals](operations-observability.md).

### Restore

**Restore** is available to administrators in the Backup panel and as an offline
CLI command. Both require typed confirmation. The panel accepts only the exact
configured `BACKUP_ENCRYPTION_KEY`, including any whitespace, before decryption
or restore. Archives encrypted with an old or different installation's key use
the offline CLI with that archive's key in `BACKUP_ENCRYPTION_KEY`. Pass that key
only to the two restore commands (export it in the shell and add
`-e BACKUP_ENCRYPTION_KEY` to each `docker compose run`) and leave the current key
in `.env`: the restarted app must keep encrypting new backups with the current
key and still be able to open the dumps made with it. Only restore
trusted archives: structural validation does not make embedded database SQL safe.
For the CLI, stop **all** app
instances and external schedulers first; leave PostgreSQL running:

```bash
docker compose stop app  # 120-second stop grace, not a forced kill
docker compose run --rm --no-deps app restore --test /backups/<file.dump.enc>
docker compose run --rm --no-deps app restore /backups/<file.dump.enc>
# Only after restore + reconciliation succeed and recovery checks pass:
docker compose up -d app
```

**Client and server must share a PostgreSQL major.** The image ships one client
major (PostgreSQL 18). Before any side effect — in the GUI before maintenance
starts, in the CLI before anything is staged, and in a rehearsal before the
scratch database is created — the restore compares `pg_restore --version` with
the server's version and refuses a mismatch, naming both versions. A PostgreSQL 16
installation must first follow the
[PostgreSQL major upgrade](upgrade-validation.md#postgresql-major-upgrades).

Serving binaries hold a database advisory lease; the CLI refuses a restore while
a participating app is running. The GUI drains local requests and background
maintenance, admits only one restore, and refuses while another participating
instance is present. **First upgrade:** older binaries do not hold this lease;
stop every older instance before relying on the safeguard. These leases do not
replace fencing/stop procedures for other writers or a database connection loss.
A failed or uncertain GUI restore/reconcile keeps maintenance enabled; inspect
logs and complete recovery before restarting. A successful explicit restore
migrates the schema and invalidates all restored sessions and WebAuthn challenges.
The restore transaction itself omits their archived rows, so a crash immediately
after the restore commit cannot resurrect a revoked login.
Review restored passwords, disabled accounts, recovery credentials and revoked
share links against post-backup security changes before reopening access.

An older archive can lack tables that the running schema references. If the
preflight reports a target-only dependency, use a fresh database on the same
PostgreSQL major. Create it from template0, owned by the recovery role. Keep
the original database and its backup intact. Stop writers and supply the
fresh database's connection string as DATABASE_URL to the one-off process:

```bash
docker compose run --rm --no-deps -e DATABASE_URL app restore --into-empty /backups/<file.dump.enc>
```

Set DATABASE_URL in the calling shell to the fresh destination before running
this command. The mode checks that the database is empty and omits the archive
cleanup commands. The CLI migrates the recovered schema, invalidates logins and
holds restored mail. Verify balances, invoice snapshots, the migration ledger
and held-mail counts with delivery disabled before pointing serving instances
at the recovered database. Retain the former database for rollback. A restore
that stops between the archive commit and reconciliation leaves a durable
marker. On the next boot the server holds all unfinished mail before starting
senders or accepting requests.

### Archive size and S3

Online archives and dump output are capped at **128 MiB**, with one memory-heavy
backup operation admitted per app process. This also bounds S3 downloads and
verification; an oversized archive is rejected without deleting it. Older larger
archives remain recoverable via an offline CLI process with explicitly provisioned
RAM/tmp space and `BACKUP_CLI_MAX_BYTES` (bytes, 1 MiB–16 GiB). Pass this only to that
process (for Compose, `run -e BACKUP_CLI_MAX_BYTES ...` with the value supplied in
the environment), and raise that one-off container's memory/tmpfs limits in a
reviewed local override. Raising this variable alone does **not** allocate RAM.
The current whole-archive format needs several times the archive size plus the
64 MiB key-derivation workspace. Do not run overlapping CLI jobs in a live app's
memory budget.

S3 requires a normalized, installation-unique prefix. New objects carry a stable
ownership marker and are created conditionally, so a collision is reported rather
than overwritten. Retention is limited to owned flat `treckrr-*.dump.enc` objects
under that prefix and never deletes objects younger than 24 hours (or with unknown
dates). Existing untagged objects remain readable but are never auto-pruned.
`S3_KEEP=0` keeps everything. Scope the S3 credentials to the same prefix.
Retention env values seed the GUI settings only on first boot; existing GUI values
remain authoritative.

---

## Verified release images

The release workflow (`.github/workflows/docker-publish.yml`) runs as follows:

1. It builds the candidate without any build cache. The Go build is cross-compiled, so only the runtime stage's package steps run under emulation for arm64.
2. It pushes the candidate under a tag of its own run.
3. Trivy scans the exact platform manifest for amd64 and for arm64. Trivy is a pinned binary whose checksum the workflow checks (`.github/scripts/install-trivy.sh`; Dependabot does not move that pin).
4. Only when both pass, it signs:
   - build provenance for the multi-arch index digest;
   - a CycloneDX SBOM for each platform manifest.

   Both attestations are stored next to the image in GHCR.
5. Promotion moves the release tags to that same index without rebuilding, and only once the GitHub environment `release` approves it.

Promotion refuses in these cases:
- the ref has moved on since the run started;
- a `v*` tag's commit is not on `main`;
- the candidate is not an image index;
- after the retag, any tag does not name the verified digest.

**Set up the `release` environment once (Settings → Environments):**
- add a required reviewer;
- restrict deployment branches and tags to `main` and `v*`.

If the environment does not exist, GitHub creates it on the first run without protection, and promotion then waits for nobody. A run approved after `main` has moved on refuses to promote, so always approve the newest run.

Repository names are lowercased for registry use. Tags, including `sha-*`, are mutable aliases, so pin production to the digest the workflow summary names. Before deploying, verify that digest against the commit approved for release:

```bash
gh attestation verify oci://ghcr.io/d0linger/treckrr@sha256:<index-digest> \
  --repo d0linger/Treckrr \
  --signer-workflow d0linger/Treckrr/.github/workflows/docker-publish.yml \
  --source-ref refs/heads/main --source-digest <commit> \
  --deny-self-hosted-runners
```

- For a release tag, use `--source-ref refs/tags/vX.Y.Z`.
- To check the package inventory, run the same command against the platform digest the host runs (from `docker buildx imagetools inspect`), adding `--predicate-type https://cyclonedx.org/bom`.
- Then set `TRECKRR_TAG=sha-<short>@sha256:<index-digest>`.

Serialized promotion rejects superseded branch refs. Publish semantic-version tags in order, so a historical release does not move a minor-version alias back.

The weekly supply-chain job rescans the published digest and, when configured,
repository variable `PRODUCTION_IMAGE_DIGEST` (`sha256:...`, the multi-arch index)
without rebuilding. Update that variable after each deployment. An unset value
reports unknown deployed-image coverage; scanning `latest` is not deployment
inventory. Candidate tags from failed gates must never be selected for deployment.

Before promoting `dev` to `main`, the [production-impact review](release-impact.md)
records the exact compared commits and the data, manual-step and rollback
conclusions.

---

## Health, readiness and metrics

| Endpoint | Auth | Purpose |
| --- | --- | --- |
| `GET /livez` | public | Process is alive. **No database call** — a DB outage must not make an orchestrator kill a healthy container. |
| `GET /readyz` | public | App **and** database reachable. Returns 503 during a restore. |
| `GET /healthz` | public | Legacy alias of `/readyz`. |
| `GET /metrics` | Bearer token | Prometheus text format. Only registered when **METRICS_TOKEN** is set and at least 16 characters. |

The container's own `HEALTHCHECK` polls `/healthz` every 30 s.

Metrics cover process state (`treckrr_uptime_seconds`, `go_goroutines`,
`go_memstats_*`) and the connection pool — `treckrr_db_connections_open`,
`_in_use`, `_idle`, `_max_open`, plus `treckrr_db_wait_total` and
`treckrr_db_wait_seconds_total`. Those two are the ones to alert on: they only
move when requests are queuing for a connection.

```bash
curl -H "Authorization: Bearer $METRICS_TOKEN" http://localhost:8080/metrics
```

Ready-made monitoring: import [`grafana/treckrr.json`](grafana/treckrr.json)
into Grafana (backup and restore-test age, HTTP classes and p95, database pool,
sign-in protection, mail and maintenance) and load
[`prometheus/treckrr-alerts.yml`](prometheus/treckrr-alerts.yml) as
Prometheus rules (backup failed or stale, overdue restore test, server errors,
panics, failed sign-ins, mail backlog, saturated pool, failing maintenance).
A test keeps both files limited to series the app actually emits.

---

## Running behind a reverse proxy

Forward the standard headers and tell the app to trust them:

```
proxy_set_header Host              $host;
proxy_set_header X-Real-IP         $remote_addr;
proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;
```

```bash
COOKIE_SECURE=true
ALLOW_INSECURE_HTTP=false
TRUST_PROXY=true
TRUSTED_PROXIES=10.0.0.5/32        # the proxy's address — see below
RP_ID=treckrr.example.org          # host only, no scheme
RP_ORIGIN=https://treckrr.example.org
```

- **Set TRUSTED_PROXIES.** The app refuses to start with `TRUST_PROXY=true` and
  an empty allow-list. Restrict it to your proxy, or set
  `HOST_BIND=127.0.0.1` — but only when the proxy is installed natively on this
  host or runs with `network_mode: host`. A proxy in its own container on a bridge
  network cannot reach the host's loopback; put it on the same Docker network as
  the app and point it at `app:8080` instead, publishing no host port at all.
- **X-Forwarded-For is read right-to-left.** The right-most entry is the address
  the proxy actually observed; earlier ones are client-supplied. This assumes
  exactly one trusted hop.
- **RP_ID / RP_ORIGIN must match the browser's URL**, or passkeys silently fail.
- **Cookies** fail closed to `Secure` and get the `__Host-` prefix. The only
  plain-HTTP exception is the explicit local-development combination
  `COOKIE_SECURE=false`, `TRUST_PROXY=false`, `ALLOW_INSECURE_HTTP=true`.
- **Choose one HSTS owner.** By default the app sends
  `max-age=31536000; includeSubDomains` over HTTPS. If the TLS proxy sets this
  header on every response, set `PROXY_SETS_HSTS=true` when deploying Treckrr.
  At the public origin, `curl -sSI https://your-host/login` should return exactly
  one `Strict-Transport-Security` field with the policy you chose.

---

## Rootless and hardened deployment

The database uses the digest-pinned official PostgreSQL 18 Alpine image. Since
21 December 2026 the pin is `8b91ad9fee48…` (PostgreSQL 18.7 on Alpine 3.25.1,
BusyBox 1.38.0-r9, OpenSSL 3.5.10-r0, libxml2 2.13.9-r5). It replaced
`0115267ab5a5…` (Alpine 3.24.4), whose BusyBox, OpenSSL and libxml2 packages
were below Alpine's security fixes.
The scheduled supply-chain workflow scans this exact Compose reference for both
supported architectures. Its application-image results do not cover the database.
On 21 December 2026, Trivy 0.77.0 scans of AMD64 and ARM64 (High/Critical,
fixable only) each reported:
- 3 Alpine package detections: one remaining BusyBox advisory, which affects
  busybox, busybox-binsh and ssl_client. The same scan of the previous digest
  reported 21.
- 31 detections in the Go standard library embedded in gosu. Only an upstream
  rebuild of the official image can fix these.

Before moving the pin, check the entire candidate image, including gosu, with
current advisory data. Run the PG18 financial and restore tests, and update the
Compose profiles and the billing parity harness together.
[Alpine 3.25 security data](https://secdb.alpinelinux.org/v3.25/)

The shipped Compose file is hardened by default; nothing below needs to be
switched on.

| | app | db |
| --- | --- | --- |
| User | non-root, UID **10001** | postgres (UID 70) |
| Root filesystem | `read_only: true` | writable (data dir) |
| Capabilities | `cap_drop: ALL` | default set |
| `no-new-privileges` | yes | yes |
| Memory / PID limit | 768 MB / 128 | 1 GB / 256 |
| Writable paths | `tmpfs /tmp`, capped at 320 MB | `pgdata` volume |

The app writes nothing to disk — state is in PostgreSQL, logs go to stdout — so
the root filesystem stays read-only. `/tmp` is a **capped** tmpfs because
multipart uploads spill there, and a tmpfs is RAM: uncapped, a large upload
writes its way into host memory instead of failing cleanly.

The database port is **not published**. The app port uses `HOST_BIND`: the plain
HTTP source-build profile defaults to `127.0.0.1`, and GHCR defaults to
`0.0.0.0` for existing remote TLS proxy deployments. `.env.example` explicitly
sets loopback for both; change it when your TLS proxy runs on another host.

Everything works the same under rootless Docker or Podman.

---

## Database role

The PostgreSQL image creates `POSTGRES_USER` as a superuser. New installations
should use a separate `APP_DB_USER` / `APP_DB_PASSWORD` in `DATABASE_URL`.
On the first start of an empty volume, `deploy/postgres-init/10-app-role.sh`
creates that role with database/schema ownership for migrations and restores,
without superuser, role creation, database creation, replication or RLS bypass.
The app warns at startup while its connection still uses a superuser.

Existing volumes and credentials stay unchanged. They need a backup and a
rehearsed ownership conversion before switching `DATABASE_URL`; follow the
[database role and recovery guide](../deploy/database-role.md). The optional
`BACKUP_REHEARSE_URL` needs a separate role allowed to create scratch databases.

The shipped Compose files reach the database on the internal network with
`sslmode=disable`. For a database elsewhere, set `sslmode=verify-full` and
`sslrootcert` (the CA certificate of the server) in `DATABASE_URL` and
`BACKUP_REHEARSE_URL`. The app and the PostgreSQL tools then check the
certificate and the host name. Mount the certificate file read-only into the app
container, readable for UID 10001, and give its path inside the container.

Avoid `sslmode=verify-ca`: with a root certificate it does not check the host
name. In this mode, if no root certificate is configured at all, the app now
checks the name, which earlier versions did not, and does not start on a
mismatch.
