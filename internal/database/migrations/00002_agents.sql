-- +goose Up

-- The numbers of connections. None is used twice, so one that is still open after
-- its cluster was removed and created again can't pass for a new one.
CREATE SEQUENCE agent_sessions;

-- The clusters that have, or will have, an agent, with its last connection.
CREATE TABLE agents (
    cluster_id         bigint PRIMARY KEY REFERENCES clusters (id) ON DELETE CASCADE,
    created_at         timestamptz NOT NULL DEFAULT now(),
    created_by         jsonb NOT NULL,
    -- The UID of the namespace kube-system, unknown until an agent registers.
    cluster_uid        text UNIQUE CHECK (cluster_uid <> ''),
    registered_at      timestamptz,
    -- When somebody revoked it, until it is registered again.
    revoked_at         timestamptz,
    -- session grows with every connection. Only the newest one may write.
    session            bigint NOT NULL DEFAULT nextval('agent_sessions'),
    server             text NOT NULL DEFAULT '',
    instance           text NOT NULL DEFAULT '',
    transport          text NOT NULL DEFAULT '',
    version            text NOT NULL DEFAULT '',
    kubernetes_version text NOT NULL DEFAULT '',
    capabilities       text[] NOT NULL DEFAULT '{}',
    collectors         jsonb NOT NULL DEFAULT '[]',
    connected_at       timestamptz,
    last_seen_at       timestamptz,
    closed_at          timestamptz,
    -- When the server last had everything there is in the cluster.
    snapshot_at        timestamptz,
    -- How often another instance took over from one that was still connected.
    takeovers          integer NOT NULL DEFAULT 0,
    takeovers_since    timestamptz
);

-- Bootstrap tokens, which are exchanged for a certificate once.
CREATE TABLE agent_tokens (
    id          text PRIMARY KEY,
    secret_hash bytea NOT NULL CHECK (length(secret_hash) = 32),
    cluster_id  bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    -- Whether it may register another cluster than the one that had the name.
    replaces    boolean NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  jsonb NOT NULL,
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    used_at     timestamptz
);
CREATE INDEX agent_tokens_cluster ON agent_tokens (cluster_id);

-- Every certificate that was signed. Others are not accepted.
CREATE TABLE agent_certificates (
    fingerprint   bytea PRIMARY KEY CHECK (length(fingerprint) = 32),
    cluster_id    bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    token_id      text UNIQUE REFERENCES agent_tokens (id) ON DELETE CASCADE,
    public_key    bytea NOT NULL,
    certificate   bytea NOT NULL,
    issued_at     timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    first_used_at timestamptz,
    revoked_at    timestamptz
);
CREATE INDEX agent_certificates_cluster ON agent_certificates (cluster_id);

-- What went wrong with the agent of a cluster and somebody should know.
CREATE TABLE agent_problems (
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    code       text NOT NULL,
    message    text NOT NULL,
    count      bigint NOT NULL DEFAULT 1,
    first_at   timestamptz NOT NULL DEFAULT now(),
    last_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, code)
);

-- The objects of a cluster, as its agent sent them.
CREATE TABLE cluster_objects (
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    api_group  text NOT NULL,
    kind       text NOT NULL,
    namespace  text NOT NULL,
    name       text NOT NULL,
    version    text NOT NULL,
    hash       bytea NOT NULL,
    content    jsonb NOT NULL,
    memory     jsonb NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, api_group, kind, namespace, name)
);
