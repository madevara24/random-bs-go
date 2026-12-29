package engine

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestClaudeBuildCommandFreshArgv(t *testing.T) {
	cmd, preAssigned := NewClaude("").BuildCommand("/tmp/repo", "do the thing", "")
	if preAssigned != "" {
		t.Errorf("preAssignedSessionID = %q, want \"\" (claude never pre-assigns one)", preAssigned)
	}
	if cmd.Dir != "/tmp/repo" {
		t.Errorf("cmd.Dir = %q, want %q", cmd.Dir, "/tmp/repo")
	}
	want := []string{"claude", "-p", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions", "--", "do the thing"}
	if !equalArgs(cmd.Args, want) {
		t.Errorf("cmd.Args = %v, want %v", cmd.Args, want)
	}
}

func TestClaudeBuildCommandResumeArgv(t *testing.T) {
	cmd, preAssigned := NewClaude("/usr/local/bin/claude").BuildCommand("/tmp/repo", "continue", "sess-123")
	if preAssigned != "" {
		t.Errorf("preAssignedSessionID = %q, want \"\"", preAssigned)
	}
	want := []string{"/usr/local/bin/claude", "-p", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions", "--resume", "sess-123", "--", "continue"}
	if !equalArgs(cmd.Args, want) {
		t.Errorf("cmd.Args = %v, want %v", cmd.Args, want)
	}
}

func TestClaudeBuildReviewCommandArgv(t *testing.T) {
	cmd := NewClaude("").BuildReviewCommand("/tmp/repo", "review this")
	want := []string{"claude", "-p", "--output-format", "json", "--dangerously-skip-permissions", "--", "review this"}
	if !equalArgs(cmd.Args, want) {
		t.Errorf("cmd.Args = %v, want %v", cmd.Args, want)
	}
	if cmd.Dir != "/tmp/repo" {
		t.Errorf("cmd.Dir = %q, want %q", cmd.Dir, "/tmp/repo")
	}
}

// TestClaudeBuildCommandDashPromptIsLastArg pins RBG-56: a prompt that
// starts with "--- FAIL" (go test's own failure-output prefix, sent
// verbatim as the next prompt when a unit's verify command fails) must
// land after a literal "--" so the claude CLI never reads it as a flag.
func TestClaudeBuildCommandDashPromptIsLastArg(t *testing.T) {
	prompt := "--- FAIL: TestSomething (0.00s)\nsome output"
	for _, resumeSessionID := range []string{"", "sess-123"} {
		cmd, _ := NewClaude("").BuildCommand("/tmp/repo", prompt, resumeSessionID)
		args := cmd.Args
		if got := args[len(args)-1]; got != prompt {
			t.Errorf("resume=%q: last arg = %q, want prompt %q", resumeSessionID, got, prompt)
		}
		if got := args[len(args)-2]; got != "--" {
			t.Errorf("resume=%q: second-to-last arg = %q, want \"--\"", resumeSessionID, got)
		}
	}
}

// TestClaudeBuildReviewCommandDashPromptIsLastArg mirrors
// TestClaudeBuildCommandDashPromptIsLastArg for the review invocation.
func TestClaudeBuildReviewCommandDashPromptIsLastArg(t *testing.T) {
	prompt := "--- FAIL: TestSomething (0.00s)\nsome output"
	cmd := NewClaude("").BuildReviewCommand("/tmp/repo", prompt)
	args := cmd.Args
	if got := args[len(args)-1]; got != prompt {
		t.Errorf("last arg = %q, want prompt %q", got, prompt)
	}
	if got := args[len(args)-2]; got != "--" {
		t.Errorf("second-to-last arg = %q, want \"--\"", got)
	}
}

func TestClaudeParseLineCapturesSessionID(t *testing.T) {
	var state RunState
	NewClaude("").ParseLine(`{"type":"system","subtype":"init","session_id":"abc-123"}`, &state)
	if state.SessionID != "abc-123" {
		t.Errorf("SessionID = %q, want %q", state.SessionID, "abc-123")
	}
	if state.UsageLimitHit {
		t.Error("UsageLimitHit = true, want false for a plain init line")
	}
}

func TestClaudeParseLineRateLimitAllowedDoesNotTrip(t *testing.T) {
	var state RunState
	NewClaude("").ParseLine(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1791552000}}`, &state)
	if state.UsageLimitHit {
		t.Error("UsageLimitHit = true, want false for status \"allowed\"")
	}
}

// TestClaudeParseLineRateLimitAllowedWarningDoesNotTrip pins RBG-33 item
// 8: the production 2026-10-26 incident line -- "allowed_warning" at 90%
// utilization, several minutes ahead of the real "rejected" -- must not
// be counted as a hit, even though it's neither "" nor "allowed".
func TestClaudeParseLineRateLimitAllowedWarningDoesNotTrip(t *testing.T) {
	var state RunState
	NewClaude("").ParseLine(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1793020200,"rateLimitType":"five_hour","utilization":0.9,"isUsingOverage":false,"surpassedThreshold":0.9}}`, &state)
	if state.UsageLimitHit {
		t.Error("UsageLimitHit = true, want false for status \"allowed_warning\"")
	}
	if state.UsageLimitResetsAt != nil {
		t.Errorf("UsageLimitResetsAt = %v, want nil (not a hit, so no resetsAt captured)", state.UsageLimitResetsAt)
	}
}

func TestClaudeParseLineRateLimitRejectedTripsWithResetsAt(t *testing.T) {
	var state RunState
	NewClaude("").ParseLine(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1791552000}}`, &state)
	if !state.UsageLimitHit {
		t.Fatal("UsageLimitHit = false, want true for status \"rejected\"")
	}
	if state.UsageLimitResetsAt == nil || !state.UsageLimitResetsAt.Equal(time.Unix(1791552000, 0)) {
		t.Errorf("UsageLimitResetsAt = %v, want %v", state.UsageLimitResetsAt, time.Unix(1791552000, 0))
	}
}

func TestClaudeParseLineResultIsErrorAnd429TripsUsageLimit(t *testing.T) {
	var state RunState
	NewClaude("").ParseLine(`{"type":"result","is_error":true,"api_error_status":429}`, &state)
	if !state.UsageLimitHit {
		t.Error("UsageLimitHit = false, want true for is_error+429 result line")
	}
}

func TestClaudeClassifyExitUsageLimitStateWins(t *testing.T) {
	resetsAt := time.Unix(1791552000, 0)
	state := RunState{UsageLimitHit: true, UsageLimitResetsAt: &resetsAt}
	err := NewClaude("").ClassifyExit(nil, "", state)
	var usageLimitErr *UsageLimitError
	if !errors.As(err, &usageLimitErr) {
		t.Fatalf("ClassifyExit = %v, want a *UsageLimitError", err)
	}
	if usageLimitErr.ResetsAt == nil || !usageLimitErr.ResetsAt.Equal(resetsAt) {
		t.Errorf("ResetsAt = %v, want %v", usageLimitErr.ResetsAt, resetsAt)
	}
}

func TestClaudeClassifyExitStderrFallback(t *testing.T) {
	waitErr := errExit{}
	err := NewClaude("").ClassifyExit(waitErr, "Error: you've hit your session limit", RunState{})
	var usageLimitErr *UsageLimitError
	if !errors.As(err, &usageLimitErr) {
		t.Fatalf("ClassifyExit = %v, want a *UsageLimitError from the stderr fallback", err)
	}
	if usageLimitErr.ResetsAt != nil {
		t.Errorf("ResetsAt = %v, want nil (fallback has no structured resetsAt)", usageLimitErr.ResetsAt)
	}
}

func TestClaudeClassifyExitPlainErrorPassesThrough(t *testing.T) {
	waitErr := errExit{}
	err := NewClaude("").ClassifyExit(waitErr, "nothing usage-limit-shaped here", RunState{})
	if err != waitErr {
		t.Errorf("ClassifyExit = %v, want waitErr unchanged", err)
	}
}

func TestClaudeParseReviewAnswerExtractsResult(t *testing.T) {
	answer, err := NewClaude("").ParseReviewAnswer([]byte(`{"result":"VERDICT: APPROVE\n\nLooks fine."}`))
	if err != nil {
		t.Fatalf("ParseReviewAnswer: %v", err)
	}
	if !strings.HasPrefix(answer, "VERDICT: APPROVE") {
		t.Errorf("answer = %q, want it to start with VERDICT: APPROVE", answer)
	}
}

type errExit struct{}

func (errExit) Error() string { return "exit status 1" }

func equalArgs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
