-- +goose Up

-- Alerts that are sent on to services that decide who hears of them.

-- What is known about each of these services.
CREATE TABLE forward_destinations (
    integration   text COLLATE "C" PRIMARY KEY,
    -- Alerts that fired already before this aren't sent.
    since         timestamptz NOT NULL DEFAULT now(),
    -- When a server last had settings for it. After some time without any, it counts as new.
    seen_at       timestamptz NOT NULL DEFAULT now(),
    -- The settings that say which alerts are sent.
    filter        text NOT NULL,
    -- Nothing is sent before, or null.
    paused_until  timestamptz,
    -- How many requests in a row had no answer, or one that isn't about a single alert.
    failures      integer NOT NULL DEFAULT 0,
    last_sent_at  timestamptz,
    last_error    text NOT NULL DEFAULT '',
    last_error_at timestamptz
);

-- One row for each time that an alert fires, and each service.
CREATE TABLE alert_forwards (
    -- Without a reference, because the service still has to hear of the end of an alert that was
    -- deleted.
    alert_id        text COLLATE "C" NOT NULL,
    integration     text COLLATE "C" NOT NULL,
    -- The receiver of what the same service sends to Sartor.
    receiver        text COLLATE "C" NOT NULL DEFAULT '',
    generation      integer NOT NULL,
    -- What the service knows it by.
    key             text NOT NULL,
    title           text NOT NULL,
    severity        text NOT NULL,
    -- filtered is for alerts that the settings leave out, and skipped for those that are too old.
    -- lost is one that the service has, and that nobody reports any more.
    state           text NOT NULL CHECK (state IN ('filtered', 'skipped', 'waiting', 'sent', 'lost', 'done', 'failed')),
    -- Whether it is about the end.
    resolving       boolean NOT NULL DEFAULT false,
    -- Whether the service can have it as one that fires. It is set before a request, because nobody
    -- knows what became of one without an answer.
    maybe_open      boolean NOT NULL DEFAULT false,
    -- When the alert was last heard of when it was decided to leave it out.
    looked_at       timestamptz,
    -- Until when it waits for what is being found out about it.
    wait_until      timestamptz NOT NULL DEFAULT now(),
    attempts        integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    wanted_at       timestamptz NOT NULL DEFAULT now(),
    sent_at         timestamptz,
    finished_at     timestamptz,
    -- When to see whether there is more to say, or null.
    update_at       timestamptz,
    updates         integer NOT NULL DEFAULT 0,
    content_hash    text NOT NULL DEFAULT '',
    -- How many lines of logs the audit log says were sent.
    log_lines       integer NOT NULL DEFAULT 0,
    error_code      text NOT NULL DEFAULT '',
    error           text NOT NULL DEFAULT '',
    PRIMARY KEY (alert_id, integration, generation)
);
CREATE INDEX alert_forwards_due ON alert_forwards (integration, next_attempt_at) WHERE state = 'waiting';
CREATE INDEX alert_forwards_live ON alert_forwards (integration, state) WHERE state IN ('filtered', 'waiting', 'sent', 'lost', 'failed');
CREATE INDEX alert_forwards_receiver ON alert_forwards (receiver);
CREATE INDEX alert_forwards_finished ON alert_forwards (finished_at) WHERE finished_at IS NOT NULL;

-- The alert that the service made an incident of, if Sartor sent it there.
ALTER TABLE incidents ADD COLUMN alert_id text COLLATE "C" REFERENCES alerts (id) ON DELETE SET NULL;
-- When the service was last asked which alerts an incident has, for one that doesn't say that itself.
ALTER TABLE incidents ADD COLUMN alerts_asked_at timestamptz;
CREATE INDEX incidents_alert ON incidents (alert_id) WHERE alert_id IS NOT NULL;
