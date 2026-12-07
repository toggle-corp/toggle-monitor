package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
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

// announcePoster posts one maintenance message to a channel slug:
// top level, or as a reply in thread when its TS is set. digestPoster
// satisfies it.
type announcePoster interface {
	PostAnnouncement(ctx context.Context, channelSlug string, msg slack.ParentMessage, thread announceThread) (channelID, ts string, err error)
}

// announceThread names the "paused" message a maintenance message
// replies to. A zero value posts top level.
type announceThread struct {
	// ChannelID is the Slack channel the parent was posted in. A reply
	// goes out only while the slug still maps to it.
	ChannelID string
	TS        string
	// Broadcast also shows the reply in the channel.
	Broadcast bool
}

// announcementStore persists each channel's "paused" message per
// window. *store.Repo satisfies it.
type announcementStore interface {
	RecordMaintenanceAnnouncement(ctx context.Context, a store.MaintenanceAnnouncement) error
	MaintenanceAnnouncements(ctx context.Context, windowID int64) ([]store.MaintenanceAnnouncement, error)
}

// activeWindow is the subset of *maintenance.Manager the reminder
// needs to tell whether the window it was queued for still applies.
type activeWindow interface {
	Active() (maintenance.Window, bool)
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

// maintenanceAnnouncerOptions configures newMaintenanceAnnouncer.
type maintenanceAnnouncerOptions struct {
	Poster   announcePoster
	Threads  announcementStore
	Gate     activeWindow
	Channels []string
	// Timeout bounds each post.
	Timeout time.Duration
	// Label is the subject of every title; empty means the default.
	Label string
	// AdminURL is the /admin link in the reminder; empty omits it.
	AdminURL string
	// Mentions are the resolved mentions the reminder carries.
	Mentions []string
	Now      func() time.Time
}

// newMaintenanceAnnouncer posts one message per pause change, and the
// resume reminder, to each channel slug, once. The Started
// announcement is a top-level post whose ts is stored per channel; the
// later messages of the window reply in that thread: Extended and the
// reminder as plain replies, Resumed and Expired also sent to the
// channel. A channel with no stored thread, or whose slug now maps to
// another Slack channel, gets a top-level post instead. End
// announcements carry the summaries of the subscribers that ran before
// it, such as the Alertmanager flush counts. A reminder whose window
// has ended or moved its Until since it was queued is dropped. A failed
// post is not retried; the returned error names every channel that
// missed the message and the manager logs it.
func newMaintenanceAnnouncer(o maintenanceAnnouncerOptions) maintenance.Subscriber {
	if o.Now == nil {
		o.Now = time.Now
	}
	return func(ctx context.Context, ev maintenance.Event) (string, error) {
		var (
			msg       slack.ParentMessage
			broadcast bool
		)
		switch ev.Kind {
		case maintenance.EventReminder:
			now := o.Now()
			if !reminderStillDue(o.Gate, ev.Window, now) {
				return "", nil
			}
			msg = slack.ParentMessage{Blocks: slack.BuildMaintenanceReminder(slack.MaintenanceReminderInput{
				Label:    o.Label,
				Now:      now,
				Until:    ev.Window.Until,
				AdminURL: o.AdminURL,
				Mentions: o.Mentions,
			})}
		default:
			in := announcementInput(ev)
			in.Label = o.Label
			msg = slack.BuildMaintenanceAnnouncement(in)
			broadcast = ev.Kind.Ended()
		}

		var errs []error
		threads := map[string]store.MaintenanceAnnouncement{}
		if ev.Kind != maintenance.EventStarted && o.Threads != nil {
			rows, err := o.Threads.MaintenanceAnnouncements(ctx, ev.Window.ID)
			if err != nil {
				errs = append(errs, fmt.Errorf("read %s threads, posting top level: %w", ev.Kind, err))
			}
			for _, r := range rows {
				threads[r.ChannelSlug] = r
			}
		}
		for _, ch := range o.Channels {
			var thread announceThread
			if r, ok := threads[ch]; ok {
				thread = announceThread{ChannelID: r.SlackChannelID, TS: r.TS, Broadcast: broadcast}
			}
			postCtx, cancel := context.WithTimeout(ctx, o.Timeout)
			channelID, ts, err := o.Poster.PostAnnouncement(postCtx, ch, msg, thread)
			cancel()
			if err != nil {
				errs = append(errs, fmt.Errorf("announce %s to %s: %w", ev.Kind, ch, err))
				continue
			}
			if ev.Kind != maintenance.EventStarted || o.Threads == nil {
				continue
			}
			if err := o.Threads.RecordMaintenanceAnnouncement(ctx, store.MaintenanceAnnouncement{
				WindowID: ev.Window.ID, ChannelSlug: ch, SlackChannelID: channelID, TS: ts,
			}); err != nil {
				errs = append(errs, fmt.Errorf("store %s thread for %s: %w", ev.Kind, ch, err))
			}
		}
		return "", errors.Join(errs...)
	}
}

// reminderStillDue reports whether the reminder queued for w still
// applies at now: w is the active window, its Until has not moved, and
// it has not passed.
func reminderStillDue(gate activeWindow, w maintenance.Window, now time.Time) bool {
	if gate == nil {
		return now.Before(w.Until)
	}
	cur, ok := gate.Active()
	return ok && cur.ID == w.ID && cur.Until.Equal(w.Until) && now.Before(cur.Until)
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
