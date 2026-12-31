-- +goose Up

-- The last forecast of the cpu load of each workload that has it turned on. It names the
-- workload instead of referring to it, because workloads without a history are removed.
CREATE TABLE forecasts (
    cluster    text COLLATE "C" NOT NULL,
    namespace  text COLLATE "C" NOT NULL,
    kind       text COLLATE "C" NOT NULL,
    name       text COLLATE "C" NOT NULL,
    component  text COLLATE "C" NOT NULL,
    api_group  text COLLATE "C" NOT NULL,
    -- The cluster whose Tailoring it is for, and the job that makes it.
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    job_key    text NOT NULL,
    report     json NOT NULL,
    -- What the report comes from: the load of the last day, the forecast, what was
    -- forecast before, and how long the pods of the last 30 days took to be ready.
    data       json NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster, namespace, kind, name, component, api_group)
);
CREATE INDEX forecasts_job_key ON forecasts (job_key);

-- The checks of the last 90 days, one for each day.
CREATE TABLE forecast_checks (
    cluster    text COLLATE "C" NOT NULL,
    namespace  text COLLATE "C" NOT NULL,
    kind       text COLLATE "C" NOT NULL,
    name       text COLLATE "C" NOT NULL,
    component  text COLLATE "C" NOT NULL,
    api_group  text COLLATE "C" NOT NULL,
    cluster_id bigint NOT NULL REFERENCES agents (cluster_id) ON DELETE CASCADE,
    day        date NOT NULL,
    result     json NOT NULL,
    PRIMARY KEY (cluster, namespace, kind, name, component, api_group, day)
);
CREATE INDEX forecast_checks_day ON forecast_checks (day);
