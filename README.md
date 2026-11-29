# Insight-Service

Insight-Service is an internal Go service for authorized BI reads, a stateless ML chat/reanalysis adapter, and a durable shared conversation/digest timeline. Timeline and history data persist in PostgreSQL across restarts. When chat omits `history`, Insight sends ML up to 10 latest completed user/assistant turn pairs from that authorized conversation, or `[]` for a new or empty conversation; an explicit `history`, including `[]`, is passed through as supplied. Digest entries are not included as chat history.

The service listens on `:8082` by default. API-Gateway exposes browser routes at `http://localhost:8088/api/insight-service` and strips that prefix before forwarding. Browser routes require one Bearer token; the private digest release route uses `X-Service-Key` and is not exposed through Gateway. Insight forwards the Bearer to BI for authorization and does not call Account, Keycloak, or an LLM provider directly.

## Quickstart with Docker Compose

Copy the sample environment and edit the BI and ML URLs for services reachable from the Insight container. The sample PostgreSQL password is local development data; if you change it, keep the password in `DATABASE_URL` and `POSTGRES_PASSWORD` in sync.

```sh
cp .env.example .env
# Edit BI_URL and ML_URL in .env; if changing POSTGRES_PASSWORD, update DATABASE_URL too.
docker compose up --build
```

Compose starts PostgreSQL 16.14 with a named data volume, waits for its health check, and runs Insight as a non-root, read-only container. The service is available directly at `http://127.0.0.1:8082`; when Gateway is running, use `http://localhost:8088/api/insight-service` from the browser.

## Quickstart with Go

Start PostgreSQL and the BI and ML services separately. Set `DATABASE_URL` to a PostgreSQL URL reachable from the host, and set the two fixed upstream URLs:

```sh
export DATABASE_URL='postgres://insight:local-only-change-me@localhost:5432/insight?sslmode=disable'
export BI_URL='http://localhost:18500'
export ML_URL='http://localhost:8090'
go run ./cmd/insight
```

`DATABASE_URL`, `BI_URL`, and `ML_URL` are required. `DIGEST_SERVICE_TOKEN` enables the private BI digest release route; leave it empty to deny digest releases. There is no in-memory production fallback. On startup, Insight applies its versioned PostgreSQL migration under an advisory lock.

Liveness is available at `GET /healthz`; `GET /readyz` checks PostgreSQL and bounded BI/ML metadata probes. The live OpenAPI document is at `/openapi.json` (also `/openapi`); `/docs` links to it.

## Documentation

- [API, authorization, history, idempotency, ML adapter, and frontend examples](docs/api.md)
- [Development setup, configuration, and PostgreSQL integration tests](docs/development.md)
