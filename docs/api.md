# API and frontend contract

The service binds to `:8082` by default. Through API-Gateway, use the base URL `http://localhost:8088/api/insight-service`; Gateway strips `/api/insight-service` before forwarding. Browser CORS belongs to Gateway. The direct service has no CORS policy.

`GET /healthz` is process liveness. `GET /readyz` checks the database and performs bounded metadata-only probes to BI `/ready` and ML `/health`. The live OpenAPI document is at `/openapi.json` and `/openapi`; `/docs` links to it.

## Authentication and ownership

Every business route requires exactly one `Authorization: Bearer <token>` value. The service does not accept `X-Service-Key`. It forwards the same Bearer to BI; BI performs JWT signature and company-membership authorization. Insight does not verify JWT signatures, look up JWKS, or call Account or Keycloak. After BI authorizes the request, Insight reads the exact-case JWT `sub` claim as a UUID for the ML `userId` and conversation owner.

Clients can choose the requested company UUID as an authorization constraint. The role comes from the authorized BI feed. Users cannot supply a role, user ID, profile ID, or company external ID. Unknown JSON fields, duplicate JSON fields, trailing JSON values, malformed Bearer headers, and repeated authorization or idempotency headers are rejected.

Conversation ownership is the tuple of verified `sub` text, canonical company UUID, and current BI role. Every conversation create, list, read, history read, chat, and idempotency replay reauthorizes the requested company through BI before accessing stored history. A chat/reanalysis request with a selected card also revalidates that BI card before replay lookup. A missing conversation and one owned by a different user, company, or role both return `404`; revoked BI access or unavailable BI fails before history is read.

The owner and access checks are enforced for every request. Insight stores the conversation and turn data in its required PostgreSQL database; it does not store the Bearer token or BI context snapshot. There is no automatic history expiry or conversation delete endpoint.

## BI read routes

Protected BI reads forward the original Bearer and preserve the upstream BI JSON, including all fields of a card and its original `ml_card` object.

| Route | Contract |
| --- | --- |
| `GET /v1/feed?company_id=<UUID>` | Accepts only `company_id`, `page`, `page_size`, `period`, `scope`, `status`, and `sort_by`; supported values are passed through to BI. |
| `GET /v1/cards/{card_id}[?revision=N]` | `card_id` is BI's opaque safe path segment, up to 250 characters; it is not required to be a UUID. `revision`, when supplied, must be a positive integer. |
| `GET /v1/companies/{company_uuid}/contexts/{context_version}` | Returns the exact BI-stored company snapshot for the requested UUID and context version. |

Query parameters are allowlisted per route; arbitrary BI paths or query parameters are not forwarded. The company UUID is validated by Insight. Company external IDs are read from authorized BI data and are never guessed from a client value.

## Durable conversations and history

All conversation endpoints take `company_id` as a UUID query parameter or JSON property and run BI authorization before database access.

### Create and list

```http
POST /v1/conversations
Authorization: Bearer <token>
Content-Type: application/json
Idempotency-Key: <UUID>

{"company_id":"<UUID>"}
```

Creation returns `201` with metadata: `conversation_id`, `company_id`, `created_at`, and `updated_at`.

`GET /v1/conversations?company_id=<UUID>&limit=50&cursor=<opaque>` returns `{ "items": [...], "next_cursor": "..." }`. Pages are ordered by `(created_at, conversation_id)`, giving a stable cursor. `limit` defaults to 50 and must be between 1 and 100.

`GET /v1/conversations/{conversation_id}?company_id=<UUID>` returns the same metadata for an owned conversation. The path ID must be a UUID.

### Read history

`GET /v1/conversations/{conversation_id}/history?company_id=<UUID>&after_sequence=0&limit=50` returns a conversation metadata object and ordered turns:

```json
{
  "conversation": {
    "conversation_id": "<UUID>",
    "company_id": "<UUID>",
    "created_at": "<timestamp>",
    "updated_at": "<timestamp>"
  },
  "turns": [
    {
      "sequence": 1,
      "message": "What changed?",
      "status": "completed",
      "created_at": "<timestamp>",
      "response": {"content": "..."}
    }
  ],
  "next_after_sequence": 1
}
```

Each turn includes its sequence, user message, optional BI `card_id`, `revision`, and `context_version`, status, timestamp, and the saved chat response when available. Status is `pending`, `completed`, or `outcome_unknown`. `after_sequence` defaults to 0 and must be non-negative; `limit` defaults to 50 and must be between 1 and 100. Continue from `next_after_sequence` when present.

The query is bounded by both item count and `MAX_HISTORY_BYTES`. If a single stored turn exceeds the configured page limit, the endpoint returns `413 history_item_too_large`; the client can request a deployment with a larger allowed byte bound. Expired abandoned turns are lazily marked `outcome_unknown` when history is read; ML is never called during that recovery.

History is durable across service restarts. It is retained in the configured PostgreSQL database; the service does not impose a TTL or expose a delete route. Stored history is for the application UI and is not a multi-turn provider session.

## Chat

`POST /v1/chat` accepts JSON with `company_id` (UUID), a bounded UTF-8 `message`, and optional `card_id`, `revision`, `context_version`, and `conversation_id`:

```json
{
  "company_id": "<UUID>",
  "message": "What changed?",
  "conversation_id": "<UUID>",
  "card_id": "opaque-bi-card-id",
  "revision": 3,
  "context_version": "sha256:<BI-context-version>"
}
```

`revision` is valid only with `card_id`. `context_version`, when present, must equal the currently authorized BI base context version. If `conversation_id` is omitted, a new conversation is created and the first turn is appended. If supplied, the turn is appended to that owned conversation. A successful response preserves the existing ML reply fields, adds `provenance` and `conversation_id`, and sets `X-Conversation-ID` after reservation; the same ID is returned on replay and unknown outcomes.

Conversation history is not sent to ML. The adapter calls the existing ML `POST /v1/chat` contract with this payload shape, populated only with server-verified values and the current user message:

```json
{
  "companyId": "<authorized Account company UUID>",
  "userId": "<verified JWT sub>",
  "role": "<trusted BI role>",
  "message": "<current message>",
  "contextCardId": "<verified native ML card ID>"
}
```

`contextCardId` is omitted when no card is selected. Insight does not send `conversation_id`, prior turns, profile ID, or a serialized BI context in the message.

For a card-based chat, BI's outer card must match the requested company/card/revision, and `ml_card.card_id` must match its outer `card_id`; the native card company UUID and version are checked against current ML data. For a chat without a card, BI must provide an authorized company snapshot and current analysis context. In both cases, Insight loads the exact BI snapshot and checks the current ML company context against the Account UUID and BI external ID. The ML context must have `origin: "account"` and the BI base context version; Insight derives any effective `|uN` suffix from the last ML override. Card checks compare the exact native ML card ID, company UUID, version, and effective context.

These are preflight checks, not an atomic snapshot with the ML call. The response provenance includes the BI base context and effective ML context; `exact_snapshot_guaranteed` is `false`. A context mismatch or stale card returns `409` instead of silently falling back to general chat.

## Reanalysis

`POST /v1/cards/{card_id}/reanalyze` requires `company_id` (UUID) and a positive BI `revision`; `context_version` and `instruction` are optional. The instruction must contain 1–4000 UTF-8 bytes when provided. The route performs the same BI authorization, card validation, and current ML context/card checks as chat.

Insight calls the existing ML `POST /v1/cards/{native_card_id}/rebuild` route. It verifies the returned card ID, company ID, version increase, and current context. Insight requests a BI presentation refresh after a reanalysis or a chat response that changes a card, company context, or display profile. The response includes `presentation_sync` with `synced` or `pending`. If the refresh is pending, the client can refresh the BI presentation and read the current BI revision without repeating the ML mutation.

The current adapter targets the Account-UUID integration baseline: BI `dev` `61ce33967a5f648241e6b2a884bbe40053e55b53` and ML `dev` `78619631103fc668a982c78e2a3ab540e2dd2c84`. A different ML company identity origin is rejected with `409`; Insight does not guess `U_*` identifiers or claim support for other import modes.

## Idempotency and mutation outcomes

Every `POST` requires `Content-Type: application/json` and exactly one UUID `Idempotency-Key`. The ledger is durable, global across conversation creation, chat, and reanalysis, and keys do not expire. The request digest covers the HTTP method, exact path, and exact request body bytes.

The same key, exact request, and same current owner replays the saved status and response. BI authorization and access to the selected conversation/card are checked before replay. Reusing a key with a different owner, role, operation, path, or body returns `409`. A pending operation is never sent to ML again. A concurrent duplicate waits only for a bounded time.

If a mutation may have reached ML but its result cannot be confirmed or saved, Insight records `outcome_unknown` and returns `504`. The same key replays that result without repeating the mutation. Do not automatically send a new key to retry an unknown mutation: ML may already have applied it. Durable idempotency prevents automatic duplicate execution by this service but does not provide distributed exactly-once execution across Insight, ML, and PostgreSQL.

## Frontend examples

Call the Gateway URL from a browser. Serialize the request once and retain the same UUID key and exact body for a transport retry; generate a new key for a new logical POST.

```js
const api = "http://localhost:8088/api/insight-service";

const feed = await fetch(`${api}/v1/feed?company_id=${encodeURIComponent(companyId)}`, {
  headers: { Authorization: `Bearer ${accessToken}` },
});

const createBody = JSON.stringify({ company_id: companyId });
const createKey = crypto.randomUUID();
const created = await fetch(`${api}/v1/conversations`, {
  method: "POST",
  headers: {
    Authorization: `Bearer ${accessToken}`,
    "Content-Type": "application/json",
    "Idempotency-Key": createKey,
  },
  body: createBody,
});
const conversation = await created.json();

const chatBody = JSON.stringify({
  company_id: companyId,
  conversation_id: conversation.conversation_id,
  message: "What changed?",
});
const chatKey = crypto.randomUUID();
const chat = await fetch(`${api}/v1/chat`, {
  method: "POST",
  headers: {
    Authorization: `Bearer ${accessToken}`,
    "Content-Type": "application/json",
    "Idempotency-Key": chatKey,
  },
  body: chatBody,
});

// A transport retry reuses chatKey and chatBody exactly.
const history = await fetch(
  `${api}/v1/conversations/${conversation.conversation_id}/history?company_id=${encodeURIComponent(companyId)}&after_sequence=0&limit=50`,
  { headers: { Authorization: `Bearer ${accessToken}` } },
);
```

For a selected BI card, include its opaque `card_id` and BI `revision` in the chat body. Reanalysis uses the same BI revision, with its own UUID idempotency key.
