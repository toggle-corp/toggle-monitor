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

// DefaultMaintenanceLabel names what a maintenance pause stops when no
// admin.label is configured.
const DefaultMaintenanceLabel = "Monitoring"

// MaintenanceInput carries one maintenance announcement.
type MaintenanceInput struct {
	// Label is the subject of the title ("tc-talos monitoring paused").
	// Empty means DefaultMaintenanceLabel.
	Label     string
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
// text and is escaped so it cannot carry mentions or links; so is the
// label.
func BuildMaintenanceAnnouncement(in MaintenanceInput) ParentMessage {
	label := maintenanceLabel(in.Label)
	var title string
	switch in.Event {
	case MaintenanceStarted:
		title = fmt.Sprintf(":double_vertical_bar: *%s paused* until %s (%s)",
			label, FormatDate(in.Until), formatDowntime(in.Until.Sub(in.StartedAt)))
	case MaintenanceExtended:
		title = fmt.Sprintf(":double_vertical_bar: *%s pause extended* until %s", label, FormatDate(in.Until))
	case MaintenanceResumed:
		title = fmt.Sprintf(":arrow_forward: *%s resumed early*  ·  ended %s  ·  paused for %s",
			label, FormatDate(in.EndedAt), formatDowntime(in.EndedAt.Sub(in.StartedAt)))
	default:
		title = fmt.Sprintf(":arrow_forward: *%s resumed*  ·  maintenance window ended %s  ·  paused for %s",
			label, FormatDate(in.EndedAt), formatDowntime(in.EndedAt.Sub(in.StartedAt)))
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

// MaintenanceReminderInput carries one resume reminder.
type MaintenanceReminderInput struct {
	// Label is the subject ("tc-talos monitoring resumes in 30m"). Empty
	// means DefaultMaintenanceLabel.
	Label string
	// Now is when the reminder is rendered; Until-Now is the time left.
	Now   time.Time
	Until time.Time
	// AdminURL is the /admin page to extend from. Empty omits the link.
	AdminURL string
	// Mentions are resolved Slack mention markup (ResolveMentions).
	Mentions []string
}

// BuildMaintenanceReminder renders the resume reminder: one section
// saying when the pause ends, where to extend it, and who is
// mentioned. The time left is rounded to the minute, at least 1m, so a
// reminder sent late says how long is really left.
func BuildMaintenanceReminder(in MaintenanceReminderInput) []Block {
	left := in.Until.Sub(in.Now).Round(time.Minute)
	if left < time.Minute {
		left = time.Minute
	}
	text := fmt.Sprintf(":alarm_clock: *%s resumes in %s* (at %s).",
		maintenanceLabel(in.Label), formatDowntime(left), FormatDate(in.Until))
	if in.AdminURL != "" {
		text += fmt.Sprintf(" Extend at <%s|%s>.", in.AdminURL, escapeMrkdwn(in.AdminURL))
	}
	if len(in.Mentions) > 0 {
		text += " " + strings.Join(in.Mentions, " ")
	}
	return []Block{section(text)}
}

// maintenanceLabel returns the escaped label, or the default when it is
// blank.
func maintenanceLabel(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		label = DefaultMaintenanceLabel
	}
	return escapeMrkdwn(label)
}

// mrkdwnEscaper escapes the three characters Slack treats as control
// characters in mrkdwn text.
var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escapeMrkdwn(s string) string { return mrkdwnEscaper.Replace(s) }
