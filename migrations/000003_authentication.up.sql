-- P1.1c: Authentication — opaque server-side sessions and email verification tokens.
--
-- Requires migration 000002 (users) and PostgreSQL 18+ for uuidv7().
--
-- Only SHA-256 hashes of high-entropy opaque tokens are stored. Raw session,
-- CSRF and verification tokens are never persisted. Foreign keys use
-- ON DELETE RESTRICT, matching the existing schema convention: removing a
-- global user never silently cascades into auth records or organisation data.
--
-- An issuing operation deletes any existing unconsumed verification token for
-- the same user before inserting a new one; the partial unique index below
-- enforces at most one unconsumed token per user at a time.

CREATE TABLE user_sessions (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    user_id uuid NOT NULL,
    token_hash bytea NOT NULL,
    csrf_token_hash bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    last_used_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz,
    CONSTRAINT user_sessions_token_hash_key UNIQUE (token_hash),
    CONSTRAINT user_sessions_token_hash_check CHECK (octet_length(token_hash) = 32),
    CONSTRAINT user_sessions_csrf_token_hash_check CHECK (octet_length(csrf_token_hash) = 32),
    CONSTRAINT user_sessions_expiry_check CHECK (expires_at > created_at),
    CONSTRAINT user_sessions_last_used_at_check CHECK (last_used_at >= created_at),
    CONSTRAINT user_sessions_revoked_at_check CHECK (revoked_at IS NULL OR revoked_at >= created_at),
    CONSTRAINT user_sessions_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE RESTRICT
);

-- Supports "revoke all active sessions for this user" and user session lookups.
CREATE INDEX user_sessions_user_id_active_idx
    ON user_sessions (user_id)
    WHERE revoked_at IS NULL;

CREATE TABLE email_verification_tokens (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    user_id uuid NOT NULL,
    token_hash bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    CONSTRAINT email_verification_tokens_token_hash_key UNIQUE (token_hash),
    CONSTRAINT email_verification_tokens_token_hash_check CHECK (octet_length(token_hash) = 32),
    CONSTRAINT email_verification_tokens_expiry_check CHECK (expires_at > created_at),
    CONSTRAINT email_verification_tokens_consumed_at_check CHECK (
        consumed_at IS NULL OR consumed_at >= created_at
    ),
    CONSTRAINT email_verification_tokens_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE RESTRICT
);

CREATE INDEX email_verification_tokens_user_id_idx
    ON email_verification_tokens (user_id);

-- At most one unconsumed token per user. Issuing a new token removes earlier
-- unconsumed tokens in the same transaction, invalidating them immediately.
CREATE UNIQUE INDEX email_verification_tokens_one_unconsumed_per_user_idx
    ON email_verification_tokens (user_id)
    WHERE consumed_at IS NULL;
