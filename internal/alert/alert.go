// Package alert holds the monitor state machine: given the previous
// status and a check result, it emits transitions and alert events.
package alert

import "time"

// Status is the persistent classification of a monitor. Only up and
// down are exercised in Issue 2; the additional statuses
// (temporary-paused, kube-paused, kube-invalid, ssl-expiring,
// ssl-skipped) land with later issues.
type Status string

const (
	StatusUp              Status = "up"
	StatusDown            Status = "down"
	StatusTemporaryPaused Status = "temporary-paused"
)

// HoldsChildren reports whether a monitor in this status pauses the
// monitors that dependsOn it. A down parent holds them, and so does a
// temporary-paused one: it is paused behind a parent of its own, so
// everything behind it is just as unreachable. temporary-paused is
// only ever set by dependsOn gating.
func (s Status) HoldsChildren() bool {
	return s == StatusDown || s == StatusTemporaryPaused
}

// Outcome is the result of a single check tick (after in-cycle retries
// have been collapsed by the scheduler).
type Outcome string

const (
	OutcomeOK   Outcome = "ok"
	OutcomeFail Outcome = "fail"
)

// Check is the input to the state machine: the result of a single tick.
// ReminderInterval is the monitor-config-derived cadence at which a
// reminder event should be emitted while the monitor is down.
type Check struct {
	Outcome          Outcome
	At               time.Time
	StatusCode       int    // 0 if not applicable (e.g., transport error / timeout)
	Error            string // human-readable summary; empty when OutcomeOK
	ReminderInterval time.Duration
}

// State carries everything the SM needs to know about a monitor between
// ticks. OpenedAt is the moment the current `down` incident began (zero
// when StatusUp). LastReminderAt is the time of the most recent
// reminder event emitted for this incident (initialized to OpenedAt
// on Open so the first reminder fires one ReminderInterval later).
type State struct {
	Status         Status
	OpenedAt       time.Time
	LastReminderAt time.Time
}

// SkipSpan returns the state with its reminder clock moved forward by
// the part of [from, to) that falls after the clock, so time inside
// that span does not count toward the next reminder. The clock is
// LastReminderAt, or OpenedAt when LastReminderAt is unset. A state
// that is not down, has no clock, or whose clock sits at or after to
// comes back unchanged.
func (s State) SkipSpan(from, to time.Time) State {
	if s.Status != StatusDown {
		return s
	}
	clock := s.LastReminderAt
	if clock.IsZero() {
		clock = s.OpenedAt
	}
	if clock.IsZero() {
		return s
	}
	if from.Before(clock) {
		from = clock
	}
	if !to.After(from) {
		return s
	}
	s.LastReminderAt = clock.Add(to.Sub(from))
	return s
}

// EventType classifies an alert event for persistence.
type EventType string

const (
	EventOpen     EventType = "open"     // transition up → down
	EventResolve  EventType = "resolve"  // transition down → up
	EventReminder EventType = "reminder" // periodic while still down
)

// Event is appended to alert_events on every state-changing tick.
type Event struct {
	Type       EventType
	At         time.Time
	StatusCode int
	Error      string
	// Downtime is the duration of the just-resolved incident. Set only
	// when Type == EventResolve.
	Downtime time.Duration
}

// Apply computes the next state from the previous state and the latest
// check. The returned *Event is non-nil only when a state-changing
// transition occurred (open or resolve).
func Apply(prev State, c Check) (State, *Event) {
	switch {
	case prev.Status == StatusUp && c.Outcome == OutcomeFail:
		return State{
				Status:         StatusDown,
				OpenedAt:       c.At,
				LastReminderAt: c.At, // first reminder fires one interval later
			}, &Event{
				Type:       EventOpen,
				At:         c.At,
				StatusCode: c.StatusCode,
				Error:      c.Error,
			}
	case prev.Status == StatusDown && c.Outcome == OutcomeOK:
		return State{Status: StatusUp}, &Event{
			Type:     EventResolve,
			At:       c.At,
			Downtime: c.At.Sub(prev.OpenedAt),
		}
	case prev.Status == StatusDown && c.Outcome == OutcomeFail:
		if c.ReminderInterval > 0 && c.At.Sub(prev.LastReminderAt) >= c.ReminderInterval {
			next := prev
			next.LastReminderAt = c.At
			return next, &Event{
				Type:       EventReminder,
				At:         c.At,
				StatusCode: c.StatusCode,
				Error:      c.Error,
			}
		}
	}
	return prev, nil
}
