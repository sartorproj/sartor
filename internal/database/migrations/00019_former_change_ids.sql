-- +goose Up

-- Finds the change that an id leads to since its values went into an open pull request. Nobody can
-- write changes while this waits for a writer, so it gives up soon and the server tries again.
SET LOCAL lock_timeout = '5s';
CREATE INDEX changes_former_ids ON changes USING gin ((record->'formerIds')) WHERE record ? 'formerIds';
