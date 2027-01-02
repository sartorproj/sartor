-- +goose Up

ALTER TABLE incident_polls
    -- The account whose incidents were read, or empty if that isn't known. With another one,
    -- it starts again.
    ADD COLUMN account text COLLATE "C" NOT NULL DEFAULT '',
    -- How many pages were read since the first one, and a cursor from before. When that one
    -- comes again, the pages have no end.
    ADD COLUMN pages integer NOT NULL DEFAULT 0,
    ADD COLUMN mark text COLLATE "C" NOT NULL DEFAULT '',
    -- What was on these pages, and whether the service has more than it lists.
    ADD COLUMN readable integer NOT NULL DEFAULT 0,
    ADD COLUMN unreadable integer NOT NULL DEFAULT 0,
    ADD COLUMN cut_off boolean NOT NULL DEFAULT false,
    -- What was left out the last time that something was, and when.
    ADD COLUMN missing text NOT NULL DEFAULT '',
    ADD COLUMN missing_at timestamptz;

-- The account that an incident is from, or empty if that isn't known.
ALTER TABLE incidents ADD COLUMN account text COLLATE "C" NOT NULL DEFAULT '';
