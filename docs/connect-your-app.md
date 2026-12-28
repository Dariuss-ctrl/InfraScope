# Connect your app

From a fresh clone to your own app in InfraScope, without the demo shop. You need Docker with Compose v2, `git`, `curl` and `openssl` (Git Bash on Windows has the last three). `make` is optional.

## 1. Start InfraScope

```bash
git clone https://github.com/Dariuss-ctrl/InfraScope.git
cd InfraScope
make setup      # creates .env with generated passwords
make up-core    # starts InfraScope without the demo shop
```

Without `make`:

```bash
bash scripts/setup.sh
docker compose --env-file .env -f deployments/docker-compose.yml up -d --build --wait otel-collector dashboard
```

The first start downloads and builds images, so give it several minutes. Then open <http://localhost:8080> and log in as `admin` with `INFRASCOPE_ADMIN_PASSWORD` from `.env`.

## 2. Tell your app where to send telemetry

In the terminal that runs your app, set these. Change `checkout` to your app's name:

```bash
export OTEL_SERVICE_NAME=checkout
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_SEMCONV_STABILITY_OPT_IN=http
export OTEL_METRIC_EXPORT_INTERVAL=15000
```

Keep the last two. Without `OTEL_SEMCONV_STABILITY_OPT_IN`, some SDKs (Python's, for one) send an older metric name and your app never appears on **Services**. Without `OTEL_METRIC_EXPORT_INTERVAL`, metrics are sent once a minute, too rarely for the charts, which then say "No data".

In PowerShell, write each as `$env:OTEL_SERVICE_NAME = "checkout"`.

## 3. Start your app with OpenTelemetry

Node.js, Python and Java need no code changes.

### Node.js

```bash
npm install @opentelemetry/api @opentelemetry/auto-instrumentations-node
export NODE_OPTIONS="--require @opentelemetry/auto-instrumentations-node/register"
node app.js
```

If your app uses ES modules (`import` rather than `require`), use this instead, or requests are recorded without their routes:

```bash
export NODE_OPTIONS="--require @opentelemetry/auto-instrumentations-node/register --experimental-loader=@opentelemetry/instrumentation/hook.mjs"
```

Logs are sent for logging libraries such as pino, not for `console.log`.

### Python

```bash
pip install opentelemetry-distro opentelemetry-exporter-otlp
opentelemetry-bootstrap -a install
opentelemetry-instrument flask run      # or your usual start command
```

Logs written with the standard `logging` module are sent too.

### Java

Download `opentelemetry-javaagent.jar` from the [OpenTelemetry Java releases](https://github.com/open-telemetry/opentelemetry-java-instrumentation/releases), then:

```bash
java -javaagent:path/to/opentelemetry-javaagent.jar -jar app.jar
```

### Go and other languages

Go needs a few lines of code. [`apps/demo-service/internal/telemetry`](../apps/demo-service/internal/telemetry/telemetry.go) is a working example. For other languages, see the [OpenTelemetry documentation](https://opentelemetry.io/docs/languages/) and keep the variables from step 2.

### An app that runs in Docker

Inside a container, `localhost` is the container itself. Join InfraScope's network and use the collector's name:

```bash
docker run --network infrascope_default \
  -e OTEL_SERVICE_NAME=checkout \
  -e OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318 \
  -e OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf \
  -e OTEL_SEMCONV_STABILITY_OPT_IN=http \
  -e OTEL_METRIC_EXPORT_INTERVAL=15000 \
  your-image
```

The image still needs OpenTelemetry installed, as above.

## 4. Check that it worked

Send your app a few requests, then run this from the InfraScope folder:

```bash
make check-app S=checkout     # without make: bash scripts/check-app.sh checkout
```

It waits up to 90 seconds, says whether traces, metrics and logs arrived, and names the setting to change if something is missing. Once your app is connected, open **Services** and click a point on a chart to see the requests behind it.

## If something is missing

| What you see | Fix |
|---|---|
| Nothing arrives | Restart the app after setting the variables, and send it requests. Use port 4318 with `http/protobuf` and 4317 with `grpc`. |
| Traces, but the app is not on **Services** | Set `OTEL_SEMCONV_STABILITY_OPT_IN=http`. |
| On **Services**, but the charts say "No data" | Set `OTEL_METRIC_EXPORT_INTERVAL=15000`. |
| The app's name starts with `unknown_service` | Set `OTEL_SERVICE_NAME`. |
| A port is already in use | Change it in `.env`, run `make up-core` again, and use the new port in step 2. |

## Next

- **Deployments:** [connect GitHub](runbook.md#deployments-deployradar) so DeployRadar compares errors and latency before and after each release. GitHub has to be able to reach your InfraScope for this.
- **An app on another machine:** read [Exposing OTLP beyond localhost](runbook.md#exposing-otlp-beyond-localhost) first. The ports have no password by default.
- **Stop:** `make down` keeps your data. `make reset` deletes it.
