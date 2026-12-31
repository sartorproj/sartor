-- +goose Up

-- People who have signed in. The provider's issuer and its subject say who somebody is, never a
-- name or an email, which others can get later.
CREATE TABLE users (
    id              text COLLATE "C" PRIMARY KEY,
    provider        text NOT NULL,
    issuer          text NOT NULL,
    subject         text NOT NULL CHECK (subject <> ''),
    name            text NOT NULL,
    user_name       text NOT NULL DEFAULT '',
    email           text NOT NULL DEFAULT '',
    -- The groups at the last sign-in, and why there are none.
    groups          text[] NOT NULL DEFAULT '{}',
    groups_problem  text NOT NULL DEFAULT '' CHECK (groups_problem IN ('', 'no_groups', 'too_many_groups')),
    created_at      timestamptz NOT NULL DEFAULT now(),
    last_sign_in_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, issuer, subject)
);

-- Sessions of browsers. One without a person is from the recovery key with this hash.
CREATE TABLE sessions (
    id                text COLLATE "C" PRIMARY KEY,
    secret_hash       bytea NOT NULL,
    user_id           text COLLATE "C" REFERENCES users (id) ON DELETE CASCADE,
    recovery_key_hash bytea,
    -- What the identity provider issued, encrypted. It is only for signing out there.
    id_token          bytea,
    created_at        timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    CHECK ((user_id IS NULL) = (recovery_key_hash IS NOT NULL))
);
CREATE INDEX sessions_user ON sessions (user_id);
CREATE INDEX sessions_expires_at ON sessions (expires_at);

CREATE TABLE personal_tokens (
    id           text COLLATE "C" PRIMARY KEY,
    secret_hash  bytea NOT NULL,
    user_id      text COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name         text NOT NULL,
    access       text NOT NULL CHECK (access IN ('read', 'write')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    last_used_at timestamptz
);
CREATE INDEX personal_tokens_user ON personal_tokens (user_id);
CREATE INDEX personal_tokens_expires_at ON personal_tokens (expires_at);

-- When somebody tried the recovery key, on all servers together.
CREATE TABLE recovery_attempts (
    at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE access_rules
    DROP CONSTRAINT access_rules_subject_type_check,
    ADD CONSTRAINT access_rules_subject_type_check CHECK (subject_type IN ('apiKey', 'person', 'group')),
    ADD CHECK ((subject_type = 'apiKey') = (subject_provider = ''));

CREATE TABLE sign_in (
    only_row    boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    -- When a server last noticed that the database was restored from a backup.
    restored_at timestamptz,
    -- The key of the signatures in agent_marks. A copy of the database has the same.
    mark_key    bytea NOT NULL DEFAULT uuid_send(gen_random_uuid()) || uuid_send(gen_random_uuid())
);
INSERT INTO sign_in DEFAULT VALUES;
