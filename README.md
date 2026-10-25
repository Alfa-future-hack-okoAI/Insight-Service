# Insight-Service

Insight-Service exposes authorized BI reads, an ML chat/reanalysis adapter, and durable conversation history. BI validates the forwarded Account Bearer token and company membership. Insight-Service does not verify JWT signatures, look up JWKS, or call Account, Keycloak, or an LLM provider directly.

The service listens on `:8082` by default. API-Gateway exposes it at `http://localhost:8088/api/insight-service` and strips `/api/insight-service` before forwarding. Browser CORS belongs to Gateway. Direct Insight routes require exactly one `Authorization: Bearer <token>` value.

## Local setup

Copy `.env.example` to `.env` and set the two fixed upstream URLs for your local BI and ML services. The sample values are local development placeholders. Do not commit `.env`.

To run the whole local stack, use Docker Compose. It starts an isolated PostgreSQL 16.14 database with a named volume, waits for its health check, and runs Insight as a non-root, read-only container:

```sh
docker compose up --build
```

To run the Go service directly on the host, start PostgreSQL separately and set `DATABASE_URL` to a host-reachable URL, for example `postgres://insight:local-only-change-me@localhost:5432/insight?sslmode=disable`. Then run:

```sh
go run ./cmd/insight
```

`DATABASE_URL` is required; there is no in-memory production fallback. Startup applies a versioned migration under a PostgreSQL advisory lock. `MAX_JSON_BYTES` defaults to 8 MiB and is capped at 20 MiB. `MAX_HISTORY_BYTES` defaults to 24 MiB and must allow a maximum request/turn plus JSON envelope overhead. `DB_TIMEOUT` defaults to `3s`; `DB_MIN_CONNS` and `DB_MAX_CONNS` default to `1` and `10`.

`GET /healthz` is process liveness and does not contact other services. `GET /readyz` checks PostgreSQL and performs bounded metadata-only probes to BI `/ready` and ML `/health`. OpenAPI is available at `/openapi.json` and `/openapi`; `/docs` links to it.

## API

All conversation routes reauthorize the requested company through BI before accessing stored history. Conversation ownership is the exact verified JWT `sub` text, requested company UUID, and the current BI role. A missing conversation and one owned under a different identity, company, or role both return `404`.

Protected BI reads preserve their upstream JSON, including all fields in BI cards and their original `ml_card`:

- `GET /v1/feed?company_id=<UUID>` accepts only `company_id`, `page`, `page_size`, `period`, `scope`, `status`, and `sort_by`.
- `GET /v1/cards/{card_id}[?revision=N]` accepts BI's opaque card ID (up to 250 characters).
- `GET /v1/companies/{company_uuid}/contexts/{context_version}` reads the exact BI-stored snapshot.

Create and list conversations with:

```http
POST /v1/conversations
Authorization: Bearer <token>
Content-Type: application/json
Idempotency-Key: <UUID>

{"company_id":"<UUID>"}
```

The response is `201` conversation metadata. `GET /v1/conversations?company_id=<UUID>&limit=50&cursor=<opaque>` returns a stable page ordered by `created_at` and conversation ID. `GET /v1/conversations/{conversation_id}?company_id=<UUID>` returns metadata. `GET /v1/conversations/{conversation_id}/history?company_id=<UUID>&after_sequence=0&limit=50` returns ordered turns with message, optional BI card reference, status, and the saved chat response. Pages are bounded by both item count and response bytes. If one stored response alone exceeds the configured page limit, the route returns `413` so clients can adjust the deployment's byte bound; valid stored turns do not disappear behind a stuck cursor.

`POST /v1/chat` accepts `{ "company_id": "<UUID>", "message": "...", "card_id"?: "...", "revision"?: 1, "context_version"?: "sha256:...", "conversation_id"?: "<UUID>" }`. `revision` is valid only with `card_id`. If `conversation_id` is omitted, this call creates a new conversation and appends its first turn. If provided, the turn is appended to that owned conversation. A successful response preserves the existing ML response fields and adds `provenance` and `conversation_id`; `X-Conversation-ID` is returned after operation reservation, including replay and unknown outcomes.

Stored conversation history is **not** passed to ML. Each chat call sends only the current message, verified user/company/role, and optional verified native ML card ID through the existing ML `/v1/chat` contract. Insight does not claim the saved history changes model context or maintains a multi-turn provider session.

`POST /v1/cards/{card_id}/reanalyze` accepts `{ "company_id": "<UUID>", "revision": 1, "context_version"?: "sha256:...", "instruction"?: "..." }`. It uses the existing ML rebuild route and verifies the returned card identity and version. The BI revision is left unchanged and the rebuilt ML card is not synchronized back into BI. Until a later BI update produces a matching card version, a BI-backed request can return `409` for the stale reference.

Every POST requires `Content-Type: application/json` and one UUID `Idempotency-Key`. Keys are durable, global across conversation creation/chat/reanalysis, and never expire. The same key, exact path/body, and same current owner replays the original status and response after BI authorization and selected-card/conversation access are revalidated. A key used for another owner, role, path, operation, or body returns `409`. Pending requests are never replayed to ML. After a persisted deadline expires, the result is recorded as `outcome_unknown`; history reads lazily make abandoned expired turns visible, and no automatic mutation retry occurs. This protects retries across service restarts but does not provide distributed exactly-once execution if a process loses contact with ML after ML may have applied a mutation.

The ML context/card checks are preflight guards and are not atomic with the ML call. Responses include BI base context and effective ML context provenance. `exact_snapshot_guaranteed` remains `false`. The adapter targets the pinned Account-UUID baseline (ML `dev` `78619631103fc668a982c78e2a3ab540e2dd2c84`; BI `dev` `61ce33967a5f648241e6b2a884bbe40053e55b53`): ML reads use the authorized company UUID. A current ML context marked with a different origin or external identity is rejected with `409`; Insight does not guess `U_*` identities or claim compatibility with other import modes.

## Frontend examples

Use the Gateway URL from a browser. A new logical POST gets a new UUID key; a transport retry reuses the original key and exact body.

```js
const api = "http://localhost:8088/api/insight-service";

const feed = await fetch(`${api}/v1/feed?company_id=${encodeURIComponent(companyId)}`, {
  headers: { Authorization: `Bearer ${accessToken}` },
});

const created = await fetch(`${api}/v1/conversations`, {
  method: "POST",
  headers: {
    Authorization: `Bearer ${accessToken}`,
    "Content-Type": "application/json",
    "Idempotency-Key": crypto.randomUUID(),
  },
  body: JSON.stringify({ company_id: companyId }),
});
const conversation = await created.json();

const chat = await fetch(`${api}/v1/chat`, {
  method: "POST",
  headers: {
    Authorization: `Bearer ${accessToken}`,
    "Content-Type": "application/json",
    "Idempotency-Key": crypto.randomUUID(),
  },
  body: JSON.stringify({
    company_id: companyId,
    conversation_id: conversation.conversation_id,
    message: "Что изменилось?",
  }),
});
```

To ask about a selected BI card, include its opaque `card_id` and BI `revision`. Reanalysis uses the same BI revision and a separate UUID idempotency key.

## Tests

Unit tests run with `go test ./...`. PostgreSQL integration tests use only the isolated database in `TEST_DATABASE_URL`; each test creates and drops a unique schema. Example:

```sh
TEST_DATABASE_URL='postgres://insight_test@127.0.0.1:32768/insight_test?sslmode=disable' go test ./internal/store -count=1
```
