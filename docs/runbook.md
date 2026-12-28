# InfraScope — Runbook

Operational procedures for a single-node InfraScope deployment. Run every command from the repository root, with a `.env` file in place (`make setup`, or `bash scripts/setup.sh`).

> **No `make`?** (e.g. Windows without WSL) Every target is a thin wrapper. Define the Compose prefix once and use the equivalents in the table:
>
> ```bash
> COMPOSE="docker compose --env-file .env -f deployments/docker-compose.yml"
> ```

## Quick reference

| Task | Make | Docker Compose equivalent |
|---|---|---|
| Start (build, wait until healthy) | `make up` | `$COMPOSE up -d --build --wait` |
| Start without the demo shop, for your own app | `make up-core` | `$COMPOSE up -d --build --wait otel-collector dashboard` |
| Start with internal ports exposed on localhost | `make up-debug` | `$COMPOSE -f deployments/docker-compose.debug.yml up -d --build --wait` |
| Container status and health | `make ps` | `$COMPOSE ps` |
| Follow logs (all, or one service) | `make logs` / `make logs S=otel-collector` | `$COMPOSE logs -f --tail=200 otel-collector` |
| Smoke test | `make smoke` | `bash scripts/smoke.sh` |
| Smoke test after `make up-core` | `make smoke-core` | `bash scripts/smoke.sh --core` |
| Check that your app's telemetry arrives | `make check-app S=checkout` | `bash scripts/check-app.sh checkout` |
| Generate load against the running stack | `make load RATE=20 DURATION=2m` | `$COMPOSE --profile load run --rm --no-deps -e RATE=20 -e DURATION=2m k6` |
| End-to-end telemetry test (needs a running stack) | `make test-pipeline` | see [tests/pipeline](../tests/pipeline/README.md) |
| Browser journeys (needs a running stack) | `make test-e2e` | see [tests/e2e](../tests/e2e/README.md) |
| Scenario S1: drop / restore the index | `make demo-reset` / `make demo-fix` | `$COMPOSE exec -T postgres psql -U postgres -d shop -c "DROP INDEX CONCURRENTLY IF EXISTS orders_customer_email_idx"` |
| Scenario S2: fail / stop failing a share of orders | `make demo-errors ERROR_RATE=0.2` / `make demo-errors-off` | `$COMPOSE exec -T demo-service /usr/local/bin/demo-service fault error_rate=0.2` (`fault off` to restore) |
| Scenario S3: slow down / restore `inventory` | `make demo-slow LATENCY=2s` / `make demo-slow-off` | `$COMPOSE exec -T inventory /usr/local/bin/inventory fault latency=2s` (`fault off` to restore) |
| Scenario S4: deploy a demo release and report it to DeployRadar | `make demo-deploy V=v2 ERROR_RATE=0.2` | `bash scripts/deploy-demo.sh v2 0.2` |
| Stop, keep data | `make down` | `$COMPOSE down` |
| Stop and **delete all data** | `make reset` | `$COMPOSE down -v --remove-orphans` |

## Health at a glance

1. **Containers:** `make ps`. Every service except `otel-collector` (scratch image, no shell) should show `healthy`.
2. **Dependencies as the API sees them:**

   ```bash
   curl -s http://localhost:8080/api/v1/status
   ```

   `status` is `ok`, `degraded` (an optional dependency such as ClickHouse is down) or `unavailable` (PostgreSQL is down). Each dependency is listed with its probe latency. Error details are in the API logs (`make logs S=api`), never in the response.
3. **Deeper inspection:** start with `make up-debug`. Then Prometheus is at <http://localhost:9090> (see *Status → Targets*), the collector's health is at <http://localhost:13133/>, and its metrics are at <http://localhost:8888/metrics>.

## Signals to check first

Query these in Prometheus (debug mode). A `*` stands for the signal type (`spans`, `log_records` or `metric_points`); the exact names can carry a `_total` suffix.

| Signal | Healthy | If not |
|---|---|---|
| `otelcol_receiver_refused_*` | flat | the collector is shedding load → [collector refusing data](#collector-is-refusing-or-dropping-data) |
| `otelcol_exporter_send_failed_*` | flat | a backend is rejecting or unreachable → check ClickHouse and Prometheus |
| `otelcol_exporter_queue_size / otelcol_exporter_queue_capacity` | well below 1 | an exporter is falling behind. Once the queue is full, new data is dropped. |
| `up{job=~"otel-collector\|clickhouse"}` | `1` | the scrape target is down |
| `ClickHouseProfileEvents_FailedInsertQuery` | not increasing | inserts are failing → check ClickHouse logs and disk |
| `prometheus_tsdb_head_series` | stable | cardinality is growing → look for a new high-cardinality label |
| `count by (service_name) (target_info)` | one series per reporting service | a service is not pushing metrics → check its OTLP endpoint |

## Incidents

### demo-service is unhealthy right after the first start

On its first start, demo-service creates and seeds the `shop` database (1M orders by default) *before* it starts listening, so its healthcheck fails until seeding finishes. The healthcheck allows a 300 s start period for this.

1. `make logs S=demo-service`. A `seeded demo data` record followed by `listening` means it recovered by itself. `make ps` then shows it healthy.
2. If `make up` gave up first, run it again. It is idempotent.
3. On Docker Desktop the VM's clock can jump forward (for example after the host sleeps), which uses up the start period early. If this keeps happening, lower `DEMO_SEED_ORDERS` in `.env` and run `make reset && make up`. A smaller table makes scenario S1's slowdown less pronounced.

### ClickHouse is down or unhealthy

**Symptoms:** trace and log views show *storage unavailable*; `/api/v1/status` reports `clickhouse` as down; the collector logs export errors.

1. `make ps`, then `make logs S=clickhouse`.
2. Check for an out-of-memory kill: `docker inspect --format '{{.State.OOMKilled}}' infrascope-clickhouse-1`.
3. Check disk space (see [disk usage](#disk-usage-keeps-growing)).
4. Restart: `$COMPOSE restart clickhouse`. The collector retries and flushes its queue.

**Data-loss bounds:** while ClickHouse is down, the collector keeps telemetry in each exporter's bounded sending queue and retries for up to 300 s per batch (`retry_on_failure.max_elapsed_time`). Data beyond the queue capacity or past the retry window is dropped and counted in `otelcol_exporter_send_failed_*`. Until Phase 4 the queue is in memory, so restarting the collector during an outage loses whatever was queued.

### ClickHouse schema incomplete

**Symptoms:** the status badge reports `clickhouse_schema` down while `clickhouse` is up, and the banner says trace and log storage is missing tables or indexes. Without a skip index, searches still return correct results, only more slowly. Without a table, the searches that read it fail.

1. Open **Platform status** in the dashboard; the status badge in the header links to it. It names each missing table or index and what it affects. The same report is at `GET /api/v1/diagnostics/schema` for a logged-in session.
2. **A missing table:** restart the collector. It creates missing tables when it starts (`create_schema: true`, [ADR-0004](decisions/0004-exporter-managed-clickhouse-schema.md)): `$COMPOSE restart otel-collector`.
3. **A missing index:** the collector never alters a table that exists, so add the index back from its definition in the committed DDL, `apps/api/internal/clickhouse/testdata/schema/<table>.sql`, then build it for the data already stored. For `idx_duration` on `otel_traces`:

   ```bash
   $COMPOSE exec clickhouse sh -c 'clickhouse-client --user "$CLICKHOUSE_USER" --password "$CLICKHOUSE_PASSWORD" -q "ALTER TABLE otel.otel_traces ADD INDEX idx_duration Duration TYPE minmax GRANULARITY 1"'
   $COMPOSE exec clickhouse sh -c 'clickhouse-client --user "$CLICKHOUSE_USER" --password "$CLICKHOUSE_PASSWORD" -q "ALTER TABLE otel.otel_traces MATERIALIZE INDEX idx_duration"'
   ```

   New data is indexed as soon as the index exists; `MATERIALIZE INDEX` builds it for older parts in the background.
4. The check turns green at the next status refresh, within 15 s.

### Collector is refusing or dropping data

- **Refused** (`otelcol_receiver_refused_*` rising): `memory_limiter` is over its limit (`limit_mib` in `telemetry/otel-collector.yaml`). Raise the limit together with the container's memory, or reduce load. SDKs receive a retryable error and back off, so short bursts are absorbed.
- **Failed** (`otelcol_exporter_send_failed_*` rising): the backend rejected the data or was unreachable. `make logs S=otel-collector` shows the reason. A schema mismatch after a collector upgrade appears here (see [ADR-0004](decisions/0004-exporter-managed-clickhouse-schema.md)).
- **Config errors:** the collector exits at startup. `make logs S=otel-collector` names the offending key. Component names change between releases; for example `otlphttp` is now `otlp_http`.

### Prometheus is not receiving application metrics

1. `count by (service_name) (target_info)` should list each service.
2. Confirm that Prometheus started with `--web.enable-otlp-receiver` (`$COMPOSE config | grep otlp`).
3. Collector logs showing HTTP 4xx from Prometheus usually mean out-of-order samples older than `storage.tsdb.out_of_order_time_window` (30 m), or an invalid metric or label name.

### Disk usage keeps growing

1. Volume sizes: `docker system df -v | grep infrascope`.
2. ClickHouse table sizes:

   ```bash
   $COMPOSE exec clickhouse sh -c 'clickhouse-client --user "$CLICKHOUSE_USER" --password "$CLICKHOUSE_PASSWORD" -q "
     SELECT table, formatReadableSize(sum(bytes_on_disk)) AS size, sum(rows) AS rows
     FROM system.parts WHERE active AND database = '\''otel'\''
     GROUP BY table ORDER BY sum(bytes_on_disk) DESC"'
   ```

3. **Shorten telemetry retention.** `TELEMETRY_TTL` only applies when the tables are *created* (ADR-0004), so existing tables have to be altered as well. Check the current clause with `SHOW CREATE TABLE otel.otel_traces` first. For example, to change from 3 days to 1:

   ```sql
   ALTER TABLE otel.otel_traces             MODIFY TTL toDateTime(Timestamp) + toIntervalDay(1);
   ALTER TABLE otel.otel_traces_trace_id_ts MODIFY TTL toDateTime(Start)     + toIntervalDay(1);
   ALTER TABLE otel.otel_logs               MODIFY TTL toDateTime(Timestamp) + toIntervalDay(1);
   ```

   Then set `TELEMETRY_TTL=24h` in `.env`, so that a later `make reset` recreates the tables consistently.
4. **Emergency:** drop whole days at once (partitions are daily): `ALTER TABLE otel.otel_logs DROP PARTITION '2026-10-27';`
5. **Prometheus:** lower `storage.tsdb.retention.time` or `.size` in `telemetry/prometheus.yaml`, then `$COMPOSE restart prometheus`.

### Logging in fails

- **`401 Invalid username or password`:** the account is `INFRASCOPE_ADMIN_USER` / `INFRASCOPE_ADMIN_PASSWORD` from `.env`, created when the API starts. To reset the password, change it in `.env` and run `$COMPOSE up -d api`. On startup the API replaces the hash and revokes every existing session (`admin account ready … outcome=password_changed` in `make logs S=api`).
- **Renamed the admin?** Changing `INFRASCOPE_ADMIN_USER` creates the new account at the next start and removes every other account with its sessions, so a previous name, and a placeholder password with it, stop working. The API logs `removed accounts other than the configured admin` with the names.
- **`429 Too many login attempts`:** each client gets 5 attempts, then one more every 12 seconds. Wait for the `Retry-After` header's number of seconds.
- **`403 forbidden`:** a state-changing request carried an `Origin` from another site or port. Use the dashboard's own address, or a non-browser client, which sends no `Origin`.

### The API answers 503 or 504

The error code names the dependency: `storage_unavailable` (ClickHouse), `metrics_unavailable` (Prometheus), `database_unavailable` (PostgreSQL, which also blocks every session check). Check `curl -s http://localhost:8080/api/v1/status` and the matching section of this runbook. `504 query_timeout` means a query ran past `INFRASCOPE_QUERY_TIMEOUT` (10 s); narrow the time range or add filters. If timeouts persist, check `clickhouse_schema` in the status report, because a missing skip index makes searches slower.

### The dashboard loads but `/api` returns 502

The API is down or restarting. Check `make logs S=api` and `make ps`. nginx re-resolves the API's address through Docker DNS on every request, so it recovers on its own once the API is back. No nginx restart is needed.

### Orders answer 503 "inventory unavailable, try again"

`demo-service` waited `DEMO_INVENTORY_TIMEOUT` (500 ms) for `inventory` and gave up; its log has `dependency failed` at ERROR with the wait.

1. Is scenario S3 still on? Open one of the failing traces: an `inventory` span with `inventory.injected_latency_ms` means it is. `make demo-slow-off` ends it.
2. `make ps`: is `inventory` healthy? `make logs S=inventory` shows why not. A restart also resets its stock and its fault switch.
3. If `inventory` is merely slow under heavy load, raise `DEMO_INVENTORY_TIMEOUT` in `.env` and run `make up`.

Orders answering 409 "not enough stock" mean a product ran out: stock lives in memory (`INVENTORY_INITIAL_STOCK` per product, default 1,000,000), so `$COMPOSE restart inventory` refills it.

### GitHub shows failed webhook deliveries

GitHub's webhook settings list every delivery with InfraScope's response; the body says what happened.

- **`503 webhooks_disabled`:** `INFRASCOPE_GITHUB_WEBHOOK_SECRET` is empty. Set it ([Deployments](#deployments-deployradar)) and run `$COMPOSE up -d api`.
- **`401 invalid_signature`:** the secret in GitHub and in `.env` differ, or a proxy changed the body. The API logs `webhook signature rejected` with the delivery ID; nothing is stored.
- **`400 invalid_argument`:** the payload was not a usable `deployment_status`, for example a SHA that is not hex. The delivery is stored with outcome `failed`, and after fixing the cause, GitHub's **Redeliver** processes it again.
- **`200` with `"outcome":"duplicate"`:** this delivery ID was processed before. That is the expected answer to a redelivery of a successful delivery.

### A deployment comparison stays pending

A comparison is due when its after window closes (`SETTLE` + `WINDOW` after the success, 12 minutes by default), plus 30 s for the last metric export. Its page says when the window closes.

1. If that time has passed, check `make logs S=api` for `deployradar:` lines. `comparison will be retried` with `prometheus` in the error means Prometheus is unreachable; see [Prometheus is not receiving application metrics](#prometheus-is-not-receiving-application-metrics). The worker tries five times, then marks the comparison `failed` with the last error.
2. A comparison that failed can be queued again by hand:
   ```bash
   $COMPOSE exec -T postgres psql -U postgres -d infrascope -c \
     "UPDATE deployment_comparisons SET status = 'pending', attempts = 0, error = NULL WHERE deployment_id = <id>"
   ```
   It must still be within Prometheus retention (7 days); older windows cannot be measured.

### Every deployment comes back `insufficient_data`

Either the windows had fewer requests than `INFRASCOPE_DEPLOYRADAR_MIN_REQUESTS` (200 by default), or the deployment does not match any metrics. The reasons on the deployment's page say which.

- **"no request series for this service and environment":** the deployment's `service` and `environment` must equal the `service_name` and `deployment_environment_name` labels in Prometheus. Compare them with `curl -s http://localhost:8080/api/v1/services` (after logging in). The service comes from `deployment.payload.service`, falling back to the repository name, so set it when the workflow creates the deployment, for example `payload: '{"service":"checkout"}'`.
- **"N requests, fewer than the 200 needed":** the service is too quiet for that window. Lengthen `INFRASCOPE_DEPLOYRADAR_WINDOW` rather than lowering the minimum, which only makes the verdicts noisier.

### PostgreSQL will not start after an upgrade

PostgreSQL 18 images keep data under `/var/lib/postgresql/18/docker`, and the volume is mounted at `/var/lib/postgresql`. Major-version upgrades need `pg_upgrade` or a dump and restore. For a disposable local setup, `make reset` is the fast path, at the cost of losing all data.

## Deployments (DeployRadar)

DeployRadar learns about deployments from GitHub's `deployment_status` webhook ([FR-9](SPEC.md#fr-9-deployradar-deployments-and-their-effect-on-health--phase-4), [ADR-0007](decisions/0007-deployment-health-comparison.md)).

**Set it up:**

1. Generate a secret and put it in `.env` as `INFRASCOPE_GITHUB_WEBHOOK_SECRET` (at least 16 characters): `openssl rand -hex 32`. Run `$COMPOSE up -d api`.
2. Make the webhook route reachable from GitHub. The dashboard binds to `127.0.0.1` by default, so this needs a reverse proxy with TLS in front of `/api/v1/webhooks/github`, or a tunnel. Expose only that path if you can; the rest of the API needs a session anyway.
3. In the repository's **Settings → Webhooks**, add a webhook: payload URL `https://<host>/api/v1/webhooks/github`, content type `application/json`, the same secret, and only the **Deployment statuses** event. GitHub sends a `ping` first, which is stored and answered as `ignored`.
4. Make deployments name their service and environment as the metrics do. In a GitHub Actions workflow that creates deployments, set `environment` to the `deployment_environment_name` of the deployed service and `payload` to `{"service": "<service_name>"}`.

**Rotate the secret:** GitHub signs with one secret at a time, so rotating has a short gap. Change the secret in GitHub, then in `.env`, and run `$COMPOSE up -d api`. Deliveries refused in between fail with `401`; use **Redeliver** in GitHub for those.

**Tune the windows:** `INFRASCOPE_DEPLOYRADAR_WINDOW` (default `10m`) and `_SETTLE` (`2m`) apply to comparisons queued after the API restarts; queued ones keep their windows.

## Exposing OTLP beyond localhost

The OTLP ports bind to `127.0.0.1` by default. Before binding them to a reachable interface:

1. Require a token. In `telemetry/otel-collector.yaml`, add the extension and reference it from each OTLP protocol:

   ```yaml
   extensions:
     bearertokenauth:
       token: ${env:OTLP_BEARER_TOKEN}
   receivers:
     otlp:
       protocols:
         grpc:
           endpoint: 0.0.0.0:4317
           auth:
             authenticator: bearertokenauth
   service:
     extensions: [health_check, bearertokenauth]
   ```

2. Put TLS in front of the collector (a reverse proxy or the receiver's `tls` settings). Bearer tokens over plain HTTP are readable by anyone on the path.
3. Only then change `INFRASCOPE_BIND`. It controls all published ports, so the dashboard should also be behind TLS.

## Backup and restore

Telemetry is short-lived by design (TTL). The data worth keeping is the `infrascope` database: alert rules and their history.

```bash
$COMPOSE exec -T postgres pg_dump -U postgres -d infrascope > infrascope-$(date +%F).sql
$COMPOSE exec -T postgres psql -U postgres -d infrascope < infrascope-YYYY-MM-DD.sql
```
