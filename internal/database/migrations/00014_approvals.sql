-- +goose Up

-- Requests for an approval, and what became of them. The last one of a change counts. A change
-- can be a row of change_proposals, withdrawn_changes or changes.
CREATE TABLE approvals (
    id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    change_id         text COLLATE "C" NOT NULL,
    workload_id       bigint NOT NULL REFERENCES workloads (id) ON DELETE CASCADE,
    -- Stands for everything in content that somebody approves.
    digest            text NOT NULL,
    content           jsonb NOT NULL,
    requesters        jsonb NOT NULL,
    -- Somebody asked for it with a key, and nobody knows who that was.
    requester_unknown boolean NOT NULL,
    allow_self        boolean NOT NULL,
    -- How long an approval can be used.
    valid_for         interval NOT NULL,
    state             text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'approved', 'used', 'rejected', 'expired', 'ended')),
    requested_at      timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    decided_by        jsonb,
    -- The person who approved, whose rights are checked again.
    decided_by_id     text COLLATE "C",
    decided_at        timestamptz,
    comment           text NOT NULL DEFAULT '',
    ended_at          timestamptz,
    message           text NOT NULL DEFAULT '',
    -- When a server tries again to write what was approved.
    try_at            timestamptz NOT NULL DEFAULT now(),
    CHECK (state NOT IN ('approved', 'used', 'rejected') OR decided_at IS NOT NULL),
    CHECK (state NOT IN ('approved', 'used') OR decided_by_id IS NOT NULL)
);
CREATE UNIQUE INDEX approvals_open ON approvals (change_id) WHERE state IN ('pending', 'approved');
CREATE INDEX approvals_change ON approvals (change_id, id DESC);
CREATE INDEX approvals_rejected ON approvals (workload_id, decided_at DESC) WHERE state = 'rejected';
CREATE INDEX approvals_workload ON approvals (workload_id);

-- Who edited policies and overrides that were replaced or deleted lately. They can't approve
-- what comes of it.
CREATE TABLE former_rules (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Empty for an override.
    policy      text COLLATE "C" NOT NULL,
    -- What a policy selected.
    scope       jsonb,
    -- What an override was for.
    workload    jsonb,
    edited_at   timestamptz NOT NULL,
    edited_by   jsonb NOT NULL,
    replaced_at timestamptz NOT NULL DEFAULT now(),
    replaced_by jsonb NOT NULL,
    deleted     boolean NOT NULL,
    CHECK ((scope IS NULL) <> (workload IS NULL))
);
CREATE INDEX former_rules_replaced_at ON former_rules (replaced_at);

ALTER TABLE sign_in
    -- Approvals that were given before this and weren't used don't count.
    ADD COLUMN approvals_ended_at timestamptz;

ALTER TABLE change_proposals
    -- Nothing was written yet, because somebody has to approve it first.
    ADD COLUMN held boolean NOT NULL DEFAULT false;

ALTER TABLE withdrawn_changes
    ADD COLUMN held boolean NOT NULL DEFAULT false,
    ADD COLUMN rejected boolean NOT NULL DEFAULT false;
