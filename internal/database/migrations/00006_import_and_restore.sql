-- +goose Up

-- That of the status of a controller that is in the result, or empty. See
-- TailoringStatus.imported of the agent protocol.
ALTER TABLE tailoring_status ADD COLUMN imported text NOT NULL DEFAULT '';

-- When the result was compared with the pull requests in Git, or null if that has to
-- be done before the next write: others may have opened some, or the database is from
-- a backup.
ALTER TABLE tailoring_status ADD COLUMN git_checked_at timestamptz;

-- Whether a controller was in the cluster before. The branches of its pull requests
-- have other names.
ALTER TABLE agents ADD COLUMN had_controller boolean NOT NULL DEFAULT false;

-- What the agent of each cluster was given to keep. It has one that isn't here
-- when the database is older than what has happened, because a backup was restored.
CREATE TABLE agent_marks (
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    mark       text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, mark)
);
