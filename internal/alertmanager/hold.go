package alertmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/maintenance"
	"github.com/toggle-corp/toggle-monitor/internal/slack"
	"github.com/toggle-corp/toggle-monitor/internal/store"
)

// defaultFlushRetryInterval is how often RunFlushRetry retries a Flush
// that left rows unreleased after a retryable failure.
const defaultFlushRetryInterval = time.Minute

// HoldGate reports whether Alertmanager notifications are held by a
// maintenance pause (ADR-0020). *maintenance.Manager satisfies it.
type HoldGate interface {
	HoldAM(now time.Time) bool
}

// held reports whether the gate holds notifications right now.
func (h *Handler) held() bool {
	return h.hold != nil && h.hold.HoldAM(h.now())
}

// handleHeldFiring stores a firing alert during a hold without posting.
// The row gets held_at so the flush, or the first delivery after the
// pause, posts it. A row whose parent was posted before the pause is a
// plain repeat-firing.
func (h *Handler) handleHeldFiring(ctx context.Context, alert Alert, env Envelope, resolved Resolved, rawBody []byte, alog *slog.Logger) alertOutcome {
	incident, inserted, err := h.repo.InsertOpenAMIncident(ctx, store.AMIncidentInsert{
		Fingerprint:    alert.Fingerprint,
		Alertname:      alert.Labels["alertname"],
		Labels:         alert.Labels,
		Annotations:    alert.Annotations,
		StartedAt:      alert.StartsAt,
		ChannelSlug:    resolved.Channel,
		RuleChain:      resolved.RuleChain,
		ResolvedNotify: resolved.Notify,
		ExternalURL:    env.ExternalURL,
		Receiver:       env.Receiver,
	})
	if err != nil {
		if h.observer != nil {
			h.observer.AMAlertProcessed("fail", "db_insert")
		}
		alog.Error("am.alert.db_insert", "error", err)
		return alertOutcome{failed: 1}
	}

	eventType := store.AMEventRepeatFiring
	if inserted {
		eventType = store.AMEventFiring
	}
	if err := h.repo.AppendAMEvent(ctx, incident.ID, eventType, rawAlertOrEmpty(rawBody)); err != nil {
		alog.Warn("am.alert.event_append", "error", err)
	}

	if incident.SlackTS != "" {
		if h.observer != nil {
			h.observer.AMAlertProcessed("drop", "duplicate")
		}
		return alertOutcome{dropped: 1}
	}

	if _, err := h.repo.MarkAMHeld(ctx, incident.ID, h.now()); err != nil {
		// A 5xx makes AM redeliver; the redelivery finds the row and
		// marks it held then.
		if h.observer != nil {
			h.observer.AMAlertProcessed("fail", "db_hold")
		}
		alog.Error("am.alert.db_hold", "incident_id", incident.ID, "error", err)
		return alertOutcome{failed: 1}
	}
	if h.observer != nil {
		h.observer.AMAlertProcessed("success", "held")
	}
	alog.Info("am.alert.held", "incident_id", incident.ID, "inserted", inserted)
	return alertOutcome{processed: 1}
}

// handleHeldResolved closes the open row during a hold without touching
// Slack. A row with a Slack parent gets resolve_held_at in the same
// write, so the flush edits it and replies in its thread. A row without
// one needs nothing more. A resolve with no open row is dropped: there is no parent to
// edit and a late-resolve banner would be noise.
func (h *Handler) handleHeldResolved(ctx context.Context, alert Alert, rawBody []byte, alog *slog.Logger) alertOutcome {
	incident, err := h.repo.MarkAMResolvedHeld(ctx, alert.Fingerprint, alert.EndsAt, h.now())
	if err != nil {
		if h.observer != nil {
			h.observer.AMAlertProcessed("fail", "db_resolve")
		}
		alog.Error("am.alert.db_resolve", "error", err)
		return alertOutcome{failed: 1}
	}
	if incident == nil {
		if h.observer != nil {
			h.observer.AMAlertProcessed("drop", "late_resolve_held")
		}
		alog.Info("am.alert.late_resolve_held")
		return alertOutcome{dropped: 1}
	}

	if err := h.repo.AppendAMEvent(ctx, incident.ID, store.AMEventResolved, rawAlertOrEmpty(rawBody)); err != nil {
		alog.Warn("am.alert.event_append", "error", err)
	}

	if h.observer != nil {
		h.observer.AMAlertProcessed("success", "held")
	}
	alog.Info("am.alert.resolve_held", "incident_id", incident.ID, "posted", incident.SlackTS != "")
	return alertOutcome{processed: 1}
}

// resolveHandledByHold reports whether the latest row for fingerprint
// was closed by a resolve the hold handled: an alert held and never
// posted, or a posted alert whose resolve was held for the flush. A
// redelivery of that resolve posts nothing.
func (h *Handler) resolveHandledByHold(ctx context.Context, fingerprint string) (bool, error) {
	incs, err := h.repo.ListAMIncidentsByFingerprint(ctx, fingerprint, 1)
	if err != nil || len(incs) == 0 {
		return false, err
	}
	last := incs[0]
	if !last.EndedAt.Valid {
		return false, nil
	}
	return (last.HeldAt.Valid && last.SlackTS == "") || last.ResolveHeldAt.Valid, nil
}

// releaseIfHeld marks a held, unreleased row as released. Callers hold
// the row's fingerprint lock.
func (h *Handler) releaseIfHeld(ctx context.Context, inc *store.AMIncident, alog *slog.Logger) {
	if !inc.HeldAt.Valid || inc.ReleasedAt.Valid {
		return
	}
	if err := h.repo.MarkAMReleased(ctx, inc.ID, h.now()); err != nil {
		alog.Warn("am.alert.mark_released", "incident_id", inc.ID, "error", err)
	}
}

// MaintenanceSubscriber returns the maintenance subscriber that runs
// Flush when a window that held Alertmanager notifications ends. Its
// summary feeds the end-of-pause announcement.
//
// When such a window starts, the subscriber waits for deliveries that
// passed the hold check before the gate closed. Those still post, since
// their "not held" decision was made before the pause; once the
// subscriber returns, none of them is in flight.
func (h *Handler) MaintenanceSubscriber() maintenance.Subscriber {
	return func(ctx context.Context, ev maintenance.Event) (string, error) {
		if !ev.Window.HoldAM {
			return "", nil
		}
		if ev.Kind == maintenance.EventStarted {
			h.drainDeliveries()
			return "", nil
		}
		if !ev.Kind.Ended() {
			return "", nil
		}
		return h.Flush(ctx)
	}
}

// drainDeliveries returns once every delivery that read-holds holdMu
// has finished.
func (h *Handler) drainDeliveries() {
	h.holdMu.Lock()
	defer h.holdMu.Unlock()
}

// RunFlushRetry reruns Flush every flush-retry interval while an
// earlier Flush left rows unreleased after a failure a retry can fix (a
// transient Slack error, a credential error, a failed read). It does
// nothing while the gate holds; the flush at the end of that pause
// covers the rows. Runs until ctx is cancelled.
func (h *Handler) RunFlushRetry(ctx context.Context) {
	t := time.NewTicker(h.flushRetryInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.retryFlush(ctx)
		}
	}
}

// retryFlush runs one retry Flush if one is pending and the gate is
// open. Flush re-arms the pending flag when rows still need a retry.
func (h *Handler) retryFlush(ctx context.Context) {
	if h.held() || !h.flushRetry.CompareAndSwap(true, false) {
		return
	}
	if summary, err := h.Flush(ctx); err != nil {
		h.log.Warn("am.flush.retry", "summary", summary, "error", err)
	}
}

// flushCounts tallies one Flush run.
type flushCounts struct {
	posted    int // held alerts still firing, posted now
	resolved  int // held alerts or held resolves that resolved inside the window
	throttled int // parent posts the rate limiter dropped
	failed    int // rows a Slack call or read failed for
	retry     int // failed rows left unreleased for a retry
}

// summary renders the counts for the end-of-pause announcement, or ""
// when the flush handled nothing worth reporting.
func (c flushCounts) summary() string {
	if c == (flushCounts{}) {
		return ""
	}
	s := fmt.Sprintf("AM: %d held alert%s posted, %d resolved during maintenance",
		c.posted, plural(c.posted), c.resolved)
	if c.throttled > 0 {
		s += fmt.Sprintf(", %d throttled", c.throttled)
	}
	if c.failed > 0 {
		s += fmt.Sprintf(", %d failed to post", c.failed)
	}
	return s
}

// Flush posts what a maintenance hold kept back. For every held row the
// flush has not processed, oldest first:
//
//   - still firing, no Slack parent: post the parent with the
//     "fired during maintenance" note
//   - resolved during the hold with a Slack parent: edit the parent and
//     reply in its thread
//   - fired and resolved inside the window: post nothing
//
// Parent posts go through the per-channel rate limiter; a drop gets the
// usual throttle notice and the row stays stored. Resolve edits bypass
// the limiter and consume no budget, so every held resolve lands on its
// parent. Each processed row
// is marked released. A row whose Slack call fails with an error a
// retry can fix stays unreleased: RunFlushRetry retries it, and a
// still-firing one is also posted by AM's next repeat-firing. A row
// whose Slack call fails permanently (unknown message or channel, bot
// not in the channel, archived channel, rejected payload) is released
// and counted as failed. A row whose post succeeded is always released,
// so no row is posted twice by the flush.
//
// Flush does nothing while the gate still holds. It is safe to run
// alongside webhook deliveries and another Flush: the hold check and
// the listing run under holdMu, so every delivery that wrote a held
// marker is listed, and each row is handled under its fingerprint lock
// and re-read first.
//
// The summary is "" when there was nothing held. The error reports a
// failed listing or failed Slack calls; the summary is valid either way.
func (h *Handler) Flush(ctx context.Context) (string, error) {
	h.holdMu.Lock()
	if h.held() {
		h.holdMu.Unlock()
		h.log.Info("am.flush.skipped_still_held")
		return "", nil
	}
	rows, err := h.repo.ListUnreleasedHeldAM(ctx)
	h.holdMu.Unlock()
	if err != nil {
		h.flushRetry.Store(true)
		return "", fmt.Errorf("alertmanager: flush: %w", err)
	}
	var c flushCounts
	for _, row := range rows {
		h.flushRow(ctx, row.ID, row.Fingerprint, &c)
	}
	if c.retry > 0 {
		h.flushRetry.Store(true)
	}
	summary := c.summary()
	h.log.Info("am.flush",
		"rows", len(rows),
		"posted", c.posted,
		"resolved", c.resolved,
		"throttled", c.throttled,
		"failed", c.failed,
		"retry", c.retry)
	if c.failed > 0 {
		return summary, fmt.Errorf("alertmanager: flush: %d held alert%s failed to post", c.failed, plural(c.failed))
	}
	return summary, nil
}

// flushRow handles one held row under its fingerprint lock, against a
// fresh read of the row.
func (h *Handler) flushRow(ctx context.Context, id int64, fingerprint string, c *flushCounts) {
	unlock := h.fpLocks.lock(fingerprint)
	defer unlock()

	alog := h.log.With("incident_id", id, "fingerprint", fingerprint)
	inc, err := h.repo.GetAMIncident(ctx, id)
	if err != nil {
		alog.Error("am.flush.read", "error", err)
		c.failed++
		c.retry++
		return
	}
	if inc == nil || inc.ReleasedAt.Valid {
		// Swept, or released by a delivery while this flush waited.
		return
	}

	switch {
	case inc.SlackTS == "" && inc.EndedAt.Valid:
		c.resolved++
		h.release(ctx, inc, alog)
	case inc.SlackTS == "" && inc.HeldAt.Valid:
		h.flushOpen(ctx, inc, c, alog)
	case inc.SlackTS != "" && inc.EndedAt.Valid && inc.ResolveHeldAt.Valid:
		c.resolved++
		h.flushResolve(ctx, inc, c, alog)
	default:
		h.release(ctx, inc, alog)
	}
}

// flushOpen posts the parent for a held alert that is still firing.
func (h *Handler) flushOpen(ctx context.Context, inc *store.AMIncident, c *flushCounts, alog *slog.Logger) {
	ch, ok := h.channels(inc.ChannelSlug)
	if !ok {
		// The channel left the config since the alert fired. Nothing
		// can ever post it, so it is released.
		alog.Error("am.flush.channel_unknown", "channel", inc.ChannelSlug)
		c.failed++
		h.release(ctx, inc, alog)
		return
	}
	if !h.allowOrThrottle(ctx, ch, inc.ChannelSlug, alog) {
		c.throttled++
		h.release(ctx, inc, alog)
		return
	}

	in := h.openInputFor(inc)
	msg := BuildAMOpen(in)
	postCtx, cancel := context.WithTimeout(ctx, h.slackTimeout)
	defer cancel()
	res, err := h.slackClient.PostMessage(postCtx, ch.Token, slack.PostMessageInput{
		ChannelID:   ch.ID,
		Blocks:      msg.Blocks,
		Attachments: msg.Attachments,
	})
	if err != nil {
		if h.observer != nil {
			h.observer.AMSlackPost("fail", slackFailReason(err))
		}
		h.flushFailed(ctx, inc, c, "am.flush.slack_post", err, alog)
		return
	}
	if h.observer != nil {
		h.observer.AMSlackPost("success", "ok")
	}
	if err := h.repo.UpdateAMSlackRef(ctx, inc.ID, res.Channel, res.TS); err != nil {
		alog.Warn("am.flush.update_slack_ref", "error", err)
	}
	c.posted++
	h.release(ctx, inc, alog)
}

// flushResolve edits the parent of an alert whose resolve was held and
// replies in its thread. It bypasses the rate limiter, like a live
// resolve with a parent. A failed edit leaves the row unreleased for a
// retry; once the edit lands the row is released even if the reply
// fails, so a retry never repeats the reply.
func (h *Handler) flushResolve(ctx context.Context, inc *store.AMIncident, c *flushCounts, alog *slog.Logger) {
	ch, ok := h.channels(inc.ChannelSlug)
	if !ok {
		alog.Error("am.flush.channel_unknown", "channel", inc.ChannelSlug)
		c.failed++
		h.release(ctx, inc, alog)
		return
	}

	downtime := inc.EndedAt.Time.Sub(inc.StartedAt)
	if downtime < 0 {
		downtime = 0
	}
	in := AMResolveInput{
		AMOpenInput: h.openInputFor(inc),
		ResolvedAt:  inc.EndedAt.Time,
		Downtime:    downtime,
	}
	in.Alert.Status = AlertStatusResolved
	in.Alert.EndsAt = inc.EndedAt.Time

	editMsg := BuildAMResolveEdit(in)
	editCtx, cancel := context.WithTimeout(ctx, h.slackTimeout)
	defer cancel()
	if err := h.slackClient.UpdateMessage(editCtx, ch.Token, slack.UpdateMessageInput{
		ChannelID:   inc.SlackChannel,
		TS:          inc.SlackTS,
		Blocks:      editMsg.Blocks,
		Attachments: editMsg.Attachments,
	}); err != nil {
		if h.observer != nil {
			h.observer.AMSlackPost("fail", slackFailReason(err))
		}
		h.flushFailed(ctx, inc, c, "am.flush.resolve_edit", err, alog)
		return
	}
	h.release(ctx, inc, alog)

	replyCtx, cancel2 := context.WithTimeout(ctx, h.slackTimeout)
	defer cancel2()
	if _, err := h.slackClient.PostMessage(replyCtx, ch.Token, slack.PostMessageInput{
		ChannelID: inc.SlackChannel,
		ThreadTS:  inc.SlackTS,
		Blocks:    BuildAMResolveReply(in),
	}); err != nil {
		if h.observer != nil {
			h.observer.AMSlackPost("fail", slackFailReason(err))
		}
		alog.Error("am.flush.resolve_reply", "error", err)
		c.failed++
		return
	}
	if h.observer != nil {
		h.observer.AMSlackPost("success", "ok")
	}
}

// flushFailed records a failed post or edit. A permanent Slack failure
// releases the row, since no retry can land it; any other failure leaves
// it unreleased for RunFlushRetry.
func (h *Handler) flushFailed(ctx context.Context, inc *store.AMIncident, c *flushCounts, event string, err error, alog *slog.Logger) {
	c.failed++
	if permanentSlackFailure(err) {
		alog.Error(event, "error", err, "permanent", true)
		h.release(ctx, inc, alog)
		return
	}
	alog.Error(event, "error", err, "permanent", false)
	c.retry++
}

// permanentSlackFailure reports whether a Slack call failed in a way no
// retry of the same row fixes: a rejected payload, or a persistent error
// about the message or channel (message_not_found, channel_not_found,
// not_in_channel, is_archived, and unrecognised codes, which the client
// classifies as persistent). Credential and scope errors are excluded:
// they fail every post until the operator fixes the token, after which a
// retry succeeds.
func permanentSlackFailure(err error) bool {
	var se *slack.SlackError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Kind {
	case slack.KindPermanentBug:
		return true
	case slack.KindPersistent:
		if se.HTTPStatus == 401 || se.HTTPStatus == 403 {
			return false
		}
		switch se.Code {
		case "invalid_auth", "not_authed", "token_revoked", "token_expired",
			"account_inactive", "missing_scope", "no_permission", "team_added_to_org":
			return false
		}
		return true
	}
	return false
}

// openInputFor rebuilds the parent's render input from the stored row.
func (h *Handler) openInputFor(inc *store.AMIncident) AMOpenInput {
	in := AMOpenInput{
		Alert: Alert{
			Status:      AlertStatusFiring,
			Labels:      inc.Labels,
			Annotations: inc.Annotations,
			StartsAt:    inc.StartedAt,
			Fingerprint: inc.Fingerprint,
		},
		Mentions:           h.mentionResolver.Resolve(inc.ResolvedNotify),
		DetailURL:          h.detailURL(inc.ID),
		Receiver:           inc.Receiver,
		ExternalURL:        inc.ExternalURL,
		CriticalDuringHold: inc.HoldBypassedAt.Valid,
	}
	if inc.HeldAt.Valid {
		in.HeldAt = inc.HeldAt.Time
	}
	return in
}

// release marks a row processed by the flush.
func (h *Handler) release(ctx context.Context, inc *store.AMIncident, alog *slog.Logger) {
	if err := h.repo.MarkAMReleased(ctx, inc.ID, h.now()); err != nil {
		alog.Warn("am.flush.mark_released", "error", err)
	}
}

// keyedMutex is a set of mutexes keyed by string, created on demand and
// dropped when unused. The zero value is ready to use.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

// lock acquires the mutex for key and returns its unlock function.
func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedEntry{}
	}
	e := k.locks[key]
	if e == nil {
		e = &keyedEntry{}
		k.locks[key] = e
	}
	e.refs++
	k.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}
