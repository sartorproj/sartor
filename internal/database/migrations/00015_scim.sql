-- +goose Up

-- People can now be sent by their identity provider before they sign in, disabled and deleted.
ALTER TABLE users
    ALTER COLUMN last_sign_in_at DROP NOT NULL,
    ALTER COLUMN last_sign_in_at DROP DEFAULT,
    -- What the identity provider sent over SCIM, or NULL for who only signed in.
    ADD COLUMN scim_profile jsonb,
    ADD COLUMN active boolean NOT NULL DEFAULT true,
    -- Tokens of the identity provider from before that time don't count.
    ADD COLUMN credentials_not_before timestamptz,
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now(),
    -- Somebody deleted keeps the id, for the audit log and old access rules, and nothing else.
    ADD COLUMN deleted_at timestamptz,
    DROP CONSTRAINT users_provider_issuer_subject_key;
CREATE UNIQUE INDEX users_subject ON users (provider, issuer, subject) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX users_scim_user_name ON users (provider, issuer, lower(user_name)) WHERE deleted_at IS NULL AND scim_profile IS NOT NULL;

-- Groups that an identity provider sent. A deleted one stays, so that another one with the same
-- external_id is known to be new.
CREATE TABLE scim_groups (
    id          text COLLATE "C" PRIMARY KEY,
    provider    text NOT NULL,
    issuer      text NOT NULL,
    external_id text CHECK (external_id <> ''),
    name        text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    deleted_at  timestamptz
);
CREATE UNIQUE INDEX scim_groups_external_id ON scim_groups (provider, issuer, external_id) WHERE deleted_at IS NULL;
CREATE INDEX scim_groups_deleted ON scim_groups (provider, issuer, external_id) WHERE deleted_at IS NOT NULL;

-- Whoever changes the members of a group locks the group first.
CREATE TABLE scim_group_members (
    group_id text COLLATE "C" NOT NULL REFERENCES scim_groups (id) ON DELETE CASCADE,
    user_id  text COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
);
CREATE INDEX scim_group_members_user ON scim_group_members (user_id);

-- When each identity provider last used SCIM, and since when what it sent is complete.
CREATE TABLE scim_providers (
    provider        text PRIMARY KEY,
    last_request_at timestamptz NOT NULL DEFAULT now(),
    confirmed_at    timestamptz NOT NULL DEFAULT now()
);

-- Tokens of identity providers from before that time don't count, for everybody.
ALTER TABLE sign_in ADD COLUMN ended_at timestamptz;

ALTER TABLE access_rules
    DROP CONSTRAINT access_rules_subject_type_check,
    ADD CONSTRAINT access_rules_subject_type_check CHECK (subject_type IN ('apiKey', 'person', 'group', 'scimGroup'));
