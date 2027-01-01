-- +goose Up

-- How far the incidents of a service were read, for receivers that are asked instead of waiting for
-- deliveries.
CREATE TABLE incident_polls (
    receiver   text COLLATE "C" PRIMARY KEY,
    -- All that changed before is read.
    since      timestamptz NOT NULL,
    -- Whether that was ever so. Otherwise since is only where the first time begins.
    complete   boolean NOT NULL DEFAULT false,
    -- The next page, as the service calls it, or empty before the first one.
    cursor     text NOT NULL DEFAULT '',
    -- What since is after the last page. NULL before the first one.
    next_since timestamptz,
    -- In a row.
    failures   integer NOT NULL DEFAULT 0
);

ALTER TABLE integration_checks
    -- When the incidents were last read to the end.
    ADD COLUMN last_poll_at timestamptz,
    -- Why they can't be read. Empty while that works.
    ADD COLUMN poll_error_code text NOT NULL DEFAULT '',
    ADD COLUMN poll_message text NOT NULL DEFAULT '';
