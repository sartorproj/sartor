-- +goose Up

-- Alerts, what is known about them, and the messages that were sent.
--
-- Clusters are named by their row, so that everything about a cluster goes with it.
-- Workloads are named by text, because a row of workloads is removed when it has no
-- history. An empty text stands for what isn't known.

-- What is known about each integration, for all servers.
CREATE TABLE integration_checks (
    integration    text COLLATE "C" PRIMARY KEY,
    -- The last check. Both are null when there was none.
    checked_at     timestamptz,
    -- Empty when it worked.
    error_code     text,
    message        text NOT NULL DEFAULT '',
    -- When a receiver last got something that it accepted.
    last_signal_at timestamptz,
    CHECK ((checked_at IS NULL) = (error_code IS NULL))
);

-- What is known about the connection to Git, from checks and from real pull requests.
CREATE TABLE git_checks (
    -- Stands for the settings, so that a result doesn't count for others.
    settings         text COLLATE "C" NOT NULL,
    -- Empty for the connection itself. Otherwise a repository that can't be used.
    repository       text COLLATE "C" NOT NULL,
    checked_at       timestamptz NOT NULL DEFAULT now(),
    -- Empty when it works.
    reason           text NOT NULL,
    message          text NOT NULL DEFAULT '',
    -- The version of the Secret that was checked, or empty when only a pull request told.
    secret_version   text NOT NULL DEFAULT '',
    token_expires_at timestamptz,
    PRIMARY KEY (settings, repository)
);

-- What receivers got, because it can come twice.
CREATE TABLE alert_deliveries (
    receiver    text COLLATE "C" NOT NULL,
    delivery_id text COLLATE "C" NOT NULL CHECK (length(delivery_id) <= 256),
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (receiver, delivery_id)
);
CREATE INDEX alert_deliveries_received_at ON alert_deliveries (received_at);

-- An alert is what belongs together and is reported together: signals of one receiver
-- with the same group, in the same cluster and about the same workload.
CREATE TABLE alerts (
    -- Part of the address in messages, so it never changes.
    id           text COLLATE "C" PRIMARY KEY,
    receiver     text NOT NULL,
    -- A hash of what the signals have in common.
    group_key    bytea NOT NULL CHECK (length(group_key) = 32),
    -- Null when no cluster was recognized. Only who sees everything can see it then.
    cluster_id   bigint REFERENCES clusters (id) ON DELETE CASCADE,
    namespace    text NOT NULL DEFAULT '',
    api_group    text NOT NULL DEFAULT '',
    kind         text NOT NULL DEFAULT '',
    name         text NOT NULL DEFAULT '',
    -- Why there is no workload.
    unmatched    text NOT NULL DEFAULT '',
    -- lost is for one that is not reported any more, without having been resolved.
    state        text NOT NULL CHECK (state IN ('firing', 'resolved', 'lost')),
    severity     text NOT NULL,
    title        text NOT NULL,
    description  text NOT NULL DEFAULT '',
    source_url   text NOT NULL DEFAULT '',
    -- Grows when it fires again soon after it ended.
    generation   integer NOT NULL DEFAULT 1,
    opened_at    timestamptz NOT NULL,
    -- Null while it is firing.
    ended_at     timestamptz,
    last_seen_at timestamptz NOT NULL,
    CHECK ((state = 'firing') = (ended_at IS NULL)),
    CHECK (cluster_id IS NOT NULL OR namespace = '' AND kind = '' AND name = '')
);
-- At most one of them is firing.
CREATE UNIQUE INDEX alerts_firing ON alerts (receiver, group_key) WHERE ended_at IS NULL;
CREATE INDEX alerts_group ON alerts (receiver, group_key, ended_at DESC);
CREATE INDEX alerts_opened_at ON alerts (opened_at DESC, id);
CREATE INDEX alerts_cluster ON alerts (cluster_id, opened_at DESC, id);
CREATE INDEX alerts_ended_at ON alerts (ended_at);

-- The single alerts of the service.
CREATE TABLE alert_signals (
    alert_id     text COLLATE "C" NOT NULL REFERENCES alerts (id) ON DELETE CASCADE,
    fingerprint  text COLLATE "C" NOT NULL CHECK (length(fingerprint) <= 512),
    state        text NOT NULL CHECK (state IN ('firing', 'resolved', 'lost')),
    severity     text NOT NULL,
    title        text NOT NULL,
    description  text NOT NULL DEFAULT '',
    labels       jsonb NOT NULL DEFAULT '{}',
    source_url   text NOT NULL DEFAULT '',
    starts_at    timestamptz,
    ends_at      timestamptz,
    -- By the clock of the service. An older state never replaces a newer one.
    state_at     timestamptz,
    last_seen_at timestamptz NOT NULL,
    seen_count   bigint NOT NULL DEFAULT 1,
    -- The longest time between two deliveries, which says after how long it is lost.
    longest_gap  interval NOT NULL DEFAULT '0',
    PRIMARY KEY (alert_id, fingerprint)
);
CREATE INDEX alert_signals_fingerprint ON alert_signals (fingerprint);

CREATE TABLE incidents (
    id           text COLLATE "C" PRIMARY KEY,
    receiver     text NOT NULL,
    external_id  text COLLATE "C" NOT NULL CHECK (length(external_id) <= 512),
    state        text NOT NULL CHECK (state IN ('firing', 'resolved', 'unknown')),
    severity     text NOT NULL,
    title        text NOT NULL,
    source_url   text NOT NULL DEFAULT '',
    -- The service doesn't show it to everybody. There is only its id then.
    restricted   boolean NOT NULL DEFAULT false,
    started_at   timestamptz NOT NULL,
    ended_at     timestamptz,
    state_at     timestamptz,
    last_seen_at timestamptz NOT NULL,
    UNIQUE (receiver, external_id)
);
CREATE INDEX incidents_started_at ON incidents (started_at DESC, id);

-- What was found out about an alert, by kind, such as changes or usage.
CREATE TABLE alert_evidence (
    alert_id     text COLLATE "C" NOT NULL REFERENCES alerts (id) ON DELETE CASCADE,
    kind         text COLLATE "C" NOT NULL,
    generation   integer NOT NULL,
    status       text NOT NULL,
    message      text NOT NULL DEFAULT '',
    data         jsonb,
    collected_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (alert_id, kind)
);

-- The logs around an alert, which are encrypted. They are in a table of their own,
-- because few may read them and they go first.
CREATE TABLE alert_logs (
    alert_id   text COLLATE "C" NOT NULL REFERENCES alerts (id) ON DELETE CASCADE,
    pod        text COLLATE "C" NOT NULL,
    container  text COLLATE "C" NOT NULL,
    previous   boolean NOT NULL,
    generation integer NOT NULL,
    source     text NOT NULL,
    sealed     bytea NOT NULL,
    line_count integer NOT NULL,
    truncated  boolean NOT NULL,
    redacted   integer NOT NULL,
    read_at    timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (alert_id, pod, container, previous)
);
CREATE INDEX alert_logs_expires_at ON alert_logs (expires_at);
-- Compressing it again would be a waste of time.
ALTER TABLE alert_logs ALTER COLUMN sealed SET STORAGE EXTERNAL;

-- What Sartor would change in Git.
CREATE TABLE alert_fixes (
    alert_id    text COLLATE "C" PRIMARY KEY REFERENCES alerts (id) ON DELETE CASCADE,
    -- A hash of the proposal, so that nobody sends another one than they have read.
    version     text NOT NULL,
    state       text NOT NULL,
    reason      text NOT NULL DEFAULT '',
    message     text NOT NULL DEFAULT '',
    proposal    jsonb,
    -- That of the table changes, which may not be there yet or not any more.
    change_id   text NOT NULL DEFAULT '',
    computed_at timestamptz NOT NULL DEFAULT now()
);

-- Where messages go. The first one that matches counts.
CREATE TABLE alert_routes (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name          text COLLATE "C" NOT NULL UNIQUE,
    position      integer NOT NULL,
    settings      jsonb NOT NULL,
    enabled       boolean NOT NULL,
    -- From a sequence, so that one that is deleted and made again has another.
    revision      bigint GENERATED BY DEFAULT AS IDENTITY,
    created_at    timestamptz NOT NULL DEFAULT now(),
    created_by    jsonb NOT NULL,
    updated_at    timestamptz NOT NULL DEFAULT now(),
    updated_by    jsonb,
    -- So that two of them can change places in one transaction.
    CONSTRAINT alert_routes_position UNIQUE (position) DEFERRABLE INITIALLY DEFERRED
);

-- Messages that wait to be sent, or were.
CREATE TABLE messages (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- What makes the same message the same, so that it is only added once.
    key             text COLLATE "C" NOT NULL UNIQUE CHECK (length(key) <= 512),
    -- Null for messages that aren't about an alert, such as tests.
    alert_id        text COLLATE "C" REFERENCES alerts (id) ON DELETE CASCADE,
    integration     text NOT NULL,
    -- Empty for the one in the settings of the integration.
    destination     text NOT NULL DEFAULT '',
    -- integration.Message. An update replaces it.
    content         jsonb NOT NULL,
    -- What the integration calls the message, once it was sent.
    ref             text NOT NULL DEFAULT '',
    state           text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'failed')),
    attempts        integer NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT now(),
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    sent_at         timestamptz,
    finished_at     timestamptz,
    error_code      text NOT NULL DEFAULT '',
    error           text NOT NULL DEFAULT ''
);
CREATE INDEX messages_due ON messages (integration, next_attempt_at, id) WHERE state = 'pending';
CREATE INDEX messages_alert ON messages (alert_id);
CREATE INDEX messages_finished ON messages (finished_at) WHERE state <> 'pending';

-- What agents recorded.
CREATE TABLE cluster_changes (
    id                 bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    cluster_id         bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    -- That of the agent, which can send the same change again.
    change_id          uuid NOT NULL,
    at                 timestamptz NOT NULL,
    kind               text NOT NULL,
    object_group       text NOT NULL,
    object_kind        text NOT NULL,
    object_namespace   text NOT NULL,
    object_name        text NOT NULL,
    workload_group     text NOT NULL DEFAULT '',
    workload_kind      text NOT NULL DEFAULT '',
    workload_name      text NOT NULL DEFAULT '',
    -- [{"path", "before", "after", "withheld"}]
    fields             jsonb NOT NULL DEFAULT '[]',
    reason             text NOT NULL DEFAULT '',
    message            text NOT NULL DEFAULT '',
    count              integer NOT NULL DEFAULT 1,
    manager            text NOT NULL DEFAULT '',
    revision           text NOT NULL DEFAULT '',
    backfilled         boolean NOT NULL DEFAULT false,
    received_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (cluster_id, change_id)
);
CREATE INDEX cluster_changes_at ON cluster_changes (at DESC, id DESC);
CREATE INDEX cluster_changes_cluster ON cluster_changes (cluster_id, at DESC, id DESC);
-- A workload is in the namespace of its objects.
CREATE INDEX cluster_changes_workload ON cluster_changes (cluster_id, object_namespace, workload_kind, workload_name, at DESC)
    WHERE workload_name <> '';

-- Since when each cluster is recorded.
CREATE TABLE recorders (
    cluster_id      bigint PRIMARY KEY REFERENCES agents (cluster_id) ON DELETE CASCADE,
    -- Null when it is turned off in the agent.
    recording_since timestamptz,
    last_batch_at   timestamptz NOT NULL DEFAULT now()
);

-- When something could have happened that isn't recorded.
CREATE TABLE recorder_gaps (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    from_at    timestamptz NOT NULL,
    -- Null while it goes on.
    to_at      timestamptz,
    reason     text NOT NULL,
    -- The kinds of changes that are missing, or empty for all.
    kinds      text[] NOT NULL DEFAULT '{}',
    dropped    bigint NOT NULL DEFAULT 0,
    CHECK (to_at >= from_at)
);
CREATE INDEX recorder_gaps_cluster ON recorder_gaps (cluster_id, from_at);
