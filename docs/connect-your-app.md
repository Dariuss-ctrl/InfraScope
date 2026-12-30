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

npm may warn that it skipped an install script for `protobufjs`. That is fine: nothing here needs it.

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

Run `opentelemetry-bootstrap` after your app's own packages are installed, in the same environment. It adds instrumentation only for the libraries it finds, so if Flask or Django is installed later, requests are not traced and only logs arrive.

Logs written with the standard `logging` module are sent too, each with the trace ID of the request that wrote it. Flask's development server also writes an access line for each request, outside the request's trace, so those lines carry no trace ID.

### Java

Download `opentelemetry-javaagent.jar` from the [OpenTelemetry Java releases](https://github.com/open-telemetry/opentelemetry-java-instrumentation/releases), then:

```bash
java -javaagent:path/to/opentelemetry-javaagent.jar -jar app.jar
```

### Go and other languages

Go needs a few lines of code. [`apps/demo-service/internal/telemetry`](../apps/demo-service/internal/telemetry/telemetry.go) is a working example. For other languages, see the [OpenTelemetry documentation](https://opentelemetry.io/docs/languages/) and keep the variables from step 2.

### An app that runs in Docker

Inside a container, `localhost` is the container itself. Join InfraScope's network, `infrascope_default`, and use the collector's name. The network exists only while InfraScope runs, so start InfraScope first.

```bash
docker run --network infrascope_default -p 5000:5000 \
  -e OTEL_SERVICE_NAME=checkout \
  -e OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318 \
  -e OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf \
  -e OTEL_SEMCONV_STABILITY_OPT_IN=http \
  -e OTEL_METRIC_EXPORT_INTERVAL=15000 \
  your-image
```

`-p 5000:5000` lets you send the app requests from your machine; use your app's port. The app must listen on `0.0.0.0`, not `localhost`, or nothing outside its container can reach it. For Flask that is `flask run --host 0.0.0.0`.

The image needs OpenTelemetry installed, as above. For Python, install it after the app's packages, so that `opentelemetry-bootstrap` finds them:

```dockerfile
FROM python:3.13-slim
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
# After the app's packages: bootstrap instruments only what is installed.
RUN pip install --no-cache-dir opentelemetry-distro opentelemetry-exporter-otlp \
 && opentelemetry-bootstrap -a install
COPY . .
CMD ["opentelemetry-instrument", "flask", "run", "--host", "0.0.0.0", "--port", "5000"]
```

With Docker Compose, set the same variables under `environment` and join the network as an external one:

```yaml
services:
  checkout:
    build: .
    ports: ["5000:5000"]
    environment:
      OTEL_SERVICE_NAME: checkout
      OTEL_EXPORTER_OTLP_ENDPOINT: http://otel-collector:4318
      OTEL_EXPORTER_OTLP_PROTOCOL: http/protobuf
      OTEL_SEMCONV_STABILITY_OPT_IN: http
      OTEL_METRIC_EXPORT_INTERVAL: "15000"
    networks: [infrascope]

networks:
  infrascope:
    name: infrascope_default
    external: true
```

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
| Logs, but no traces and the app is not on **Services** | Nothing instruments the web framework. Python: run `opentelemetry-bootstrap -a install` after the app's packages. Node.js: check `NODE_OPTIONS`. |
| Traces, but the app is not on **Services** | Set `OTEL_SEMCONV_STABILITY_OPT_IN=http`. |
| On **Services**, but the charts say "No data" | Set `OTEL_METRIC_EXPORT_INTERVAL=15000`. |
| The app's name starts with `unknown_service` | Set `OTEL_SERVICE_NAME`. |
| A port is already in use | Change it in `.env`, run `make up-core` again, and use the new port in step 2. |

## Next

- **Deployments:** [connect GitHub](runbook.md#deployments-deployradar) so DeployRadar compares errors and latency before and after each release. GitHub has to be able to reach your InfraScope for this.
- **An app on another machine:** read [Exposing OTLP beyond localhost](runbook.md#exposing-otlp-beyond-localhost) first. The ports have no password by default.
- **Stop:** `make down` keeps your data. `make reset` deletes it.
