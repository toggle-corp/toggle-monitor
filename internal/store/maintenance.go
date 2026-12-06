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
}

const maintenanceWindowColumns = `
	id, started_at, until, ended_at, end_kind, reason, extend_count, hold_am`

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
// and increments its extend_count. It returns ErrNoActiveMaintenance
// when the window has already ended or does not exist.
func (r *Repo) ExtendMaintenanceWindow(ctx context.Context, id int64, until time.Time) (MaintenanceWindow, error) {
	row := r.pool.QueryRow(ctx, `
		UPDATE maintenance_windows
		SET until        = $2,
		    extend_count = extend_count + 1
		WHERE id = $1 AND ended_at IS NULL
		RETURNING `+maintenanceWindowColumns,
		id, until)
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
		&w.Reason, &w.ExtendCount, &w.HoldAM); err != nil {
		return MaintenanceWindow{}, err
	}
	if endKind != nil {
		w.EndKind = *endKind
	}
	return w, nil
}
