package slack_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/toggle-corp/toggle-monitor/internal/slack"
)

func TestBuildMaintenanceAnnouncement(t *testing.T) {
	start := t0
	until := t0.Add(4 * time.Hour)
	untilToken := fmt.Sprintf("<!date^%d^", until.Unix())
	resumedAt := start.Add(72 * time.Minute)
	resumedToken := fmt.Sprintf("<!date^%d^", resumedAt.Unix())

	cases := []struct {
		name       string
		in         slack.MaintenanceInput
		want       []string
		notWant    []string
		wantBlocks int
	}{
		{
			name: "started with AM hold",
			in: slack.MaintenanceInput{
				Event: slack.MaintenanceStarted, StartedAt: start, Until: until,
				Reason: "cluster upgrade", HoldAM: true,
			},
			want:       []string{"*Monitoring paused* until " + untilToken, "(4h)", "*Reason:* cluster upgrade", "Alertmanager notifications held"},
			wantBlocks: 3,
		},
		{
			name: "started without AM hold",
			in: slack.MaintenanceInput{
				Event: slack.MaintenanceStarted, StartedAt: start, Until: until, Reason: "db migration",
			},
			want:       []string{"*Monitoring paused*", "*Reason:* db migration"},
			notWant:    []string{"Alertmanager"},
			wantBlocks: 2,
		},
		{
			name: "extended",
			in: slack.MaintenanceInput{
				Event: slack.MaintenanceExtended, StartedAt: start, Until: until, Reason: "still upgrading",
			},
			want:       []string{"*Pause extended* until " + untilToken, "*Reason:* still upgrading"},
			wantBlocks: 2,
		},
		{
			name: "resumed with summary",
			in: slack.MaintenanceInput{
				Event: slack.MaintenanceResumed, StartedAt: start, Until: until,
				EndedAt: resumedAt, Reason: "done",
				HoldAM:    true,
				Summaries: []string{"AM: 2 held alerts posted, 1 resolved during maintenance"},
			},
			want:       []string{"*Monitoring resumed early*  ·  ended " + resumedToken, "paused for 1h 12m", "*Reason:* done", "AM: 2 held alerts posted, 1 resolved during maintenance"},
			notWant:    []string{"Alertmanager notifications held"},
			wantBlocks: 3,
		},
		{
			name: "expired",
			in: slack.MaintenanceInput{
				Event: slack.MaintenanceExpired, StartedAt: start, Until: until, EndedAt: until, Reason: "upgrade",
			},
			want:       []string{"*Maintenance window ended, monitoring resumed*  ·  ended " + untilToken, "paused for 4h"},
			wantBlocks: 2,
		},
		{
			name: "reason is escaped",
			in: slack.MaintenanceInput{
				Event: slack.MaintenanceStarted, StartedAt: start, Until: until, Reason: "<!channel> R&D <https://example.test|x>",
			},
			want:    []string{"&lt;!channel&gt; R&amp;D &lt;https://example.test|x&gt;"},
			notWant: []string{"<!channel>"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := slack.BuildMaintenanceAnnouncement(tc.in)
			if len(msg.Attachments) != 0 {
				t.Errorf("want blocks only, got %d attachments", len(msg.Attachments))
			}
			if tc.wantBlocks != 0 && len(msg.Blocks) != tc.wantBlocks {
				t.Errorf("blocks: got %d, want %d", len(msg.Blocks), tc.wantBlocks)
			}
			got := dump(t, msg.Blocks)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in %s", w, got)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(got, w) {
					t.Errorf("unexpected %q in %s", w, got)
				}
			}
		})
	}
}
