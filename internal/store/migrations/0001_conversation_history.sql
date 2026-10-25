CREATE TABLE conversations (
    id uuid PRIMARY KEY,
    company_id uuid NOT NULL,
    owner_user_id text NOT NULL,
    owner_role text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    next_sequence bigint NOT NULL DEFAULT 1 CHECK (next_sequence > 0)
);

CREATE INDEX conversations_owner_created_idx
    ON conversations (owner_user_id, company_id, owner_role, created_at DESC, id DESC);

CREATE TABLE operations (
    idempotency_key uuid PRIMARY KEY,
    owner_user_id text NOT NULL,
    company_id uuid NOT NULL,
    owner_role text NOT NULL,
    request_digest char(64) NOT NULL,
    kind text NOT NULL CHECK (kind IN ('create_conversation', 'chat', 'reanalyze')),
    conversation_id uuid REFERENCES conversations(id) ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED,
    created_conversation boolean NOT NULL DEFAULT false,
    state text NOT NULL CHECK (state IN ('pending', 'succeeded', 'outcome_unknown')),
    execution_token uuid NOT NULL,
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    deadline_at timestamptz NOT NULL,
    completed_at timestamptz,
    http_status smallint NOT NULL,
    response_body bytea NOT NULL,
    response_bytes bigint GENERATED ALWAYS AS (octet_length(response_body)) STORED,
    CHECK ((state = 'pending' AND completed_at IS NULL) OR (state <> 'pending' AND completed_at IS NOT NULL))
);

CREATE TABLE chat_turns (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    conversation_id uuid NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    sequence bigint NOT NULL CHECK (sequence > 0),
    message text NOT NULL,
    card_id text,
    revision bigint,
    context_version text,
    status text NOT NULL CHECK (status IN ('pending', 'completed', 'outcome_unknown')),
    operation_key uuid NOT NULL UNIQUE REFERENCES operations(idempotency_key) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (conversation_id, sequence)
);

CREATE INDEX chat_turns_history_idx ON chat_turns (conversation_id, sequence);
