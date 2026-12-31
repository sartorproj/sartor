-- +goose Up

-- Where the metrics of a cluster come from, and whether its agent reaches them.
ALTER TABLE agents
    ADD COLUMN metrics_source     text NOT NULL DEFAULT 'auto' CHECK (metrics_source IN ('auto', 'agent', 'central')),
    -- The value of the cluster label in the central metrics, if it isn't the name.
    ADD COLUMN metrics_label      text NOT NULL DEFAULT '',
    ADD COLUMN metrics_checked_at timestamptz,
    ADD COLUMN metrics_error      text NOT NULL DEFAULT '';

-- A job can be about one of many things. cluster_id is the cluster it needs, and
-- version changes with what it is about.
ALTER TABLE jobs
    ADD COLUMN cluster_id bigint REFERENCES agents (cluster_id) ON DELETE CASCADE,
    ADD COLUMN version    text NOT NULL DEFAULT '';
CREATE INDEX jobs_cluster ON jobs (cluster_id) WHERE cluster_id IS NOT NULL;

CREATE INDEX cluster_objects_tailorings ON cluster_objects (cluster_id, namespace, name) WHERE kind = 'Tailoring';

-- The cluster of the Tailoring, or empty for that of Sartor in older rows.
ALTER TABLE changes ADD COLUMN tailoring_cluster text NOT NULL DEFAULT '';

-- What the analyses found out about the Tailorings of clusters with an agent.
CREATE TABLE tailoring_status (
    cluster_id    bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    namespace     text NOT NULL,
    name          text NOT NULL,
    -- A Tailoring that was deleted and created again starts over.
    uid           text NOT NULL,
    -- Not jsonb, which can't keep every text that JSON can have.
    status        json NOT NULL,
    revision      bigint NOT NULL DEFAULT 1,
    updated_at    timestamptz NOT NULL DEFAULT now(),
    -- The revision whose summary the agent has written into the cluster, and when
    -- to try again if that failed.
    sent_revision bigint NOT NULL DEFAULT 0,
    send_after    timestamptz NOT NULL DEFAULT now(),
    send_failures integer NOT NULL DEFAULT 0,
    PRIMARY KEY (cluster_id, namespace, name)
);
CREATE INDEX tailoring_status_unsent ON tailoring_status (cluster_id, send_after) WHERE revision <> sent_revision;

-- The last scan of each cluster with an agent for workloads without a Tailoring.
CREATE TABLE discovery_reports (
    cluster_id   bigint PRIMARY KEY REFERENCES agents (cluster_id) ON DELETE CASCADE,
    -- That of the last scan that finished.
    report       json,
    generated_at timestamptz,
    -- Why the last scan failed, or empty.
    error        text NOT NULL DEFAULT '',
    failed_at    timestamptz
);
