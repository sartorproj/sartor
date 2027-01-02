-- +goose Up

-- What people allow for the nodes of a cluster. Without a row, Sartor leaves them alone.
CREATE TABLE drain_settings (
    cluster_id      bigint PRIMARY KEY REFERENCES clusters (id) ON DELETE CASCADE,
    mode            text NOT NULL CHECK (mode IN ('off', 'dryRun', 'on')),
    max_per_day     integer NOT NULL,
    ready_timeout   interval NOT NULL,
    removal_timeout interval NOT NULL,
    -- Whoever asked for a plan can approve it.
    allow_self      boolean NOT NULL,
    set_by          jsonb NOT NULL,
    -- Ends the pause after pods that didn't get ready.
    settled_at      timestamptz NOT NULL DEFAULT now(),
    -- When the agent is asked for the next plan, and what it said the last time.
    plan_at         timestamptz NOT NULL DEFAULT now(),
    planned_at      timestamptz,
    answer          jsonb,
    error           text NOT NULL DEFAULT '',
    -- The node that somebody wants a plan for, until the agent was asked.
    wanted_node     text NOT NULL DEFAULT '',
    wanted_by       jsonb,
    wanted_try_at   timestamptz
);

-- Plans to empty a node, and what became of them.
CREATE TABLE node_drains (
    id           text COLLATE "C" PRIMARY KEY,
    cluster_id   bigint NOT NULL REFERENCES clusters (id) ON DELETE CASCADE,
    node         text NOT NULL,
    -- starting is until the agent said that it has it.
    state        text NOT NULL CHECK (state IN ('planned', 'starting', 'running', 'ended')),
    dry_run      boolean NOT NULL,
    plan         jsonb NOT NULL,
    price        jsonb,
    -- NULL when Sartor proposed it.
    requested_by jsonb,
    planned_at   timestamptz NOT NULL DEFAULT now(),
    checked_at   timestamptz NOT NULL DEFAULT now(),
    start_before timestamptz,
    sent_at      timestamptz,
    try_at       timestamptz NOT NULL DEFAULT now(),
    error        text NOT NULL DEFAULT '',
    stop_at      timestamptz,
    stop_by      jsonb,
    stop_message text NOT NULL DEFAULT '',
    -- What the agent reported last.
    progress     jsonb,
    result       text NOT NULL DEFAULT '',
    reason       text NOT NULL DEFAULT '',
    message      text NOT NULL DEFAULT '',
    ended_at     timestamptz,
    CHECK ((state = 'ended') = (ended_at IS NOT NULL))
);
-- One at a time.
CREATE UNIQUE INDEX node_drains_open ON node_drains (cluster_id) WHERE state <> 'ended';
CREATE INDEX node_drains_cluster ON node_drains (cluster_id, planned_at DESC);

-- An approval is for a workload, or for a node of a cluster. The id of its change is that of the drain then.
ALTER TABLE approvals
    ALTER COLUMN workload_id DROP NOT NULL,
    ADD COLUMN cluster_id bigint REFERENCES clusters (id) ON DELETE CASCADE,
    ADD CHECK ((workload_id IS NULL) <> (cluster_id IS NULL));
CREATE INDEX approvals_cluster ON approvals (cluster_id) WHERE cluster_id IS NOT NULL;
