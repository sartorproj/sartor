-- +goose Up

-- What the agent allows for a change. NULL when it hasn't said.
ALTER TABLE agents ADD COLUMN apply_limits jsonb;

-- The change that the agent of the cluster applies, as long as something can still become of it.
ALTER TABLE tailoring_status ADD COLUMN applied_change text COLLATE "C" NOT NULL DEFAULT '';
CREATE INDEX tailoring_status_applied_change ON tailoring_status (applied_change) WHERE applied_change <> '';

-- Changes that somebody wants to have undone, or that Sartor undoes because the workload got worse.
CREATE TABLE change_undos (
    change_id    text COLLATE "C" PRIMARY KEY,
    cluster_id   bigint NOT NULL REFERENCES clusters (id) ON DELETE CASCADE,
    namespace    text COLLATE "C" NOT NULL,
    kind         text COLLATE "C" NOT NULL,
    name         text COLLATE "C" NOT NULL,
    workload_uid text NOT NULL,
    -- Nothing gets less than it has, because no person asked for it.
    only_more    boolean NOT NULL,
    message      text NOT NULL,
    requested_by jsonb NOT NULL,
    requested_at timestamptz NOT NULL DEFAULT now(),
    -- When the agent said that it does it.
    sent_at      timestamptz,
    try_at       timestamptz NOT NULL DEFAULT now(),
    error        text NOT NULL DEFAULT ''
);
CREATE INDEX change_undos_cluster ON change_undos (cluster_id, try_at) WHERE sent_at IS NULL;

-- What holds up all changes in a cluster, or in one namespace of it. A row with none stays after
-- a pause or stop was ended, so that the agent is told.
CREATE TABLE change_brakes (
    cluster_id bigint NOT NULL REFERENCES clusters (id) ON DELETE CASCADE,
    -- Empty for all namespaces.
    namespace  text COLLATE "C" NOT NULL,
    id         text COLLATE "C" NOT NULL,
    brake      text NOT NULL CHECK (brake IN ('none', 'pause', 'stop')),
    reason     text NOT NULL,
    set_by     jsonb NOT NULL,
    set_at     timestamptz NOT NULL DEFAULT now(),
    sent_at    timestamptz,
    error      text NOT NULL DEFAULT '',
    PRIMARY KEY (cluster_id, namespace)
);

-- What was last seen of the pauses that agents make by themselves, and of the stops that somebody
-- makes in a cluster, so that each is recorded once.
CREATE TABLE seen_brakes (
    cluster_id bigint NOT NULL REFERENCES clusters (id) ON DELETE CASCADE,
    namespace  text COLLATE "C" NOT NULL,
    -- That of the object in cluster_objects.
    hash       bytea NOT NULL DEFAULT '',
    paused     boolean NOT NULL DEFAULT false,
    stopped    boolean NOT NULL DEFAULT false,
    revision   bigint NOT NULL DEFAULT 0,
    -- Whether a pause of the agent goes on, also when somebody has paused everything since. Then only
    -- that pause is in the object, and ending it ends both.
    by_agent   boolean NOT NULL DEFAULT false,
    PRIMARY KEY (cluster_id, namespace)
);
CREATE INDEX cluster_objects_applied ON cluster_objects (cluster_id, namespace) WHERE kind = 'AppliedResources';

-- The next edit of a policy by somebody known, after somebody unknown replaced or removed this version.
ALTER TABLE former_rules ADD COLUMN taken_over jsonb;
