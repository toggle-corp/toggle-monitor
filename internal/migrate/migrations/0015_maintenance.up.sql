-- 0015: global maintenance pause (ADR-0020). maintenance_windows is
-- append-only: the active pause is the one row with ended_at IS NULL,
-- and ended rows stay as history for the admin page and homepage. The
-- partial unique index allows one active pause at most.

CREATE TABLE maintenance_windows (
    id           BIGSERIAL   PRIMARY KEY,
    started_at   TIMESTAMPTZ NOT NULL,
    until        TIMESTAMPTZ NOT NULL,
    ended_at     TIMESTAMPTZ,
    end_kind     TEXT        CHECK (end_kind IN ('expired', 'resumed')),
    reason       TEXT        NOT NULL,
    extend_count INT         NOT NULL DEFAULT 0,
    hold_am      BOOLEAN     NOT NULL DEFAULT FALSE
);

CREATE UNIQUE INDEX maintenance_windows_one_active
    ON maintenance_windows ((TRUE)) WHERE ended_at IS NULL;

CREATE INDEX maintenance_windows_started_at_desc
    ON maintenance_windows (started_at DESC);

-- Alertmanager hold. held_at marks a firing alert stored during a
-- held pause and not posted; resolve_held_at marks a resolve of an
-- already-posted alert whose Slack edit was held. released_at is set
-- once the end-of-pause flush has processed the row. hold_bypassed_at
-- marks a critical alert whose parent posted during a held pause.
ALTER TABLE am_alerts
    ADD COLUMN held_at          TIMESTAMPTZ,
    ADD COLUMN resolve_held_at  TIMESTAMPTZ,
    ADD COLUMN released_at      TIMESTAMPTZ,
    ADD COLUMN hold_bypassed_at TIMESTAMPTZ;

CREATE INDEX am_alerts_unreleased_held
    ON am_alerts (id)
    WHERE released_at IS NULL AND (held_at IS NOT NULL OR resolve_held_at IS NOT NULL);
