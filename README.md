<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/hero-dark.svg">
    <img src="assets/readme/hero-light.svg" width="100%" alt="Treckrr: neighbours share tractors and implements, every job is priced from one agreed rate basis, and the year closes with § 11 UStG invoices. Beside it, a booking sheet: 130 PS tractor plus 3 m harrow, 90.30 €/h, 4.5 h = 406.35 €.">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/d0linger/treckrr/actions/workflows/ci.yml"><img src="https://github.com/d0linger/treckrr/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/d0linger/treckrr/actions/workflows/security.yml"><img src="https://github.com/d0linger/treckrr/actions/workflows/security.yml/badge.svg" alt="Security"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-e05910.svg" alt="License: MIT"></a>
  <img src="https://img.shields.io/badge/Go-1.26.6+-00ADD8?logo=go&logoColor=white" alt="Go 1.26.6+">
  <img src="https://img.shields.io/badge/PostgreSQL-18-336791?logo=postgresql&logoColor=white" alt="PostgreSQL 18">
  <img src="https://img.shields.io/badge/PWA-offline--capable-115638" alt="PWA, offline-capable">
</p>

**Treckrr** is a self-hosted ledger for a machinery-sharing group: a handful of
neighbouring farms that lend each other tractors and implements and settle up once
a year. Bookings are priced from one agreed rate basis, so nobody argues about the
hourly rate, and each neighbour's year closes with a frozen invoice that satisfies
§ 11 UStG.

> The app's interface is German, so the screenshots are too. Every asset is
> served locally (no CDN, no tracking, strict CSP), so the data stays on your server.

## See it

> The screenshots follow your GitHub theme: light on light, dark on dark.

<table>
<tr>
<td align="center"><b>Sign-in</b></td>
<td align="center"><b>Overview</b></td>
<td align="center"><b>Receipt</b></td>
<td align="center"><b>Rate basis</b></td>
</tr>
<tr>
<td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/img/login-m-dark.png"><img alt="Sign-in with password or passkey" src="docs/img/login-m-light.png" width="200"></picture></td>
<td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/img/dashboard-m-dark.png"><img alt="Year overview with per-neighbour balances" src="docs/img/dashboard-m-light.png" width="200"></picture></td>
<td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/img/beleg-m-dark.png"><img alt="Receipt with itemised bookings, payments and open balance" src="docs/img/beleg-m-light.png" width="200"></picture></td>
<td><picture><source media="(prefers-color-scheme: dark)" srcset="docs/img/grundlagen-m-dark.png"><img alt="Rate basis with tractors, load levels and implements" src="docs/img/grundlagen-m-light.png" width="200"></picture></td>
</tr>
</table>

<p align="center"><b>Year overview</b>: every neighbour's cost and payment state for the billing year, with batch invoicing and export</p>
<p align="center"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/img/dashboard-dark.png"><img alt="Year overview: total cost, per-neighbour balances and payment state" src="docs/img/dashboard-light.png" width="760"></picture></p>

## How it works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/readme/how-it-works-dark.svg">
    <img src="assets/readme/how-it-works-light.svg" width="100%" alt="Rate basis, booking, billing year, invoice, payment: a booking is priced from the rate basis, collected in the neighbour's billing year, frozen into an invoice and settled by bank import or dunning.">
  </picture>
</p>

A booking is priced from the rate basis, not typed in by hand. The tractor
contributes its power at the load level chosen for the job, and every implement on
the rig adds its working width:

```
tractor rate  =  PS            ×  cost per PS   (of the load level)
machine rate  =  working width ×  cost per metre
rig rate      =  tractor rate  +  Σ machine rates
booking cost  =  hours         ×  rig rate
```

Worked example: a 130 PS tractor at the medium load level (0.36 €/PS) pulling a
3.0 m power harrow (14.50 €/m) for 4.5 hours:

```
tractor   130 × 0.36  =  46.80 €/h
harrow    3.0 × 14.50 =  43.50 €/h
rig                   =  90.30 €/h
booking   4.5 × 90.30 = 406.35 €
```

Jobs that aren't billed by the hour use a **unit** instead (hectares, cubic
metres, a flat charge) with quantity × unit price. A rig can also be billed
without a tractor, for work the customer's own tractor pulls.

- **Exact to the cent.** Every step is decimal arithmetic rounded to two places,
  never binary floating point. The cost model lives in `internal/calc` and is
  unit-tested against the spreadsheet the app replaced.
- **Rates don't move history.** Past bookings keep the price they were booked at.
  After a rate change, the **Recalculation** view shows every affected booking
  old → new so the change is applied deliberately, and bookings on an issued
  invoice are left alone.
- **Invoices are frozen.** Issuing an invoice takes a § 11 UStG snapshot with a
  sequential number. Corrections are storno and credit notes, never silent edits.

## What's inside

**Bookings**

- Tractors, implements, rigs and helpers with their own man-hour rate, travel surcharges and fuel adjustments.
- Capture by form, quick-entry table, bounded recurring series, start/end time or stopwatch, copy-from-existing or CSV import with preview, with a duplicate warning.
- Hour-meter readings, a field reference per neighbour, receipt photos shared straight from the phone, and an on-site signature.
- QR labels on tractors and rigs open a booking draft and stay valid when the rate basis is copied for a new year. Offline capture replays under the user who captured it when the connection returns.
- List, calendar and saved views, bulk actions, and storno that voids without deleting.

**Rate bases**

- One basis per year: tractors by PS and load level, implements by working width or unit, a billing increment and minimum time.
- Compare two bases side by side, lock one, raise it by a percentage, or import a published rate list with a diff preview. Surcharges and self-cost figures carry over.
- Standing price terms per neighbour, a printable price sheet and an explicit self-cost calculator per machine.

**Billing and payments**

- A billing year per neighbour with ledger positions, reversible payment cancellations, carry-forward, members carried over from last year, a closing checklist and archiving.
- Several immutable invoices per neighbour and year, plus storno, credit notes and payment requests. **Batch issuing** issues a whole year at once and shows what would be issued, blocked or skipped.
- Austrian VAT modes: small-business exemption (with its turnover ceiling), flat-rate § 22, or standard taxation.
- PDF, due date and GiroCode (EPC QR) for the open amount on the invoice page and in the PDF, the same code on reminders, e-mail through a retrying outbox, and validated ebInterface XML.
- Payments with bank-statement import (camt.052/054, MT940) and IBAN matching, installment plans, Skonto and credit handling. A credit that may already be recorded by hand, or imported from another file format, waits for a decision instead of being booked twice: link it to the recorded payment, which can be undone, or book it as well.
- Dunning with a recorded ladder, per-neighbour terms, fees, grace periods and batch runs.

**For the neighbours**

- Expiring, revocable receipt links. The portal shares the running statement before invoicing and collects feedback.
- A neighbour portal: one link per neighbour across all years with balance, invoices (PDF, GiroCode), running statement and price sheet. Optionally the neighbour can ask for a job, report hours on a machine they drove themselves, or propose new contact data. Nothing is booked or changed until the operator decides in the request inbox.
- An account statement across all years, as a page, a PDF or an e-mail.
- Due dates as a subscribable ICS calendar feed.

**Reports and exports**

- Statistics per year and across years, with a date window, drilldown, machine margin and per-unit metrics.
- An annual report PDF, a journal and VAT return, open invoices by age, and a data-quality work queue.
- Accounting exports with BMD NTCS and RZL presets, native XLSX and CSV, and a document archive ZIP.

**Access, audit and privacy**

- Password with optional TOTP and recovery codes, passkeys, and admin / editor / viewer roles. A second factor can be required per role.
- Session management with per-device revocation, and notifications about security events.
- An append-only audit log, enforced by a database trigger and chained with hashes so tampering shows. Retention is staggered: 1 year operational, 7 years for § 132 BAO records.
- GDPR subject-access export, anonymisation that keeps tax records intact, and a retention assistant for archived neighbours.

**Running it**

- Encrypted backups on a schedule, an optional off-box S3 target, real restore rehearsals and key rotation.
- A system status page, an opt-in update notice, a mail operations centre and Prometheus metrics.
- An installable PWA with home-screen shortcuts, full-text search with typo tolerance, a built-in glossary, and light and dark themes.

Server-rendered Go templates with vanilla JS: no frontend build step and no CDN.

## Quick start

Requirements: Docker with Compose v2. Nothing else on the host, since everything
builds and runs in containers.

```bash
git clone https://github.com/d0linger/treckrr.git && cd treckrr
cp .env.example .env
openssl rand -hex 32   # → SESSION_SECRET
openssl rand -hex 32   # → BACKUP_ENCRYPTION_KEY (optional, enables backups)
```

For a fresh installation, set **SESSION_SECRET**, **ADMIN_PASSWORD**,
**POSTGRES_PASSWORD** and a separate **APP_DB_PASSWORD** in `.env`. Put the
application password in **DATABASE_URL**, using the `APP_DB_USER` role from
`.env.example`. The app refuses the documented placeholder secrets.

```bash
docker compose up -d
```

Open **http://localhost:8080** and sign in as `admin`. You are asked to change the
bootstrap password on first sign-in. The local source-build profile allows direct
HTTP on loopback for development; don't reuse that setting in production.

> **Upgrading?** An existing PostgreSQL 16 installation must follow the
> [PostgreSQL major upgrade](docs/upgrade-validation.md#postgresql-major-upgrades)
> first. Existing databases need the [role conversion](deploy/database-role.md)
> before switching credentials. Migrations run at startup and are forward-only, so
> take a backup before every upgrade.

### Prebuilt image (production)

Multi-arch (amd64 + arm64) images are published to GHCR:

```bash
TRUSTED_PROXIES='REPLACE_WITH_PROXY_SOURCE_IP_OR_CIDR' \
TRECKRR_TAG='sha-REPLACE_WITH_REVIEWED_COMMIT' \
docker compose -f docker-compose.ghcr.yml up -d
```

This is the production/TLS path: it forces Secure cookies, enables proxy trust,
and requires `TRUSTED_PROXIES` and an explicit `TRECKRR_TAG`. Use a reviewed
release or per-build tag, and append `@sha256:<reviewed-digest>` for an immutable
deployment. `TRECKRR_IMAGE` overrides the repository (default
`ghcr.io/d0linger/treckrr`).

### Practice instance

Issued invoices, numbering and storno cannot be undone, so try workflows on a
separate practice stack first. It runs beside the real one with its own project
name, database volume and port, reads no `.env`, and starts with invented sample
data (four neighbours, a rate basis, bookings and payments):

```bash
make demo          # or: docker compose -f compose.demo.yml up -d --build --wait
                   #     docker compose -f compose.demo.yml exec -T db psql -U treckrr_demo -d treckrr_demo -v ON_ERROR_STOP=1 < demo/seed.sql
```

Open **http://localhost:8090** and sign in as `admin` / `uebung-admin-2026`.
`DEMO_MODE=true` puts a banner on every page and a watermark on every PDF, and
switches off e-mail, S3 off-box backups and restore rehearsals even if real
credentials end up in its environment. `make demo-down` stops it; `make demo-reset`
deletes its data so the next start is fresh.

## Configuration

| Required | Purpose |
| --- | --- |
| **DATABASE_URL** | Postgres DSN (URL or keyword/value form), using the non-superuser application role |
| **SESSION_SECRET** | Signing key, at least 32 characters, not the placeholder |
| **ADMIN_PASSWORD** | Bootstrap admin password, changed at first sign-in |
| **POSTGRES_PASSWORD** | Bootstrap superuser password, separate from the application password |

<details>
<summary><b>All environment variables</b></summary>

| Variable | Description | Default | Required |
| --- | --- | --- | --- |
| **DATABASE_URL** | Postgres DSN (URL or keyword/value form) | — | Yes |
| **SESSION_SECRET** | Signing key, min. 32 chars, not the placeholder | — | Yes |
| **ADMIN_PASSWORD** | Bootstrap admin password, changed at first login | — | Yes |
| **POSTGRES_PASSWORD** | Bootstrap superuser password; separate from the application password | — | Yes |
| **POSTGRES_USER** / **POSTGRES_DB** | Bootstrap superuser and database name | `treckrr` | No |
| **APP_DB_USER** / **APP_DB_PASSWORD** | Optional non-superuser role created only for an empty volume; set matching `DATABASE_URL` credentials | — (`.env.example`: `treckrr_app`) | No |
| **TRECKRR_TAG** / **TRECKRR_IMAGE** | Reviewed GHCR tag, optionally with digest; image repository override | No tag default / `ghcr.io/d0linger/treckrr` | Tag required for GHCR |
| **ADMIN_USERNAME** | Bootstrap admin login name. Created only while no active admin exists; a restart never promotes an existing account with this name | `admin` | No |
| **APP_PORT** | Port inside the container | `8080` | No |
| **HOST_PORT** | Published port on the host | `8080` | No |
| **HOST_BIND** | Host interface to bind; a remote TLS proxy needs an explicitly reachable address | `127.0.0.1` (source build) / `0.0.0.0` (GHCR) | No |
| **COOKIE_SECURE** | Force the `Secure` cookie flag | `true` (local Compose overrides to `false`) | No |
| **ALLOW_INSECURE_HTTP** | Explicit direct-HTTP opt-in for local development only | `false` (local Compose sets `true`) | No |
| **TRUST_PROXY** | Honour `X-Forwarded-For` / `-Proto` from a reverse proxy | `false` | No |
| **TRUSTED_PROXIES** | Comma-separated CIDRs allowed to set forwarded headers | — | No |
| **ENCRYPTION_SECRET** | Data-at-rest key for TOTP secrets; pin to the OLD value before rotating `SESSION_SECRET` | `SESSION_SECRET` | No |
| **RP_ID** / **RP_ORIGIN** | WebAuthn relying party host and origin; must match the browser URL | `localhost` / `http://localhost:8080` | No |
| **ADMIN_PASSWORD_RESET** | Break-glass for ONE start: reset the bootstrap admin's password to ADMIN_PASSWORD, make the account admin again, revoke its sessions and passkeys. Set back to `false` afterwards | `false` | No |
| **BACKUP_ENCRYPTION_KEY** | Min. 16 chars; empty disables backups entirely | — | No |
| **BACKUP_DIR** / **BACKUP_STATUS_FILE** | Dump directory and status file | `/backups` | No |
| **BACKUP_KEEP** | Dumps to retain — seeds the GUI value on first boot only, after that Admin → Backup wins | `7` | No |
| **BACKUP_ENCRYPTION_KEY_OLD** | Previous key, for `rotate-key` (see [operations](docs/operations.md#rotating-the-backup-key)) | — | No |
| **BACKUP_REHEARSE_URL** | Postgres URL allowed to create/drop a scratch DB; enables real restore rehearsals | — | No |
| **BACKUP_REHEARSE_CRON** | Optional 5-field cron for isolated restore rehearsals; requires rehearsal URL, backup key and a local dump. Empty keeps manual-only operation | — | No |
| **S3_ENDPOINT** / **S3_BUCKET** | Off-box backup target; empty disables it | — | No |
| **S3_KEEP** | Objects to keep in the bucket, 0 = all; seeds the GUI value on first boot only | `0` | No |
| **S3_ACCESS_KEY** / **S3_SECRET_KEY** / **S3_PREFIX** | S3 credentials and mandatory installation-unique key prefix when S3 is enabled | — | No |
| **S3_USE_SSL** | TLS for the S3 endpoint | `true` | No |
| **SMTP_HOST** / **SMTP_FROM** | E-mail delivery; both must be set to enable it | — | No |
| **SMTP_PORT** / **SMTP_USER** / **SMTP_PASSWORD** | SMTP credentials | `587` | No |
| **SMTP_STARTTLS** | Use STARTTLS | `true` | No |
| **METRICS_TOKEN** | Min. 16 chars; enables `GET /metrics` behind a bearer token | — | No |
| **DEMO_MODE** | `true` marks a practice instance: banner, PDF watermark, and mail, S3 and rehearsals forced off | `false` | No |
| **UPDATE_CHECK** | `true` looks up the newest release once a day and notifies administrators; otherwise the app only contacts the services you configure, such as mail and S3 | `false` | No |
| **UPDATE_CHECK_URL** | Release feed for the update check (https only) | GitHub releases API | No |
| **RETENTION_YEARS** | Full calendar years after which an archived neighbor is offered for anonymization in the retention assistant (1–30); never anonymized automatically | `7` | No |
| **LOG_FORMAT** / **LOG_LEVEL** | `text`\|`json`, `debug`\|`info`\|`warn`\|`error` | `text` / `info` | No |

</details>

Switches take `true` or `false` (also `1`/`0`, `yes`/`no`, `on`/`off`). Any other
value stops the start with a message that names the variable.

The backup schedule is a cron expression set in **Admin → Backup**, not an
environment variable.

## Operating Treckrr

The [operations guide](docs/operations.md) holds the full procedures:

| Task | Where |
| --- | --- |
| Data volumes and what to copy off-box | [Data volumes](docs/operations.md#data-volumes) |
| Rotate the backup key without orphaning old dumps | [Rotating the backup key](docs/operations.md#rotating-the-backup-key) |
| Prove a dump really loads | [Rehearsing a restore](docs/operations.md#rehearsing-a-restore) |
| Restore from the panel or the offline CLI | [Restore](docs/operations.md#restore) |
| Upgrade PostgreSQL 16 → 18 and validate a release | [Upgrade validation](docs/upgrade-validation.md) |
| Put it behind nginx, Caddy or Traefik | [Reverse proxy](docs/operations.md#running-behind-a-reverse-proxy) |
| Health endpoints, Prometheus and Grafana | [Health and metrics](docs/operations.md#health-readiness-and-metrics) |
| Pin a scanned, verified image digest | [Release images](docs/operations.md#verified-release-images) |

Health checks for orchestrators: `GET /livez` (process only, no database call)
and `GET /readyz` (app and database, 503 during a restore). The shipped Compose
file already runs the app as a non-root user with a read-only root filesystem, all
capabilities dropped and memory limits. It works the same under rootless Docker
or Podman.

## Roles and security

| Role | Can | Cannot |
| --- | --- | --- |
| **admin** | everything, plus users, company data, audit log and backups | — |
| **editor** | create and edit bookings, neighbours, rate bases, invoices, payments | reach anything under `/admin` |
| **viewer** | read everything, export CSV/PDF | any change except to their own account (password, 2FA, passkeys, sessions) |

Every account has exactly one role. This is a single-tenant ledger where
everyone who signs in sees the whole ledger. A viewer's write attempt is refused
server-side, not just hidden in the UI. An admin can reset another user's
password or 2FA; both end that user's sessions immediately.

- **Sign-in:** bcrypt passwords with constant-cost failures, sessions stored only
  as SHA-256 hashes (sliding 30 days, hard cap 90). TOTP seeds are encrypted at
  rest, and passkeys require user verification. Rate limits by IP and by account
  live in PostgreSQL, so they survive a restart.
- **Requests:** HMAC-bound CSRF tokens, a strict CSP without `unsafe-inline`,
  `frame-ancestors 'none'`, COOP/CORP and HSTS over HTTPS.
- **Records:** the audit log is append-only by database trigger. Neighbours and
  years that carry financial history cannot be deleted (`ON DELETE RESTRICT`).
  GDPR erasure is pseudonymisation, so § 132 BAO records stay intact.
- **Known edge:** with go-webauthn 0.18, a client that returns *unsolicited*
  extension outputs fails the passkey ceremony by design. Password + TOTP remain
  the fallback, so if a passkey suddenly stops working after a browser update,
  check this first.

[SECURITY.md](SECURITY.md) lists every control, the operator hardening checklist
and the known limitations. Please report vulnerabilities privately there.

## Development and CI

```bash
go test ./...                    # unit tests
make test-unit                   # unit-only, explicitly
make check                       # needs an isolated TEST_DATABASE_URL, see CONTRIBUTING
```

`make check` runs race and tagged integration tests serially against a disposable
PostgreSQL 18 on the `treckrr-itest` network (`PG_MAJOR=16` for the legacy run).
[CONTRIBUTING.md](CONTRIBUTING.md) has the full workflow, including the billing
parity gate.

| Workflow | What it does |
| --- | --- |
| **CI** | `go vet`, `go test -race` against a real PostgreSQL service, `go build`, module verification and a tidiness check, golangci-lint |
| **Security** | gosec static scan and govulncheck, weekly as well as on push |
| **Supply chain** | Trivy over the repository *and* the built image, CycloneDX SBOM generated from the image |
| **E2E** | Playwright suite on a disposable stack (`node e2e/run.mjs`), then visual regression on a second fresh stack (`node e2e/run.mjs --visual`): ten key pages in light and dark, phone and desktop, against the baselines in `e2e/visual-baselines` (refresh with `node e2e/run.mjs --visual --update-snapshots` after an intended change). See the [E2E guide](e2e/README.md) |
| **Billing compatibility** | Before/after billing and migration parity against the pre-migration baseline |
| **Billing allocation fuzz** | Weekly randomized exploration of invoice allocation invariants |
| **Release impact** | Lists migration, configuration, deployment, billing and security changes for each pull request |
| **DeadCode** | Unreachable-function detection |
| **GODep / GitSecret** | Dependency review on PRs, gitleaks secret scanning |
| **Docker** | Multi-arch image (amd64 + arm64) to GHCR, gated on the tests passing, so a red build publishes nothing |

Every action is pinned to a full commit SHA, base images are pinned by digest,
and workflow tokens are least-privilege.

## License

MIT, see [LICENSE](LICENSE). Issues and pull requests are welcome; read
[CONTRIBUTING.md](CONTRIBUTING.md) first.
