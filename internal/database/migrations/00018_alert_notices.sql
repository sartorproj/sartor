-- +goose Up

-- What Sartor has done about each alert.

-- An alert can change without an event, so this has what it was like when it was last looked
-- at. There is no row before that.
CREATE TABLE alert_watches (
    alert_id   text COLLATE "C" PRIMARY KEY REFERENCES alerts (id) ON DELETE CASCADE,
    -- A hash of everything that matters for messages and evidence.
    seen       text NOT NULL,
    -- That of the cluster and the workload alone.
    place      text NOT NULL,
    generation integer NOT NULL,
    -- When this generation began to fire. Evidence is about that time.
    started_at timestamptz NOT NULL,
    -- Until when a first message waits for the evidence.
    wait_until timestamptz NOT NULL,
    -- When to look again although nothing has changed, or null.
    due_at     timestamptz
);
CREATE INDEX alert_watches_due_at ON alert_watches (due_at) WHERE due_at IS NOT NULL;

-- When there are too many alerts for one destination, a single message is about all of them.
CREATE TABLE alert_storms (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Empty for alerts without a route.
    route       text NOT NULL,
    integration text NOT NULL,
    destination text NOT NULL,
    -- Critical alerts are counted for themselves, so that others can't hide them.
    critical    boolean NOT NULL,
    fallback    jsonb,
    started_at  timestamptz NOT NULL DEFAULT now(),
    ended_at    timestamptz,
    -- When to say again how many there are. That goes on after the end, until none of them
    -- fires, but only for some hours. Then it is null.
    refresh_at  timestamptz,
    -- When there was last a new message about it, and how many there were. People don't hear of a
    -- message that only changes.
    told_at     timestamptz,
    -- How many of its alerts fired then.
    told_firing integer NOT NULL DEFAULT 0,
    posts       integer NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX alert_storms_open ON alert_storms (route, integration, destination, critical) WHERE ended_at IS NULL;
CREATE INDEX alert_storms_refresh_at ON alert_storms (refresh_at) WHERE refresh_at IS NOT NULL;

-- Who was told about an alert, and what.
CREATE TABLE alert_notices (
    alert_id    text COLLATE "C" NOT NULL REFERENCES alerts (id) ON DELETE CASCADE,
    integration text NOT NULL,
    destination text NOT NULL,
    route       text NOT NULL,
    fallback    jsonb,
    -- Null when there is no message of its own.
    told_at     timestamptz,
    -- The one that this alert is counted in instead of having its own message.
    storm_id    bigint REFERENCES alert_storms (id) ON DELETE SET NULL,
    -- Whether there was a new message about the storm since this alert is in it.
    in_summary  boolean NOT NULL DEFAULT false,
    -- Whether no route names this destination any more. It hears how the alert goes on, but
    -- gets no more details.
    moved       boolean NOT NULL DEFAULT false,
    -- When it last counted for the limit, and for which one.
    counted_at  timestamptz NOT NULL DEFAULT now(),
    critical    boolean NOT NULL,
    -- What people know.
    generation  integer NOT NULL,
    state       text NOT NULL,
    severity    text NOT NULL,
    -- How many of its signals fired at most since then.
    signals     integer NOT NULL,
    PRIMARY KEY (alert_id, integration, destination)
);
CREATE INDEX alert_notices_counted ON alert_notices (route, integration, destination, critical, counted_at);
CREATE INDEX alert_notices_storm ON alert_notices (storm_id) WHERE storm_id IS NOT NULL;
-- To find those that ended without anybody hearing of it.
CREATE INDEX alert_notices_firing ON alert_notices (alert_id) WHERE state = 'firing';

-- Evidence is also collected for clusters without an agent. The jobs that need one are
-- removed by those who made them.
ALTER TABLE jobs DROP CONSTRAINT jobs_cluster_id_fkey,
    ADD CONSTRAINT jobs_cluster_id_fkey FOREIGN KEY (cluster_id) REFERENCES clusters (id) ON DELETE CASCADE;
