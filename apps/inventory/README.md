# inventory

The demo shop's stock service. [`demo-service`](../demo-service/README.md) reserves stock here before it takes an order, so every order's trace crosses two services. It is also the slow dependency in scenario S3 ([SPEC §9](../../docs/SPEC.md#9-demo-service-and-fault-scenarios)).

Stock is kept in memory: every product from 1 to `INVENTORY_PRODUCTS` starts with `INVENTORY_INITIAL_STOCK` units, and a restart refills it. The service needs no database, so the only thing it adds to the stack is a second hop.

## Endpoints

| Route | Notes |
|---|---|
| `POST /reservations` | `{"product_id", "quantity"}`. 201 with `{"reservation_id", "product_id", "quantity", "remaining"}`; 404 for an unknown product; 409 when there is not enough stock, in which case nothing is taken; 400 for a bad body or a quantity below 1 |
| `GET /admin/faults`, `POST /admin/faults` | read or set the S3 fault switch: `{"latency": "2s"}` delays every reservation (0s to 1m; `0s` turns it off) |
| `GET /healthz` | liveness; not traced or logged |

The port (`8083`) is not published, and the fault switch has no authentication, so it is reached from inside the container through the binary itself (the image is distroless):

```bash
make demo-slow LATENCY=2s   # inventory fault latency=2s
make demo-slow-off          # inventory fault off
```

A reservation that is delayed waits for the latency or for the caller to give up, whichever comes first. When the caller gives up, it logs `reservation abandoned by the caller` at WARN and takes no stock.

## Telemetry it produces

| Signal | Source | What to look for |
|---|---|---|
| Traces | `otelhttp` server spans (`POST /reservations`) that continue the caller's trace from its `traceparent` header | under S3, `inventory.injected_latency_ms` on a span that ends when `demo-service` gives up |
| Metrics | `http.server.request.duration` labelled with `http.route`; Go runtime metrics | the service's own p95, next to `demo-service`'s |
| Logs | `slog` through the `otelslog` bridge (and JSON on stdout): an access-log record per request, `fault switch changed`, `reservation abandoned by the caller` | every record carries the trace and span IDs of the request that wrote it |

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `INVENTORY_HTTP_ADDR` | `:8083` | listen address |
| `INVENTORY_PRODUCTS` | `10000` | products 1 to N are stocked; Compose sets it to `DEMO_SEED_PRODUCTS` so both services know the same products |
| `INVENTORY_INITIAL_STOCK` | `1000000` | units per product at start |
| `OTEL_SERVICE_NAME`, `OTEL_EXPORTER_OTLP_ENDPOINT`, … | set in Compose | standard OpenTelemetry SDK settings |

## Layout

```
cmd/inventory/       wiring, graceful shutdown, healthcheck and fault subcommands
internal/config/     environment configuration
internal/stock/      the in-memory stock table
internal/api/        HTTP API, fault switch, instrumentation
internal/telemetry/  OpenTelemetry SDK setup (traces, metrics, logs, runtime)
```

## Development

```bash
go test -race ./...                 # unit tests (stock, handlers, trace continuation, config)
make up && make test-pipeline       # end to end: one order's trace spans both services
```
