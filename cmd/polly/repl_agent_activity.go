package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/alexschlessinger/pollytool/cmd/polly/internal/style"
	"github.com/alexschlessinger/pollytool/swarm"
)

func currentAgentActivity(s *swarm.State, m *swarm.Member, a swarm.LiveActivity) bool {
	if s == nil || m == nil || m.Control == swarm.MemberControlStopped {
		return false
	}
	e := s.Executions[m.Execution]
	return e != nil && e.ID == a.Execution && e.Generation == a.Generation && (e.Status == "running" || e.Status == "queued" || e.Status == "waiting")
}

func activityElapsed(d time.Duration) string {
	d = max(0, d).Truncate(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm%02ds", int(d/time.Hour), int(d/time.Minute)%60, int(d/time.Second)%60)
	}
	return formatElapsed(d)
}

func agentExecutionBusy(s *swarm.State, m *swarm.Member) bool {
	e := s.Executions[m.Execution]
	return e != nil && (e.Status == "running" || e.Status == "queued" || e.Status == "waiting")
}

// agentStopLabel is the status of an agent the user stopped.
func agentStopLabel(s *swarm.State, m *swarm.Member) string {
	if m.Control != swarm.MemberControlStopped {
		return ""
	}
	if agentExecutionBusy(s, m) {
		return "Stopping · stopped by you"
	}
	return "Stopped by you"
}

// agentLiveWord is waiting, thinking or toolcall for a current activity.
func agentLiveWord(s *swarm.State, m *swarm.Member, a swarm.LiveActivity) string {
	if !currentAgentActivity(s, m, a) {
		return ""
	}
	if s.Executions[m.Execution].Status == "waiting" {
		return "waiting"
	}
	return map[string]string{"queued": "waiting", "preparing": "waiting", "requesting": "waiting", "retrying": "retrying", "waiting": "waiting", "receiving": "thinking", "thinking": "thinking", "generating": "thinking", "tools": "toolcall"}[a.Phase]
}

// agentRowStatus is the live status for list, transcript and inspector
// rows, which keep their width while the clock ticks: the word padded to
// eight cells and a one-unit clock right-aligned in three. warn stands in for
// agentLiveExtras, and is only ever set on that fixed form.
func agentRowStatus(s *swarm.State, m *swarm.Member, a swarm.LiveActivity, now time.Time) (status string, warn bool) {
	if m == nil {
		return "", false
	}
	if stop := agentStopLabel(s, m); stop != "" {
		return stop, false
	}
	word := agentLiveWord(s, m, a)
	if word == "" {
		return "", false
	}
	clock := ""
	if a.RetryCount > 0 {
		clock = formatCompactDuration(max(0, a.NextRetryAt.Sub(now)) + time.Second - 1)
	} else if !a.Since.IsZero() {
		d := max(0, now.Sub(a.Since))
		clock = formatCompactDuration(d)
		if d < time.Minute {
			clock = fmt.Sprintf("%ds", int(d/time.Second))
		}
	}
	return fmt.Sprintf("%-8s  %3s", word, clock), agentLiveExtras(a, now) != ""
}

// agentLiveExtras spells out what a warned clock stands for: a retry and the
// time left before the nearer provider limit.
func agentLiveExtras(a swarm.LiveActivity, now time.Time) string {
	var parts []string
	if a.RetryCount > 0 {
		retry := modelRetryStatus{waiting: true, count: a.RetryCount, next: a.NextRetryAt}
		if a.RetryReason != "" {
			retry.reason = style.Truncate(strings.Join(strings.Fields(cleanActivityText(a.RetryReason)), " "), 160)
		}
		parts = append(parts, retry.label(now))
	}
	if a.RequestActive && a.Attempt > 1 {
		parts = append(parts, fmt.Sprintf("attempt %d", a.Attempt))
	}
	if left, near := requestLimitLeft(a, now); near {
		// A countdown rounds up, so it reads 0s only once the limit passed.
		parts = append(parts, "timeout in "+activityElapsed(left+time.Second-1))
	}
	return strings.Join(parts, " · ")
}

// warnedClock splits a warned row status into its text and the three-cell
// clock that takes the attention color; an unwarned status has no clock part.
func warnedClock(status string, warn bool) (text, clock string) {
	if !warn || len(status) < 3 {
		return status, ""
	}
	return status[:len(status)-3], status[len(status)-3:]
}

func rowStatusMarkup(status, color string, warn bool) string {
	text, clock := warnedClock(status, warn)
	return style.Styled(text, color, "") + style.Styled(clock, "active", "")
}

// requestLimitLeft is the time until the sooner of the silence timeout and
// the request deadline ends this provider request, near once that limit has
// used three quarters of its length. The limits describe this request, not
// the lifetime of the whole assignment or a tool's separate budget.
func requestLimitLeft(a swarm.LiveActivity, now time.Time) (left time.Duration, near bool) {
	if !a.RequestActive {
		return 0, false
	}
	var limit time.Duration
	consider := func(length time.Duration, from time.Time) {
		if length > 0 && (limit == 0 || length-now.Sub(from) < left) {
			limit, left = length, length-now.Sub(from)
		}
	}
	last := a.LastData
	if last.IsZero() {
		last = a.RequestStarted
	}
	consider(a.StallTimeout, last)
	consider(a.Deadline, a.RequestStarted)
	return left, limit > 0 && left < limit/4
}

// agentListStatus is the one status every listing of an agent shows: its
// presentation's words, or the live phase and clock while it works. An
// approval outranks the live phase. warn colors the clock (see agentRowStatus).
// It reads cached snapshots only, never the child's session.
func agentListStatus(s *swarm.State, m *swarm.Member, p swarm.AgentPresentation, a swarm.LiveActivity, approval bool, now time.Time) (status string, warn bool) {
	status = listingLabel(p, approval)
	if live, liveWarn := agentRowStatus(s, m, a, now); live != "" && !approval {
		status, warn = live, liveWarn
	}
	return status, warn
}

// agentFailureReason is the one line a paused or failed execution adds under
// its status: the error the cached snapshot recorded. A stop by the user is
// its own status, not a failure.
func agentFailureReason(s *swarm.State, m *swarm.Member) string {
	if s == nil || m == nil || m.Control == swarm.MemberControlStopped {
		return ""
	}
	e := s.Executions[m.Execution]
	if e == nil || e.Status != "paused" && e.Status != "failed" || e.Error == "" {
		return ""
	}
	return "reason: " + style.SanitizeImageText(e.Error)
}

// agentPanelGlyph picks the semantic glyph and theme role for an agent in the
// Agents panel.
func agentPanelGlyph(p swarm.AgentPresentation, approval bool) (glyph, color string) {
	switch {
	case approval:
		return "!", "active"
	case p.Busy:
		return "●", "run"
	case p.Outcome == "failed":
		return "✗", "err"
	case p.Attention:
		return "!", "active"
	case p.Lifecycle == swarm.LifecycleIdle && p.TaskStatus == "done":
		return "✓", "ok"
	default:
		return "·", "muted"
	}
}

// agentShortToolName condenses a tool name for compact panel status labels
// (e.g. "read_file" → "read", "mcp__srv__query" → "query").
func agentShortToolName(name string) string {
	name = strings.TrimSpace(name)
	if idx := strings.LastIndex(name, "__"); idx >= 0 && idx+2 < len(name) {
		name = name[idx+2:]
	}
	switch name {
	case "read_file":
		return "read"
	case "edit_file":
		return "edit"
	case "write_file":
		return "write"
	case "list_dir":
		return "ls"
	case "search_files":
		return "search"
	case "view_image":
		return "image"
	case "spawn_agent":
		return "spawn"
	}
	return name
}

// agentPanelLiveStatus formats a running or user-stopped agent's short status
// and compact clock for the Agents panel ("thinking 12s", "bash 4s",
// "waiting 3s", "retrying 5s", "stopping", "stopped").
func agentPanelLiveStatus(s *swarm.State, m *swarm.Member, a swarm.LiveActivity, now time.Time) (status string, warn bool) {
	if m == nil {
		return "", false
	}
	if m.Control == swarm.MemberControlStopped {
		if agentExecutionBusy(s, m) {
			return "stopping", false
		}
		return "stopped", false
	}
	word := agentLiveWord(s, m, a)
	if word == "" {
		return "", false
	}
	if word == "toolcall" && len(a.Tools) > 0 {
		if name := agentShortToolName(a.Tools[0].Call.Name); name != "" {
			word = name
		}
	}
	clock := ""
	if a.RetryCount > 0 {
		clock = formatCompactDuration(max(0, a.NextRetryAt.Sub(now)) + time.Second - 1)
	} else if !a.Since.IsZero() {
		d := max(0, now.Sub(a.Since))
		clock = formatCompactDuration(d)
		if d < time.Minute {
			clock = fmt.Sprintf("%ds", int(d/time.Second))
		}
	}
	if clock == "" {
		return word, agentLiveExtras(a, now) != ""
	}
	return word + " " + clock, agentLiveExtras(a, now) != ""
}

// agentShortPresentationStatus condenses a settled or non-live presentation
// into a single short status word for the Agents panel.
func agentShortPresentationStatus(p swarm.AgentPresentation, approval bool) string {
	switch {
	case approval:
		return "approval"
	case p.Control == swarm.MemberControlStopped:
		if p.Busy {
			return "stopping"
		}
		return "stopped"
	case p.Outcome == "failed":
		return "failed"
	case p.TaskStatus == "canceled" || p.Detail == "canceled":
		return "canceled"
	case p.Lifecycle == swarm.LifecycleIdle && p.TaskStatus == "done":
		return "done"
	case p.Lifecycle == swarm.LifecyclePaused:
		return "paused"
	case p.Lifecycle == swarm.LifecycleWaiting:
		return "waiting"
	case p.Busy:
		return "running"
	case p.Detail != "":
		return p.Detail
	default:
		return string(p.Lifecycle)
	}
}

// agentPanelStatus is the short status shared by the Agents list and the
// single-agent header. warn marks a live clock that should take the attention
// color (retry or near provider limit).
func agentPanelStatus(s *swarm.State, m *swarm.Member, p swarm.AgentPresentation, a swarm.LiveActivity, approval bool, now time.Time) (status string, warn bool) {
	if approval {
		return "approval", false
	}
	if live, liveWarn := agentPanelLiveStatus(s, m, a, now); live != "" {
		return live, liveWarn
	}
	return agentShortPresentationStatus(p, false), false
}

// splitWarnedTail splits a warned panel status into its leading label and
// trailing clock so only the clock takes the attention color.
func splitWarnedTail(status string, warn bool) (text, clock string) {
	if !warn || status == "" {
		return status, ""
	}
	if idx := strings.LastIndexByte(status, ' '); idx >= 0 && idx+1 < len(status) {
		return status[:idx+1], status[idx+1:]
	}
	return "", status
}

func panelStatusMarkup(status, color string, warn bool) string {
	text, clock := splitWarnedTail(status, warn)
	return style.Styled(text, color, "") + style.Styled(clock, "active", "")
}
