package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Maintenance window end kinds, the value space of
// maintenance_windows.end_kind.
const (
	MaintenanceEndExpired = "expired"
	MaintenanceEndResumed = "resumed"
)

// ErrMaintenanceActive is returned by StartMaintenanceWindow when a
// window is already active. The partial unique index on
// ended_at IS NULL enforces it.
var ErrMaintenanceActive = errors.New("a maintenance window is already active")

// ErrNoActiveMaintenance is returned by ExtendMaintenanceWindow and
// EndMaintenanceWindow when the given window is not active.
var ErrNoActiveMaintenance = errors.New("maintenance window is not active")

// MaintenanceWindow is one row of maintenance_windows (ADR-0020). The
// active window has a nil EndedAt and an empty EndKind.
type MaintenanceWindow struct {
	ID          int64
	StartedAt   time.Time
	Until       time.Time
	EndedAt     *time.Time
	EndKind     string // "" while active, else MaintenanceEndExpired | MaintenanceEndResumed
	Reason      string
	ExtendCount int
	HoldAM      bool
	// RemindedUntil is the Until value the resume reminder was sent, or
	// skipped, for. Nil when no reminder was claimed.
	RemindedUntil *time.Time
}

const maintenanceWindowColumns = `
	id, started_at, until, ended_at, end_kind, reason, extend_count, hold_am, reminded_until`

// StartMaintenanceWindow inserts a new active window. It returns
// ErrMaintenanceActive when one is already active.
func (r *Repo) StartMaintenanceWindow(ctx context.Context, startedAt, until time.Time, reason string, holdAM bool) (MaintenanceWindow, error) {
	row := r.pool.QueryRow(ctx, `
		INSERT INTO maintenance_windows (started_at, until, reason, hold_am)
		VALUES ($1, $2, $3, $4)
		RETURNING `+maintenanceWindowColumns,
		startedAt, until, reason, holdAM)
	w, err := scanMaintenanceWindow(row)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return MaintenanceWindow{}, ErrMaintenanceActive
		}
		return MaintenanceWindow{}, fmt.Errorf("start maintenance window: %w", err)
	}
	return w, nil
}

// ExtendMaintenanceWindow sets a new end time on the active window id
// and increments its extend_count. skipReminder also sets
// reminded_until to the new end time in the same write, so no resume
// reminder is due for it. It returns ErrNoActiveMaintenance when the
// window has already ended or does not exist.
func (r *Repo) ExtendMaintenanceWindow(ctx context.Context, id int64, until time.Time, skipReminder bool) (MaintenanceWindow, error) {
	row := r.pool.QueryRow(ctx, `
		UPDATE maintenance_windows
		SET until          = $2,
		    extend_count   = extend_count + 1,
		    reminded_until = CASE WHEN $3 THEN $2 ELSE reminded_until END
		WHERE id = $1 AND ended_at IS NULL
		RETURNING `+maintenanceWindowColumns,
		id, until, skipReminder)
	w, err := scanMaintenanceWindow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return MaintenanceWindow{}, ErrNoActiveMaintenance
	}
	if err != nil {
		return MaintenanceWindow{}, fmt.Errorf("extend maintenance window: %w", err)
	}
	return w, nil
}

// EndMaintenanceWindow closes the active window id with the given end
// kind (MaintenanceEndExpired or MaintenanceEndResumed). It returns
// ErrNoActiveMaintenance when the window has already ended or does not
// exist.
func (r *Repo) EndMaintenanceWindow(ctx context.Context, id int64, endedAt time.Time, kind string) (MaintenanceWindow, error) {
	row := r.pool.QueryRow(ctx, `
		UPDATE maintenance_windows
		SET ended_at = $2,
		    end_kind = $3
		WHERE id = $1 AND ended_at IS NULL
		RETURNING `+maintenanceWindowColumns,
		id, endedAt, kind)
	w, err := scanMaintenanceWindow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return MaintenanceWindow{}, ErrNoActiveMaintenance
	}
	if err != nil {
		return MaintenanceWindow{}, fmt.Errorf("end maintenance window: %w", err)
	}
	return w, nil
}

// ClaimMaintenanceReminder sets reminded_until to until on the active
// window id when its end time is still until and no reminder was
// claimed for that end time. It reports whether this call claimed it;
// false means the window ended, its end time moved, or the reminder was
// already claimed.
func (r *Repo) ClaimMaintenanceReminder(ctx context.Context, id int64, until time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE maintenance_windows
		SET reminded_until = $2
		WHERE id = $1
		  AND ended_at IS NULL
		  AND until = $2
		  AND reminded_until IS DISTINCT FROM $2`,
		id, until)
	if err != nil {
		return false, fmt.Errorf("claim maintenance reminder: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// MaintenanceAnnouncement is one row of maintenance_announcements: the
// Slack message of a channel's "paused" announcement for a window.
type MaintenanceAnnouncement struct {
	WindowID       int64
	ChannelSlug    string
	SlackChannelID string
	TS             string
}

// RecordMaintenanceAnnouncement stores the "paused" announcement a
// channel slug received for a window, replacing an earlier one for the
// same pair.
func (r *Repo) RecordMaintenanceAnnouncement(ctx context.Context, a MaintenanceAnnouncement) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO maintenance_announcements (window_id, channel_slug, slack_channel_id, ts)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (window_id, channel_slug)
		DO UPDATE SET slack_channel_id = EXCLUDED.slack_channel_id, ts = EXCLUDED.ts`,
		a.WindowID, a.ChannelSlug, a.SlackChannelID, a.TS)
	if err != nil {
		return fmt.Errorf("record maintenance announcement: %w", err)
	}
	return nil
}

// MaintenanceAnnouncements returns the "paused" announcements stored
// for a window, ordered by channel slug.
func (r *Repo) MaintenanceAnnouncements(ctx context.Context, windowID int64) ([]MaintenanceAnnouncement, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT window_id, channel_slug, slack_channel_id, ts
		FROM maintenance_announcements
		WHERE window_id = $1
		ORDER BY channel_slug`, windowID)
	if err != nil {
		return nil, fmt.Errorf("list maintenance announcements: %w", err)
	}
	defer rows.Close()
	var out []MaintenanceAnnouncement
	for rows.Next() {
		var a MaintenanceAnnouncement
		if err := rows.Scan(&a.WindowID, &a.ChannelSlug, &a.SlackChannelID, &a.TS); err != nil {
			return nil, fmt.Errorf("scan maintenance announcement: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ActiveMaintenanceWindow returns the window with ended_at IS NULL and
// true, or false when none is active. The window may be past its
// until; closing it is the caller's job.
func (r *Repo) ActiveMaintenanceWindow(ctx context.Context) (MaintenanceWindow, bool, error) {
	row := r.pool.QueryRow(ctx, `SELECT `+maintenanceWindowColumns+`
		FROM maintenance_windows
		WHERE ended_at IS NULL`)
	w, err := scanMaintenanceWindow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return MaintenanceWindow{}, false, nil
	}
	if err != nil {
		return MaintenanceWindow{}, false, fmt.Errorf("active maintenance window: %w", err)
	}
	return w, true, nil
}

// RecentMaintenanceWindows returns up to limit windows, newest first,
// the active one included.
func (r *Repo) RecentMaintenanceWindows(ctx context.Context, limit int) ([]MaintenanceWindow, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `SELECT `+maintenanceWindowColumns+`
		FROM maintenance_windows
		ORDER BY started_at DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list maintenance windows: %w", err)
	}
	defer rows.Close()
	var out []MaintenanceWindow
	for rows.Next() {
		w, err := scanMaintenanceWindow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan maintenance window: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func scanMaintenanceWindow(row rowScanner) (MaintenanceWindow, error) {
	var w MaintenanceWindow
	var endKind *string
	if err := row.Scan(&w.ID, &w.StartedAt, &w.Until, &w.EndedAt, &endKind,
		&w.Reason, &w.ExtendCount, &w.HoldAM, &w.RemindedUntil); err != nil {
		return MaintenanceWindow{}, err
	}
	if endKind != nil {
		w.EndKind = *endKind
	}
	return w, nil
}
