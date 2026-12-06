package slack

import (
	"fmt"
	"strings"
	"time"
)

// MaintenanceEvent names the pause change a maintenance announcement
// reports (ADR-0020).
type MaintenanceEvent string

const (
	MaintenanceStarted  MaintenanceEvent = "started"
	MaintenanceExtended MaintenanceEvent = "extended"
	MaintenanceResumed  MaintenanceEvent = "resumed"
	MaintenanceExpired  MaintenanceEvent = "expired"
)

// MaintenanceInput carries one maintenance announcement.
type MaintenanceInput struct {
	Event     MaintenanceEvent
	StartedAt time.Time
	Until     time.Time
	// EndedAt is when the pause stopped applying. Read for Resumed and
	// Expired only.
	EndedAt time.Time
	Reason  string
	HoldAM  bool
	// Summaries are extra lines for an end announcement, such as the
	// Alertmanager flush counts.
	Summaries []string
}

// BuildMaintenanceAnnouncement renders a pause, extend, resume or
// expiry announcement in the blocks-only shape of ADR-0006: a title
// section, a reason section, and a context line for the Alertmanager
// hold or the end-of-pause summaries when there are any. Times render
// as Slack date tokens; every announcement carries the end time (Until
// while the pause runs, EndedAt once it ended). The reason is operator
// text and is escaped so it cannot carry mentions or links.
func BuildMaintenanceAnnouncement(in MaintenanceInput) ParentMessage {
	var title string
	switch in.Event {
	case MaintenanceStarted:
		title = fmt.Sprintf(":double_vertical_bar: *Monitoring paused* until %s (%s)",
			FormatDate(in.Until), formatDowntime(in.Until.Sub(in.StartedAt)))
	case MaintenanceExtended:
		title = fmt.Sprintf(":double_vertical_bar: *Pause extended* until %s", FormatDate(in.Until))
	case MaintenanceResumed:
		title = fmt.Sprintf(":arrow_forward: *Monitoring resumed early*  ·  ended %s  ·  paused for %s",
			FormatDate(in.EndedAt), formatDowntime(in.EndedAt.Sub(in.StartedAt)))
	default:
		title = fmt.Sprintf(":arrow_forward: *Maintenance window ended, monitoring resumed*  ·  ended %s  ·  paused for %s",
			FormatDate(in.EndedAt), formatDowntime(in.EndedAt.Sub(in.StartedAt)))
	}

	blocks := []Block{section(title)}
	if r := strings.TrimSpace(in.Reason); r != "" {
		blocks = append(blocks, section("*Reason:* "+escapeMrkdwn(r)))
	}

	var notes []string
	switch in.Event {
	case MaintenanceStarted, MaintenanceExtended:
		if in.HoldAM {
			notes = append(notes, "Alertmanager notifications held")
		}
	default:
		notes = append(notes, in.Summaries...)
	}
	if len(notes) > 0 {
		blocks = append(blocks, contextBlock(strings.Join(notes, "\n")))
	}
	return ParentMessage{Blocks: blocks}
}

// mrkdwnEscaper escapes the three characters Slack treats as control
// characters in mrkdwn text.
var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escapeMrkdwn(s string) string { return mrkdwnEscaper.Replace(s) }
