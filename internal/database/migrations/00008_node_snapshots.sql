-- +goose Up

-- The last nodes and pods of each cluster whose agent collects them.
CREATE TABLE node_snapshots (
    cluster_id   bigint PRIMARY KEY REFERENCES agents (cluster_id) ON DELETE CASCADE,
    -- By the clock of the agent.
    collected_at timestamptz NOT NULL,
    received_at  timestamptz NOT NULL DEFAULT now(),
    -- Whether the agent couldn't read all kinds.
    partial      boolean NOT NULL,
    -- sartor.agent.v1.NodeFacts, compressed with gzip.
    facts        bytea NOT NULL
);
-- Compressing it again would be a waste of time.
ALTER TABLE node_snapshots ALTER COLUMN facts SET STORAGE EXTERNAL;
