ALTER TABLE conversations
    ADD CONSTRAINT conversations_scope_identity_unique
    UNIQUE (id, company_id, owner_user_id, owner_role);

CREATE TABLE conversation_defaults (
    company_id uuid NOT NULL,
    owner_user_id text NOT NULL,
    owner_role text NOT NULL,
    conversation_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (company_id, owner_user_id, owner_role),
    UNIQUE (conversation_id),
    FOREIGN KEY (conversation_id, company_id, owner_user_id, owner_role)
        REFERENCES conversations (id, company_id, owner_user_id, owner_role)
        ON DELETE CASCADE
);

CREATE TABLE digest_releases (
    message_id uuid PRIMARY KEY,
    conversation_id uuid NOT NULL,
    company_id uuid NOT NULL,
    owner_user_id text NOT NULL,
    owner_role text NOT NULL,
    sequence bigint NOT NULL CHECK (sequence > 0),
    digest jsonb NOT NULL CHECK (jsonb_typeof(digest) = 'object'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (conversation_id, sequence),
    FOREIGN KEY (conversation_id, company_id, owner_user_id, owner_role)
        REFERENCES conversations (id, company_id, owner_user_id, owner_role)
        ON DELETE CASCADE
);

