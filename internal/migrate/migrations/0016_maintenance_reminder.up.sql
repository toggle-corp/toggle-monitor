-- 0016: resume reminder and threaded announcements for the maintenance
-- pause (ADR-0020).
--
-- reminded_until is the until value the resume reminder was sent, or
-- skipped, for. The reminder is due while the window is active, now is
-- at least until minus the configured lead time, and reminded_until
-- differs from until. The manager sets it before it posts, so a
-- reminder goes out at most once per until value, across restarts.
--
-- maintenance_announcements holds the Slack message of each channel's
-- "paused" announcement, so the extend, reminder, resume and expiry
-- messages reply in its thread.

ALTER TABLE maintenance_windows ADD COLUMN reminded_until TIMESTAMPTZ;

CREATE TABLE maintenance_announcements (
    window_id        BIGINT NOT NULL REFERENCES maintenance_windows (id) ON DELETE CASCADE,
    channel_slug     TEXT   NOT NULL,
    slack_channel_id TEXT   NOT NULL,
    ts               TEXT   NOT NULL,
    PRIMARY KEY (window_id, channel_slug)
);
