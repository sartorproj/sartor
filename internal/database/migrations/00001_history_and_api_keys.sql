-- +goose Up

-- The oldest schema a server must know to work with this database. A migration
-- that removes something raises it, so that an older server refuses to start
-- instead of failing later.
CREATE TABLE schema_requirement (
    only_row        boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    minimum_version bigint NOT NULL
);
INSERT INTO schema_requirement (minimum_version) VALUES (1);

CREATE TABLE clusters (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       text NOT NULL UNIQUE CHECK (name <> ''),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE workloads (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    cluster_id bigint NOT NULL REFERENCES clusters (id) ON DELETE CASCADE,
    namespace  text NOT NULL,
    api_group  text NOT NULL,
    kind       text NOT NULL,
    name       text NOT NULL,
    component  text NOT NULL,
    UNIQUE (cluster_id, namespace, kind, name, api_group, component)
);

-- The recommendation of one UTC day.
CREATE TABLE recommendation_points (
    workload_id         bigint NOT NULL REFERENCES workloads (id) ON DELETE CASCADE,
    day                 date NOT NULL,
    analyzed_at         timestamptz NOT NULL,
    replicas            integer,
    pod_seconds_per_day bigint,
    cpu_request_milli   bigint,
    memory_request_mib  bigint,
    PRIMARY KEY (workload_id, day)
);
CREATE INDEX recommendation_points_day ON recommendation_points (day);

-- Pull requests, with everything that is known about them in record.
CREATE TABLE changes (
    id                  text COLLATE "C" PRIMARY KEY,
    workload_id         bigint NOT NULL REFERENCES workloads (id) ON DELETE CASCADE,
    tailoring_namespace text NOT NULL,
    tailoring_name      text NOT NULL,
    state               text NOT NULL,
    created_at          timestamptz NOT NULL,
    record              jsonb NOT NULL
);
CREATE INDEX changes_created_at ON changes (created_at DESC, id);
CREATE INDEX changes_workload ON changes (workload_id);

-- Work that one server at a time does. attempt grows with every lease, so that
-- a server that was away for longer than its lease can't save old results.
CREATE TABLE jobs (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind         text NOT NULL,
    key          text NOT NULL DEFAULT '',
    run_at       timestamptz NOT NULL DEFAULT now(),
    attempt      bigint NOT NULL DEFAULT 0,
    leased_until timestamptz,
    failures     integer NOT NULL DEFAULT 0,
    UNIQUE (kind, key)
);
CREATE INDEX jobs_run_at ON jobs (run_at);

-- Keys are never deleted: as soon as there is one, every request needs a key,
-- also when all of them have expired or are revoked.
CREATE TABLE api_keys (
    id           text PRIMARY KEY,
    name         text NOT NULL CHECK (name <> ''),
    secret_hash  bytea NOT NULL CHECK (length(secret_hash) = 32),
    role         text NOT NULL CHECK (role IN ('viewer', 'operator', 'admin')),
    clusters     text[] CHECK (cardinality(clusters) > 0),
    created_at   timestamptz NOT NULL DEFAULT now(),
    created_by   jsonb NOT NULL,
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz,
    last_used_at timestamptz
);
