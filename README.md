# Consensus

Group decision making tool

## Running Locally

### Quick Start

```bash
./scripts/start-app.sh
```

### Backend

```bash
cd backend
go run main.go
```

### Frontend

To install yarn: `npm i --global yarn`

```bash
cd frontend
yarn install
yarn dev
```

### Docker

```bash
docker compose -f docker-compose.local.yml up --build
```

App runs on port 8080.

#### Note

For development purposes it's easiest to run mongo via Docker and the frontend and backend directly. 

To only run mongo with docker compose: `docker compose -f docker-compose.local.yml up mongo` 

## Testing

In the `test` directory there is a [Bruno](https://www.usebruno.com/) collection for manually testing endpoints. To use it, open Bruno and select `Import Collection` from the main meatball (•••) menu.
## Observability

The backend uses [OpenTelemetry](https://opentelemetry.io/) (`backend/telemetry`):

- **Metrics:** the `http.server.request.duration` histogram (request rate, error rate and latency per route) and WebSocket session/connection gauges.
- **Logs:** structured `log/slog`, written to stdout and exported over OTLP.
- **Health:** `GET /api/health` returns 200 when MongoDB is reachable and 503 otherwise.

Export is configured with the standard `OTEL_*` environment variables. In production `docker-compose.yml` sets `OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318`, and the frontend and Mongo containers ship their stdout through Docker's fluentd log driver. Both go to the OpenTelemetry Collector defined in the `vps-config` repo (`otel-collector/`), which forwards everything to Grafana Cloud. That repo also has the Grafana dashboard.

Locally, with `OTEL_EXPORTER_OTLP_ENDPOINT` unset, nothing is exported: logs only go to stdout.
