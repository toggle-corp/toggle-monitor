DROP INDEX IF EXISTS am_alerts_unreleased_held;
ALTER TABLE am_alerts
    DROP COLUMN IF EXISTS hold_bypassed_at,
    DROP COLUMN IF EXISTS released_at,
    DROP COLUMN IF EXISTS resolve_held_at,
    DROP COLUMN IF EXISTS held_at;
DROP INDEX IF EXISTS maintenance_windows_started_at_desc;
DROP INDEX IF EXISTS maintenance_windows_one_active;
DROP TABLE IF EXISTS maintenance_windows;
