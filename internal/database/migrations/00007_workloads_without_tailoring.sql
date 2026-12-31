-- +goose Up

-- What the server uses instead of a Tailoring for the workloads that a policy
-- selects and that have none. content looks like a Tailoring, and name is never one
-- that Kubernetes would accept.
CREATE TABLE policy_tailorings (
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    namespace  text NOT NULL,
    name       text NOT NULL,
    hash       bytea NOT NULL,
    content    jsonb NOT NULL,
    PRIMARY KEY (cluster_id, namespace, name)
);

-- Everything the server analyzes.
CREATE VIEW tailorings AS
    SELECT cluster_id, namespace, name, hash, content FROM cluster_objects
        WHERE kind = 'Tailoring' AND api_group = 'autoscaling.sartorproj.io'
    UNION ALL SELECT cluster_id, namespace, name, hash, content FROM policy_tailorings;

-- To find the others for the same workload.
CREATE INDEX policy_tailorings_target ON policy_tailorings ((content->'spec'->'target'->>'name'));
CREATE INDEX cluster_objects_target ON cluster_objects ((content->'spec'->'target'->>'name'))
    WHERE kind = 'Tailoring' AND api_group = 'autoscaling.sartorproj.io';

-- When a change was proposed that has a pull request now, or null if that isn't known.
ALTER TABLE changes ADD COLUMN proposed_at timestamptz;

-- The changes that were given up before there was a pull request.
CREATE TABLE withdrawn_changes (
    id                  text COLLATE "C" PRIMARY KEY,
    workload_id         bigint NOT NULL REFERENCES workloads (id) ON DELETE CASCADE,
    tailoring_cluster   text NOT NULL,
    tailoring_namespace text NOT NULL,
    tailoring_name      text NOT NULL,
    repository          text NOT NULL,
    branch              text NOT NULL,
    created_at          timestamptz NOT NULL,
    record              jsonb NOT NULL,
    requested_by        jsonb NOT NULL,
    withdrawn_at        timestamptz NOT NULL DEFAULT now(),
    reason              text NOT NULL
);
CREATE INDEX withdrawn_changes_created_at ON withdrawn_changes (created_at DESC, id);
CREATE INDEX withdrawn_changes_workload ON withdrawn_changes (workload_id);
