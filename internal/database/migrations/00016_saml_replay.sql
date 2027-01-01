-- +goose Up

-- Answers of a SAML identity provider that were used already, so that each counts once
-- on all servers together. The key is a hash of the entity ID and the ID of the assertion.
CREATE TABLE saml_replay (
    key        bytea PRIMARY KEY,
    expires_at timestamptz NOT NULL
);
CREATE INDEX saml_replay_expires_at ON saml_replay (expires_at);
