// Package maintenance owns the global maintenance pause (ADR-0020).
//
// A pause is an overlay: while one is active no uptime probe runs and
// nothing about uptime is recorded or sent, but monitor status and
// incidents are never written. Manager keeps the active window in an
// atomic cache so hot paths (scheduler tick, coalesce evaluator,
// Alertmanager handler) read it without a query, persists every change
// to maintenance_windows, ends a window whose Until has passed, and
// tells subscribers about each change.
//
// With a resume reminder lead time set, Manager also tells subscribers
// once the active window is that close to its Until (EventReminder).
// The reminder is armed only when the lead time fits inside the window
// as it stood when its Until was set: Until-before after StartedAt for
// a new window, and after the moment of the extend for an extended one.
// An extend after the reminder went out arms a new one for the new
// Until. The claim (maintenance_windows.reminded_until) is written
// before the event is queued, so a reminder is delivered at most once
// per Until value, across restarts; a crash between the claim and the
// post loses that reminder rather than sending it twice. A process
// started after the due time but before Until sends it late, once.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// MaxDuration caps a pause, and the end time an extend may set, at 72h
// from now. No pause is indefinite.
const MaxDuration = 72 * time.Hour

// MaxReasonLength caps a pause reason, in runes after trimming, so the
// announcement and the banner stay within Slack's block limits.
const MaxReasonLength = 500

// DefaultTickInterval is how often Run checks the active window for
// expiry.
const DefaultTickInterval = 5 * time.Second

// DefaultEventTimeout bounds the subscriber chain for one event.
const DefaultEventTimeout = 2 * time.Minute

// Errors returned by Manager's mutating methods. The web layer maps
// them to user-facing messages.
var (
	ErrInvalidDuration = fmt.Errorf("maintenance: duration must be greater than 0 and at most %s", MaxDuration)
	ErrReasonRequired  = errors.New("maintenance: a reason is required")
	ErrReasonTooLong   = fmt.Errorf("maintenance: the reason must be at most %d characters", MaxReasonLength)
	ErrAlreadyPaused   = errors.New("maintenance: a pause is already active")
	ErrNotPaused       = errors.New("maintenance: no pause is active")
	ErrWindowChanged   = errors.New("maintenance: the pause changed since it was read")
	ErrAtCap           = fmt.Errorf("maintenance: the pause already ends %s from now", MaxDuration)
)

// EndKind records how a window ended.
type EndKind string

const (
	EndExpired EndKind = store.MaintenanceEndExpired
	EndResumed EndKind = store.MaintenanceEndResumed
)

// Window is one maintenance pause. The active window has a nil EndedAt
// and an empty EndKind.
type Window struct {
	ID          int64
	StartedAt   time.Time
	Until       time.Time
	EndedAt     *time.Time
	EndKind     EndKind
	Reason      string
	ExtendCount int
	HoldAM      bool
	// RemindedUntil is the Until value the resume reminder was sent, or
	// skipped, for. Nil when none was.
	RemindedUntil *time.Time
}

// EventKind names a change to the pause.
type EventKind string

const (
	EventStarted  EventKind = "started"
	EventExtended EventKind = "extended"
	EventResumed  EventKind = "resumed"
	EventExpired  EventKind = "expired"
	// EventReminder tells subscribers the active window ends within the
	// resume reminder lead time. It is not a change to the window.
	EventReminder EventKind = "reminder"
)

// Ended reports whether the event closes the window.
func (k EventKind) Ended() bool { return k == EventResumed || k == EventExpired }

// Event is what subscribers receive after a change is written to the
// database. Window is the window as written: for an end event it
// carries EndedAt and EndKind.
type Event struct {
	Kind   EventKind
	Window Window
	// Summaries holds the non-empty strings returned by the subscribers
	// that ran before this one for the same event, in order. The
	// announcement subscriber appends them to its message.
	Summaries []string
}

// Subscriber reacts to a pause change. Subscribers run on the
// manager's event worker, one event at a time in the order the changes
// happened, and in Subscribe order within an event. By the time a
// subscriber runs, the change is in the database and in the cache, so
// Paused and HoldAM already answer for it, and later changes may have
// followed. A non-empty summary is passed to later subscribers in
// Event.Summaries. An error or a panic is logged and does not stop
// later subscribers or fail the change. The context is cancelled after
// the event timeout, shared by the whole chain. Subscribers must not
// call Manager's mutating methods or WaitIdle.
type Subscriber func(ctx context.Context, ev Event) (summary string, err error)

// Store is the persistence seam. *store.Repo satisfies it.
type Store interface {
	StartMaintenanceWindow(ctx context.Context, startedAt, until time.Time, reason string, holdAM bool) (store.MaintenanceWindow, error)
	ExtendMaintenanceWindow(ctx context.Context, id int64, until time.Time, skipReminder bool) (store.MaintenanceWindow, error)
	EndMaintenanceWindow(ctx context.Context, id int64, endedAt time.Time, kind string) (store.MaintenanceWindow, error)
	ActiveMaintenanceWindow(ctx context.Context) (store.MaintenanceWindow, bool, error)
	RecentMaintenanceWindows(ctx context.Context, limit int) ([]store.MaintenanceWindow, error)
	ClaimMaintenanceReminder(ctx context.Context, id int64, until time.Time) (bool, error)
}

// Option configures a Manager.
type Option func(*Manager)

// WithNow overrides the clock. Defaults to time.Now.
func WithNow(f func() time.Time) Option { return func(m *Manager) { m.now = f } }

// WithLogger sets the logger. Defaults to slog.Default().
func WithLogger(l *slog.Logger) Option { return func(m *Manager) { m.log = l } }

// WithTickInterval sets how often Run checks for expiry. Defaults to
// DefaultTickInterval.
func WithTickInterval(d time.Duration) Option { return func(m *Manager) { m.tick = d } }

// WithEventTimeout bounds the subscriber chain for one event. Defaults
// to DefaultEventTimeout.
func WithEventTimeout(d time.Duration) Option { return func(m *Manager) { m.eventTimeout = d } }

// WithResumeReminder sets how long before a window's Until the
// EventReminder is due. Zero, the default, disables the reminder.
func WithResumeReminder(before time.Duration) Option {
	return func(m *Manager) { m.remindBefore = before }
}

// Manager owns the active maintenance window.
type Manager struct {
	store        Store
	now          func() time.Time
	log          *slog.Logger
	tick         time.Duration
	eventTimeout time.Duration
	remindBefore time.Duration

	// mu serializes writes to the window and the enqueueing of their
	// events, so the worker delivers events in the order the changes
	// happened.
	mu       sync.Mutex
	cur      atomic.Pointer[Window] // nil when no window is active
	latest   atomic.Pointer[Window] // newest window, active or ended; nil when none exists
	restored atomic.Pointer[Window] // window Load found active; nil when none

	subsMu sync.Mutex
	subs   []Subscriber

	// The event queue. Load and the mutating methods append under mu;
	// the worker started by Run delivers. busy is true while the worker
	// runs an event's subscribers. idle is closed, and reset, when the
	// worker finds the queue empty with no event in flight.
	qMu   sync.Mutex
	queue []Event
	busy  bool
	idle  chan struct{}
	wake  chan struct{}

	workerOnce    sync.Once
	workerStarted atomic.Bool
	// stop cancels the subscribers' base context: Shutdown calls it
	// when the queue does not drain in time.
	base context.Context
	stop context.CancelFunc
}

// New builds a Manager over st. Call Subscribe for every subscriber,
// then Load, before serving, and Run to deliver events.
func New(st Store, opts ...Option) *Manager {
	base, stop := context.WithCancel(context.Background())
	m := &Manager{
		store:        st,
		now:          time.Now,
		log:          slog.Default(),
		tick:         DefaultTickInterval,
		eventTimeout: DefaultEventTimeout,
		wake:         make(chan struct{}, 1),
		base:         base,
		stop:         stop,
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Subscribe appends a subscriber. Subscribers registered before Load
// see the Expired event for a window that ended while the process was
// down.
func (m *Manager) Subscribe(s Subscriber) {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	m.subs = append(m.subs, s)
}

// Load reads the active window and the newest window into the cache. A
// window whose Until has already passed is ended as expired; its event
// is queued and delivered once Run starts.
func (m *Manager) Load(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok, err := m.store.ActiveMaintenanceWindow(ctx)
	if err != nil {
		return err
	}
	if !ok {
		m.cur.Store(nil)
		m.restored.Store(nil)
		rows, err := m.store.RecentMaintenanceWindows(ctx, 1)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			w := fromRow(rows[0])
			m.latest.Store(&w)
		}
		return nil
	}
	w := fromRow(row)
	m.cur.Store(&w)
	m.latest.Store(&w)
	m.restored.Store(&w)
	return m.expireOverdueLocked(ctx, m.now())
}

// Run delivers events to subscribers on a single worker goroutine, ends
// the active window once its Until passes and queues the resume
// reminder once it is due, checking every tick interval, until ctx is
// cancelled. The worker keeps delivering events
// queued before the cancellation until the queue is empty or Shutdown
// gives up.
func (m *Manager) Run(ctx context.Context) {
	m.workerOnce.Do(func() {
		m.workerStarted.Store(true)
		go m.work(ctx)
	})
	t := time.NewTicker(m.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.mu.Lock()
			now := m.now()
			err := m.expireOverdueLocked(ctx, now)
			if err != nil && ctx.Err() == nil {
				m.log.Error("maintenance: expire window", "error", err)
			}
			if err == nil {
				err = m.remindDueLocked(ctx, now)
				if err != nil && ctx.Err() == nil {
					m.log.Error("maintenance: resume reminder", "error", err)
				}
			}
			m.mu.Unlock()
		}
	}
}

// WaitIdle blocks until every event queued by a change that has
// returned has been delivered, or ctx is done. It returns ctx's error
// in the latter case. Before Run starts the worker, a non-empty queue
// never drains.
func (m *Manager) WaitIdle(ctx context.Context) error {
	// A change in progress enqueues its event before it releases mu.
	m.mu.Lock()
	m.mu.Unlock() //nolint:staticcheck // empty critical section orders WaitIdle after any change in progress
	for {
		m.qMu.Lock()
		if len(m.queue) == 0 && !m.busy {
			m.qMu.Unlock()
			return nil
		}
		if m.idle == nil {
			m.idle = make(chan struct{})
		}
		idle := m.idle
		m.qMu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Shutdown waits for queued events to be delivered until ctx is done,
// then cancels the subscriber in flight and drops the rest, logging
// what was lost. Call it after Run's context is cancelled and before
// the resources subscribers use (database pool, Slack client) close.
func (m *Manager) Shutdown(ctx context.Context) {
	if !m.workerStarted.Load() {
		m.logUndelivered("event worker never started")
		m.stop()
		return
	}
	if err := m.WaitIdle(ctx); err != nil {
		m.logUndelivered("shutdown deadline reached")
	}
	m.stop()
}

// logUndelivered logs the events left in the queue, and whether one was
// in flight, when delivery stops.
func (m *Manager) logUndelivered(why string) {
	m.qMu.Lock()
	queued, busy := len(m.queue), m.busy
	kinds := make([]string, len(m.queue))
	for i, ev := range m.queue {
		kinds[i] = string(ev.Kind)
	}
	m.qMu.Unlock()
	if queued == 0 && !busy {
		return
	}
	m.log.Error("maintenance: events not delivered",
		"reason", why, "queued", queued, "queued_kinds", kinds, "in_flight", busy)
}

// Active returns the cached active window. The window may be past its
// Until for up to one tick interval; Paused is the check hot paths use.
func (m *Manager) Active() (Window, bool) {
	w := m.cur.Load()
	if w == nil {
		return Window{}, false
	}
	return *w, true
}

// Latest returns the newest window, active or ended, as of Load and
// every change since.
func (m *Manager) Latest() (Window, bool) {
	w := m.latest.Load()
	if w == nil {
		return Window{}, false
	}
	return *w, true
}

// LastPauseStart returns when the newest window started, or the zero
// time when none exists. It is updated with the cache, before any
// subscriber runs, so a reader that sees no pause now can still tell
// that one started, and maybe ended, since a given moment.
func (m *Manager) LastPauseStart() time.Time {
	w := m.latest.Load()
	if w == nil {
		return time.Time{}
	}
	return w.StartedAt
}

// LastPauseSpan returns when the newest window started and when it
// ended: its EndedAt, or its Until while it has not been closed. Both
// are zero when no window exists. Both come from one read of the cache,
// so they always describe the same window.
func (m *Manager) LastPauseSpan() (start, end time.Time) {
	w := m.latest.Load()
	if w == nil {
		return time.Time{}, time.Time{}
	}
	if w.EndedAt != nil {
		return w.StartedAt, *w.EndedAt
	}
	return w.StartedAt, w.Until
}

// Restored returns the window Load found active: the previous process
// exited inside it. Its EndedAt is set when Load ended it as expired.
func (m *Manager) Restored() (Window, bool) {
	w := m.restored.Load()
	if w == nil {
		return Window{}, false
	}
	return *w, true
}

// Paused reports whether a window is active and now is before its
// Until.
func (m *Manager) Paused(now time.Time) bool {
	w := m.cur.Load()
	return w != nil && now.Before(w.Until)
}

// HoldAM reports whether Paused(now) holds and the window was started
// with the Alertmanager hold.
func (m *Manager) HoldAM(now time.Time) bool {
	w := m.cur.Load()
	return w != nil && w.HoldAM && now.Before(w.Until)
}

// Pause starts a window of length d. d must be in (0, MaxDuration] and
// reason non-empty and at most MaxReasonLength runes after trimming. It
// returns ErrAlreadyPaused while a window is active.
func (m *Manager) Pause(ctx context.Context, d time.Duration, reason string, holdAM bool) (Window, error) {
	if err := validDuration(d); err != nil {
		return Window{}, err
	}
	reason, err := validReason(reason)
	if err != nil {
		return Window{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if err := m.expireOverdueLocked(ctx, now); err != nil {
		return Window{}, err
	}
	if m.cur.Load() != nil {
		return Window{}, ErrAlreadyPaused
	}
	row, err := m.store.StartMaintenanceWindow(ctx, now, now.Add(d), reason, holdAM)
	if errors.Is(err, store.ErrMaintenanceActive) {
		return Window{}, ErrAlreadyPaused
	}
	if err != nil {
		return Window{}, err
	}
	w := fromRow(row)
	m.cur.Store(&w)
	m.latest.Store(&w)
	m.log.Info("maintenance: pause started",
		"id", w.ID, "until", w.Until, "reason", w.Reason, "hold_am", w.HoldAM)
	m.enqueueLocked(Event{Kind: EventStarted, Window: w})
	return w, nil
}

// Extend moves the active window's Until d later, capped at
// MaxDuration from now. When the new Until leaves no more than the
// resume reminder lead time from now, the reminder for it is skipped.
// id names the window the caller read; it returns
// ErrNotPaused when no window is active, ErrWindowChanged when the
// active window is another one, and ErrAtCap when the window already
// ends at the cap.
func (m *Manager) Extend(ctx context.Context, id int64, d time.Duration) (Window, error) {
	if err := validDuration(d); err != nil {
		return Window{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if err := m.expireOverdueLocked(ctx, now); err != nil {
		return Window{}, err
	}
	cur := m.cur.Load()
	if cur == nil {
		return Window{}, ErrNotPaused
	}
	if cur.ID != id {
		return Window{}, ErrWindowChanged
	}
	until := cur.Until.Add(d)
	if limit := now.Add(MaxDuration); until.After(limit) {
		until = limit
	}
	if !until.After(cur.Until) {
		return Window{}, ErrAtCap
	}
	skipReminder := m.remindBefore > 0 && !until.Add(-m.remindBefore).After(now)
	row, err := m.store.ExtendMaintenanceWindow(ctx, cur.ID, until, skipReminder)
	if errors.Is(err, store.ErrNoActiveMaintenance) {
		m.cur.Store(nil)
		return Window{}, ErrNotPaused
	}
	if err != nil {
		return Window{}, err
	}
	w := fromRow(row)
	m.cur.Store(&w)
	m.latest.Store(&w)
	m.log.Info("maintenance: pause extended",
		"id", w.ID, "until", w.Until, "extend_count", w.ExtendCount)
	m.enqueueLocked(Event{Kind: EventExtended, Window: w})
	return w, nil
}

// Resume ends the active window now. id names the window the caller
// read; it returns ErrNotPaused when no window is active and
// ErrWindowChanged when the active window is another one.
func (m *Manager) Resume(ctx context.Context, id int64) (Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if err := m.expireOverdueLocked(ctx, now); err != nil {
		return Window{}, err
	}
	cur := m.cur.Load()
	if cur == nil {
		return Window{}, ErrNotPaused
	}
	if cur.ID != id {
		return Window{}, ErrWindowChanged
	}
	row, err := m.store.EndMaintenanceWindow(ctx, cur.ID, now, string(EndResumed))
	if errors.Is(err, store.ErrNoActiveMaintenance) {
		m.cur.Store(nil)
		return Window{}, ErrNotPaused
	}
	if err != nil {
		return Window{}, err
	}
	w := fromRow(row)
	m.cur.Store(nil)
	m.latest.Store(&w)
	m.log.Info("maintenance: pause resumed", "id", w.ID)
	m.enqueueLocked(Event{Kind: EventResumed, Window: w})
	return w, nil
}

// Recent returns up to n windows, newest first, the active one
// included.
func (m *Manager) Recent(ctx context.Context, n int) ([]Window, error) {
	rows, err := m.store.RecentMaintenanceWindows(ctx, n)
	if err != nil {
		return nil, err
	}
	out := make([]Window, len(rows))
	for i, r := range rows {
		out[i] = fromRow(r)
	}
	return out, nil
}

// expireOverdueLocked ends the cached window as expired when now has
// reached its Until. EndedAt is the window's Until, the moment the
// overlay stopped applying, even when the process closes it later.
// Callers hold m.mu.
func (m *Manager) expireOverdueLocked(ctx context.Context, now time.Time) error {
	cur := m.cur.Load()
	if cur == nil || now.Before(cur.Until) {
		return nil
	}
	row, err := m.store.EndMaintenanceWindow(ctx, cur.ID, cur.Until, string(EndExpired))
	if errors.Is(err, store.ErrNoActiveMaintenance) {
		m.cur.Store(nil)
		return nil
	}
	if err != nil {
		return err
	}
	w := fromRow(row)
	m.cur.Store(nil)
	m.latest.Store(&w)
	if r := m.restored.Load(); r != nil && r.ID == w.ID {
		m.restored.Store(&w)
	}
	m.log.Info("maintenance: pause expired", "id", w.ID, "until", w.Until)
	m.enqueueLocked(Event{Kind: EventExpired, Window: w})
	return nil
}

// remindDueLocked claims and queues the resume reminder for the active
// window when it is due: now is in [Until-before, Until), the lead time
// fits after StartedAt, and no reminder was sent or skipped for this
// Until. The claim is written before the event is queued. Callers hold
// m.mu.
func (m *Manager) remindDueLocked(ctx context.Context, now time.Time) error {
	if m.remindBefore <= 0 {
		return nil
	}
	cur := m.cur.Load()
	if cur == nil || !now.Before(cur.Until) {
		return nil
	}
	due := cur.Until.Add(-m.remindBefore)
	if now.Before(due) || !due.After(cur.StartedAt) {
		return nil
	}
	if cur.RemindedUntil != nil && cur.RemindedUntil.Equal(cur.Until) {
		return nil
	}
	claimed, err := m.store.ClaimMaintenanceReminder(ctx, cur.ID, cur.Until)
	if err != nil {
		return err
	}
	// Mark the cache either way: an unclaimed reminder was claimed
	// before, or the row changed under the cache, and asking again every
	// tick would not change that.
	w := *cur
	until := cur.Until
	w.RemindedUntil = &until
	m.cur.Store(&w)
	if l := m.latest.Load(); l != nil && l.ID == w.ID {
		m.latest.Store(&w)
	}
	if !claimed {
		return nil
	}
	m.log.Info("maintenance: resume reminder due", "id", w.ID, "until", w.Until)
	m.enqueueLocked(Event{Kind: EventReminder, Window: w})
	return nil
}

// enqueueLocked appends ev to the event queue and wakes the worker.
// Callers hold m.mu, which fixes the delivery order.
func (m *Manager) enqueueLocked(ev Event) {
	m.qMu.Lock()
	m.queue = append(m.queue, ev)
	m.qMu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// work is the event worker. It delivers queued events in order until
// runCtx is done and the queue is empty, or Shutdown stops it.
func (m *Manager) work(runCtx context.Context) {
	for {
		m.qMu.Lock()
		if m.base.Err() != nil {
			// Shutdown gave up: drop what is left.
			m.queue = nil
			m.busy = false
			if m.idle != nil {
				close(m.idle)
				m.idle = nil
			}
			m.qMu.Unlock()
			return
		}
		if len(m.queue) == 0 {
			m.busy = false
			if m.idle != nil {
				close(m.idle)
				m.idle = nil
			}
			m.qMu.Unlock()
			if runCtx.Err() != nil {
				return
			}
			select {
			case <-m.wake:
			case <-runCtx.Done():
			case <-m.base.Done():
			}
			continue
		}
		ev := m.queue[0]
		m.queue[0] = Event{}
		m.queue = m.queue[1:]
		m.busy = true
		m.qMu.Unlock()
		m.deliver(ev)
	}
}

// deliver runs every subscriber for ev, in order, under one context
// bounded by the event timeout. The context does not derive from the
// request or loop that made the change, so a client hanging up
// mid-resume does not cut the end-of-pause flush short.
func (m *Manager) deliver(ev Event) {
	m.subsMu.Lock()
	subs := append([]Subscriber(nil), m.subs...)
	m.subsMu.Unlock()

	ctx, cancel := context.WithTimeout(m.base, m.eventTimeout)
	defer cancel()
	var summaries []string
	for i, s := range subs {
		ev.Summaries = append([]string(nil), summaries...)
		summary, err := m.call(ctx, s, ev)
		if err != nil {
			m.log.Error("maintenance: subscriber failed",
				"event", string(ev.Kind), "window_id", ev.Window.ID, "subscriber", i, "error", err)
		}
		if summary != "" {
			summaries = append(summaries, summary)
		}
	}
}

// call runs one subscriber, turning a panic into an error so the
// worker survives it.
func (m *Manager) call(ctx context.Context, s Subscriber, ev Event) (summary string, err error) {
	defer func() {
		if r := recover(); r != nil {
			summary, err = "", fmt.Errorf("panic: %v", r)
		}
	}()
	return s(ctx, ev)
}

func validDuration(d time.Duration) error {
	if d <= 0 || d > MaxDuration {
		return ErrInvalidDuration
	}
	return nil
}

// validReason trims reason and checks it is non-empty and at most
// MaxReasonLength runes.
func validReason(reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "", ErrReasonRequired
	}
	if utf8.RuneCountInString(reason) > MaxReasonLength {
		return "", ErrReasonTooLong
	}
	return reason, nil
}

func fromRow(r store.MaintenanceWindow) Window {
	return Window{
		ID:            r.ID,
		StartedAt:     r.StartedAt,
		Until:         r.Until,
		EndedAt:       r.EndedAt,
		EndKind:       EndKind(r.EndKind),
		Reason:        r.Reason,
		ExtendCount:   r.ExtendCount,
		HoldAM:        r.HoldAM,
		RemindedUntil: r.RemindedUntil,
	}
}
