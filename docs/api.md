# API and frontend contract

The service binds to `:8082` by default. Through API-Gateway, use the base URL `http://localhost:8088/api/insight-service`; Gateway strips `/api/insight-service` before forwarding. Browser CORS belongs to Gateway. The direct service has no CORS policy.

`GET /healthz` is process liveness. `GET /readyz` checks the database and performs bounded metadata-only probes to BI `/ready` and ML `/health`. The live OpenAPI document is at `/openapi.json` and `/openapi`; `/docs` links to it.

## Authentication and ownership

Every browser business route requires exactly one `Authorization: Bearer <token>` value. The internal digest release route is the exception: it requires exactly one `X-Service-Key` matching `DIGEST_SERVICE_TOKEN` and does not accept browser Bearer authentication. API-Gateway strips `X-Service-Key`, so that route is available only through the private service network. Browser routes forward the Bearer to BI; BI performs JWT signature and company-membership authorization. Insight does not verify JWT signatures, look up JWKS, or call Account or Keycloak. With `BI_CHAT_ACCESS_TOKEN` configured, conversation default selection, history, and timeline use BI's scoped internal chat-access route to obtain the owner tuple; an empty value keeps their existing feed-based authorization. Chat generation and other routes continue to use feed authorization. Insight uses the exact-case JWT `sub` as the conversation owner and ML `userId`, and checks the BI company, user, and role response before reading conversation storage.

Clients can choose the requested company UUID as an authorization constraint. The role comes from the authorized BI feed, or from BI's chat-access response on the optimized conversation routes. Users cannot supply a role, user ID, profile ID, or company external ID. Unknown JSON fields, duplicate JSON fields, trailing JSON values, malformed Bearer headers, and repeated authorization or idempotency headers are rejected.

Conversation ownership is the tuple of verified `sub` text, canonical company UUID, and current BI role. Every conversation create, default selection, list, read, history read, timeline read, chat, and idempotency replay reauthorizes the requested company through BI before accessing stored history. A chat/reanalysis request with a selected card also revalidates that BI card before replay lookup. A missing conversation and one owned by a different user, company, or role both return `404`; revoked BI access or unavailable BI fails before history is read.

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

### Select the default conversation

```http
PUT /v1/conversations/default
Authorization: Bearer <token>
Content-Type: application/json

{"company_id":"<UUID>"}
```

The response is `200` with the same conversation metadata. A unique database mapping keeps one default per company, verified user, and current BI role. On first selection, Insight reuses the most recently updated conversation for that exact owner (`updated_at DESC`, then `created_at DESC`, then `conversation_id DESC`); this attaches existing chat history without copying it. If none exists, Insight creates an empty conversation. Concurrent first requests share one mapping.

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

## Shared `/ai` timeline

`GET /v1/conversations/{conversation_id}/timeline?company_id=<UUID>&limit=20` returns the latest page of turns and digest releases in ascending shared `sequence` order. The page has `{ "items": [], "nextCursor": "…", "previousCursor": null, "hasMoreNewer": false }`. The default limit is 20 and the maximum is 100. Each item has either `kind: "turn"` with the saved idempotency key, question, timestamp, status, and successful response, or `kind: "digest"` with its complete stored digest snapshot.

Use only `after=<nextCursor>` to load newer events and only `before=<previousCursor>` to load older events. Cursors are scoped to the conversation and current owner. Pages are returned in ascending sequence order. An empty `after` response keeps its `nextCursor`; a `before` response keeps the cursor and `hasMoreNewer` state for newer events. Empty initial timelines include a starting `nextCursor`. The response is bounded by `MAX_HISTORY_BYTES`; a single oversized item returns `413 timeline_item_too_large`.

The existing `/history` endpoint remains available and recovers expired pending chat operations as `outcome_unknown`. Timeline reads run the same recovery before rendering turns.

### Internal digest release

BI publishes a snapshot to the private service endpoint:

```http
PUT /internal/v1/digest-releases/{message_id}
X-Service-Key: <DIGEST_SERVICE_TOKEN>
Content-Type: application/json

{
  "company_id": "<UUID>",
  "user_id": "<UUID>",
  "role": "финансовый директор",
  "digest": {
    "messageId": "<same UUID as path>",
    "createdAt": "<RFC3339 timestamp>",
    "greeting": "...",
    "triggers": [],
    "businessImpact": [],
    "recommendedActions": []
  }
}
```

The first request creates/reuses the owner's default conversation, allocates the next shared sequence, and saves the entire digest snapshot. Replaying the same message UUID with the same owner and payload returns the original `{ "conversation_id": "…", "sequence": 1, "messageId": "…" }` without allocating another sequence. A changed owner or payload returns `409 digest_conflict`. The route is intentionally separate from browser Bearer authorization and remains inaccessible through the public Gateway.

## Chat

`POST /v1/chat` accepts JSON with `company_id` (UUID), a bounded UTF-8 `message`, and optional `card_id`, `revision`, `context_version`, `conversation_id`, `context_feed_item_id`, and `history`:

```json
{
  "company_id": "<UUID>",
  "message": "What changed?",
  "conversation_id": "<UUID>",
  "card_id": "opaque-bi-card-id",
  "revision": 3,
  "context_version": "sha256:<BI-context-version>",
  "context_feed_item_id": "<news UUID>",
  "history": [{"role": "user", "content": "What happened?"}, {"role": "assistant", "content": "The central bank announced a decision."}]
}
```

`revision` is valid only with `card_id`. `context_version`, when present, must equal the currently authorized BI base context version. If `conversation_id` is omitted, a new conversation is created and the first turn is appended. If supplied, the turn is appended to that owned conversation. A successful response preserves the existing ML reply fields, adds `provenance` and `conversation_id`, and sets `X-Conversation-ID` after reservation; the same ID is returned on replay and unknown outcomes.

The adapter calls the existing ML `POST /v1/chat` contract with this payload shape, populated with server-verified values and the current user message:

```json
{
  "companyId": "<verified ML company ID>",
  "userId": "<verified JWT sub>",
  "role": "<trusted BI role>",
  "message": "<current message>",
  "contextCardId": "<verified native ML card ID>",
  "profileId": "<verified user ID>:<archive company ID>",
  "contextFeedItemId": "<news UUID>",
  "history": [{"role": "user", "content": "What happened?"}, {"role": "assistant", "content": "The central bank announced a decision."}]
}
```

`contextCardId` is omitted when no card is selected. `profileId` is sent only when the BI display company uses the authorized `U_*` external ID. `context_feed_item_id` identifies the news item and must match the event of a selected card. `history` contains up to 20 prior user/assistant messages, oldest first, with roles `user` or `assistant` and up to 4000 characters per message. If `history` is omitted, Insight supplies up to 10 latest completed user/assistant pairs from the authorized conversation, in chronological order; for a new or empty conversation it sends `[]`. An explicit `history`, including `[]`, is passed through as supplied. Pending, unknown, later, and digest entries are excluded. The conversation ID and the serialized BI context stay in Insight. If ML attempts to rebuild a card, the chat response includes `changes`.

For a card-based chat, BI's outer card must match the requested company, card, and revision. `ml_card.card_id` must match the outer `card_id`. Insight uses the native card's company ID for ML, either the authorized Account UUID or the matching `U_*` external ID. For a chat without a card, Insight uses the Account UUID unless the BI display company uses the authorized `U_*` ID.

In both cases, Insight checks the exact BI context snapshot against the authorized Account UUID and external ID. The current ML company context must have `origin: "account"`, the same external ID, and the BI base context version. Insight derives any effective `|uN` suffix from the last ML override. A card under the Account UUID must match the BI reference's ID and company. If its current ML version matches the BI reference, its card context must match that reference and the current effective ML context. If ML has a strictly newer version of that same card, chat can use it while BI is catching up only when its event matches the authorized BI `news_id` and its card context matches the current effective ML context under the same BI base. Chat provenance keeps the requested BI revision, reports the actual ML card version, and adds `card_version_advanced: true` only when this fallback is used. Reanalysis continues to require an exact BI/ML card version match. An archived card may retain its historical context version or omit it; newer archived versions are accepted only when they preserve that exact archive context.

These are preflight checks, not an atomic snapshot with the ML call. The response provenance includes the BI base context and effective ML context; `exact_snapshot_guaranteed` is `false`. A context mismatch, stale ML card, changed event, or unverifiable newer-card fallback returns `409` instead of silently falling back to general chat or sending a cardless request.

## Reanalysis

`POST /v1/cards/{card_id}/reanalyze` requires `company_id` (UUID) and a positive BI `revision`; `context_version` and `instruction` are optional. The instruction must contain 1–4000 UTF-8 bytes when provided. The route performs the same BI authorization, card validation, and current ML context/card checks as chat.

Insight calls the existing ML `POST /v1/cards/{native_card_id}/rebuild` route. It verifies the returned card ID, company ID, event ID, card version, and current context. The response includes `changes` when ML supplies it. When `changes.rebuilt` is `false`, the version stays the same and Insight skips the BI refresh.

Insight requests a BI presentation refresh after a successful rebuild or a chat response that changes company context or the display profile. `presentation_sync` is `synced` when BI confirms the refresh, `pending` when the refresh fails, or `not_requested` when the BI adapter has no refresh operation. Plain chat responses omit `presentation_sync`. If a refresh is pending, the client can refresh the BI presentation and read the current BI revision without repeating the ML mutation.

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
