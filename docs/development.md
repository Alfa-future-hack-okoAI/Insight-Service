# Development and testing

This service uses Go `1.27.0` and PostgreSQL with the `pgx/v5` driver. The root [README](../README.md) has the quick Docker Compose and host-run commands; this page covers the configuration and checks used while developing the service.

## Configuration

`DATABASE_URL`, `BI_URL`, and `ML_URL` are required. Upstream URLs are fixed absolute HTTP(S) base URLs; they cannot contain credentials, a query, or a fragment. Insight has no memory-backed production mode.

The [`.env.example`](../.env.example) is for Compose, where PostgreSQL is reached by the `insight-db` service name. A Go process started on the host needs a host-reachable PostgreSQL URL instead; the Compose `DATABASE_URL` is not suitable for that case. Compose uses the local `.env` file and the [compose.yaml](../compose.yaml) service definitions.

| Variable | Default | Notes |
| --- | --- | --- |
| `BI_CHAT_ACCESS_TOKEN` | empty | Optional BI-scoped key for the conversation default, history, and timeline owner check. Leave empty for feed-based authorization; when set, Insight sends it only to BI's internal chat-access route. Must be 24–1024 printable ASCII bytes without whitespace and must differ from `DIGEST_SERVICE_TOKEN`. |
| `LISTEN_ADDR` | `:8082` | HTTP listener address. |
| `DIGEST_SERVICE_TOKEN` | empty | Enables private `X-Service-Key` authentication for BI digest releases; empty disables that route. |
| `MAX_JSON_BYTES` | `8388608` (8 MiB) | Request/upstream JSON bound; accepted range is 1 byte through 20 MiB. |
| `MAX_HISTORY_BYTES` | `25165824` (24 MiB) | History and timeline response bound; must allow a maximum JSON turn plus message/envelope overhead and cannot exceed 24 MiB. |
| `DB_MIN_CONNS` / `DB_MAX_CONNS` | `1` / `10` | PostgreSQL pool bounds. |
| `DB_TIMEOUT` | `3s` | PostgreSQL operation timeout. |
| `HTTP_TIMEOUT` | `5s` | BI HTTP-client timeout. |
| `ML_TIMEOUT` | `180s` | Overall request budget for chat/reanalysis preflight and upstream work; maximum is 10 minutes. |

Configuration and startup errors are deliberately sanitized; they do not include the database URL or credentials.

## Build and unit tests

Run commands from the repository root:

```sh
go build ./...
go test ./...
go test -race ./...
```

The PostgreSQL integration tests are in `internal/store`. If `TEST_DATABASE_URL` is unset, those tests skip while the rest of the suite runs.

## Isolated PostgreSQL integration tests

Point `TEST_DATABASE_URL` at a disposable PostgreSQL database reserved for this test run. The test suite creates a randomly named schema for each integration test, sets `search_path` to that schema, and drops the schema during cleanup. The test role therefore needs permission to create and drop schemas. Do not use a production database, a shared development database, or a database containing data you need to preserve.

Example with a local isolated database:

```sh
export TEST_DATABASE_URL='postgres://insight_test@127.0.0.1:5432/insight_test?sslmode=disable'
go test ./internal/store -count=1
go test -race ./... -count=1
```

These tests exercise migration bootstrap/re-entry, durable idempotency replay across store reopen, unknown outcomes after expired operations, history and timeline recovery/pagination, concurrent sequence assignment, mixed chat/digest ordering, and bounded history responses. They use synthetic BI/ML-shaped values and make no calls to external services.

## PostgreSQL migration behavior

The service requires PostgreSQL at startup. It applies versioned migrations after acquiring a transaction-scoped advisory lock, so concurrent service starts serialize the migration bootstrap. Migrations are additive and the service does not provide a memory fallback. A test run should use its own disposable database/schema as described above.

Conversation and operation records are persistent application data. No cleanup or retention job is included; manage database backup and retention according to the deployment environment.
