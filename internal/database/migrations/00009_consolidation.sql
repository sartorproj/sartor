-- +goose Up

-- What was found out from the last nodes and pods of each cluster. It goes when they
-- are deleted, because the agent doesn't collect them any more or is in another
-- cluster.
CREATE TABLE consolidation_reports (
    cluster_id   bigint PRIMARY KEY REFERENCES node_snapshots (cluster_id) ON DELETE CASCADE,
    -- Both are NULL until one has succeeded. collected_at is by the clock of the agent.
    collected_at timestamptz,
    -- consolidation.Result as JSON, compressed with gzip.
    report       bytea,
    -- Changes whenever the row does.
    revision     bigint NOT NULL DEFAULT 1,
    -- Why the last attempt failed, or empty.
    error        text NOT NULL DEFAULT '',
    failed_at    timestamptz
);
ALTER TABLE consolidation_reports ALTER COLUMN report SET STORAGE EXTERNAL;

-- When each blocker was seen, by the clock of the agent.
CREATE TABLE consolidation_blockers (
    cluster_id  bigint NOT NULL REFERENCES node_snapshots (cluster_id) ON DELETE CASCADE,
    id          text NOT NULL,
    first_seen  timestamptz NOT NULL,
    last_seen   timestamptz NOT NULL,
    resolved_at timestamptz,
    -- What the last report with it said, as JSON. NULL while it is there.
    content     bytea,
    PRIMARY KEY (cluster_id, id)
);
CREATE INDEX consolidation_blockers_resolved ON consolidation_blockers (resolved_at) WHERE resolved_at IS NOT NULL;
