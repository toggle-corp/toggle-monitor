package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
)

// announceTimeout bounds each maintenance announcement post, so a dead
// Slack does not spend the event's whole subscriber budget (the
// manager's event timeout) on one channel.
const announceTimeout = 10 * time.Second

// pendingDropper is the subset of *coalesce.Manager the Started
// subscriber needs.
type pendingDropper interface {
	DropUnannounced(ctx context.Context) int
}

// pauseGate is the subset of *maintenance.Manager the Started
// subscriber needs.
type pauseGate interface {
	Paused(now time.Time) bool
}

// maintenanceGauges is the subset of *observability.Metrics the gauge
// subscriber needs.
type maintenanceGauges interface {
	SetMaintenance(active bool, until time.Time)
}

// announcePoster posts one top-level Slack message to a channel slug.
// digestPoster satisfies it.
type announcePoster interface {
	PostDigest(ctx context.Context, channelSlug string, msg slack.ParentMessage) (channel, ts string, err error)
}

// newPauseStartSubscriber handles the Started event: it drops pooled,
// never-announced Opens from the dispatcher. The scheduler learns of
// the pause from the gate's LastPauseStart, which changes with the
// write, so each monitor's first check after it re-announces a dropped
// Open.
//
// The event arrives after the gate flipped, maybe after the pause
// ended. The drop runs only while a pause is in effect: an Open pooled
// after the pause ended is a new failure, which no check would
// re-announce. Until the event arrives, the evaluator's paused passes
// drop the pool themselves, and Opens routed since the flip join a pool
// nothing flushes while paused.
func newPauseStartSubscriber(groups pendingDropper, gate pauseGate, now func() time.Time) maintenance.Subscriber {
	return func(ctx context.Context, ev maintenance.Event) (string, error) {
		if ev.Kind != maintenance.EventStarted || !gate.Paused(now()) {
			return "", nil
		}
		groups.DropUnannounced(ctx)
		return "", nil
	}
}

// newMaintenanceGaugeSubscriber keeps the maintenance gauges in step
// with every pause change.
func newMaintenanceGaugeSubscriber(g maintenanceGauges) maintenance.Subscriber {
	return func(_ context.Context, ev maintenance.Event) (string, error) {
		g.SetMaintenance(!ev.Kind.Ended(), ev.Window.Until)
		return "", nil
	}
}

// newMaintenanceAnnouncer posts one announcement per pause change to
// each channel slug, once. End announcements carry the summaries of the
// subscribers that ran before it, such as the Alertmanager flush
// counts. A failed post is not retried; the returned error names every
// channel that missed the announcement and the manager logs it.
func newMaintenanceAnnouncer(poster announcePoster, channels []string, timeout time.Duration) maintenance.Subscriber {
	return func(ctx context.Context, ev maintenance.Event) (string, error) {
		msg := slack.BuildMaintenanceAnnouncement(announcementInput(ev))
		var errs []error
		for _, ch := range channels {
			postCtx, cancel := context.WithTimeout(ctx, timeout)
			_, _, err := poster.PostDigest(postCtx, ch, msg)
			cancel()
			if err != nil {
				errs = append(errs, fmt.Errorf("announce %s to %s: %w", ev.Kind, ch, err))
			}
		}
		return "", errors.Join(errs...)
	}
}

// announcementInput projects a maintenance event onto the Slack
// renderer's input.
func announcementInput(ev maintenance.Event) slack.MaintenanceInput {
	in := slack.MaintenanceInput{
		StartedAt: ev.Window.StartedAt,
		Until:     ev.Window.Until,
		Reason:    ev.Window.Reason,
		HoldAM:    ev.Window.HoldAM,
		Summaries: ev.Summaries,
	}
	if ev.Window.EndedAt != nil {
		in.EndedAt = *ev.Window.EndedAt
	}
	switch ev.Kind {
	case maintenance.EventStarted:
		in.Event = slack.MaintenanceStarted
	case maintenance.EventExtended:
		in.Event = slack.MaintenanceExtended
	case maintenance.EventResumed:
		in.Event = slack.MaintenanceResumed
	default:
		in.Event = slack.MaintenanceExpired
	}
	return in
}
