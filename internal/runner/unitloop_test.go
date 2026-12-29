package runner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/madevara24/random-bs-go/internal/config"
	"github.com/madevara24/random-bs-go/internal/engine"
	"github.com/madevara24/random-bs-go/internal/notetask"
	"github.com/madevara24/random-bs-go/internal/testvault"
	"github.com/madevara24/random-bs-go/internal/vaultgit"
	"github.com/madevara24/random-bs-go/internal/worker"
)

// fakeUnitCodingEngine simulates a unit's coding session: every invocation
// makes one real commit on the current branch (so head_sha actually
// advances round to round, the same way a real fix commit would), edits
// the note-copy to append this unit's own `### <id>` Handoff entry (parsed
// out of buildUnitPrompt's own text -- a plain feedback-only resume prompt
// has no such marker, so those calls leave Handoff untouched, same as a
// real session wouldn't rewrite it mid-fix) and sets status: done, and
// returns a fresh, stable session_id every call -- resumeSessionID is
// never acted on besides being recorded, since there's no real session to
// actually resume here.
type fakeUnitCodingEngine struct {
	copyName string

	mu         sync.Mutex
	calls      int
	resumeSeen []string
}

func (f *fakeUnitCodingEngine) Name() string { return "fake-unit-coding" }

func (f *fakeUnitCodingEngine) BuildCommand(dir, prompt, resumeSessionID string) (*exec.Cmd, string) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.resumeSeen = append(f.resumeSeen, resumeSessionID)
	f.mu.Unlock()

	marker := filepath.Join(dir, ".fake-unit-calls")
	_ = os.WriteFile(marker, []byte(fmt.Sprintf("%d\n", n)), 0o644)
	_ = exec.Command("git", "-C", dir, "add", ".fake-unit-calls").Run()
	_ = exec.Command("git", "-C", dir, "commit", "-m", fmt.Sprintf("fake unit coding round %d", n)).Run()

	copyPath := filepath.Join(dir, f.copyName)
	if data, err := os.ReadFile(copyPath); err == nil {
		if note, err := notetask.Parse(data); err == nil {
			if id := extractUnitIDFromPrompt(prompt); id != "" && !strings.Contains(note.Handoff, "### "+id) {
				entry := fmt.Sprintf("### %s\n\nDid round %d of work.", id, n)
				if strings.TrimSpace(note.Handoff) == "" {
					note.Handoff = entry
				} else {
					note.Handoff = strings.TrimSpace(note.Handoff) + "\n\n" + entry
				}
				note.HasHandoff = true
			}
			note.Frontmatter.Status = "done"
			if out, err := note.Bytes(); err == nil {
				_ = os.WriteFile(copyPath, out, 0o644)
			}
		}
	}

	return exec.Command("true"), fmt.Sprintf("fake-unit-session-%d", n)
}

func (f *fakeUnitCodingEngine) ParseLine(line string, state *engine.RunState) {}

func (f *fakeUnitCodingEngine) ClassifyExit(waitErr error, stderrTail string, state engine.RunState) error {
	return waitErr
}

func (f *fakeUnitCodingEngine) BuildReviewCommand(dir, prompt string) *exec.Cmd { return exec.Command("true") }

func (f *fakeUnitCodingEngine) ParseReviewAnswer(stdout []byte) (string, error) { return "", nil }

func (f *fakeUnitCodingEngine) StartupTimeout() time.Duration { return 0 }

func (f *fakeUnitCodingEngine) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeUnitCodingEngine) resumeSessionsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resumeSeen...)
}

// extractUnitIDFromPrompt pulls the unit id out of buildUnitPrompt's own
// "one unit (`<id>`: ..." text -- "" if prompt isn't shaped that way (a
// plain feedback/verify-output resume prompt, which has no such marker).
func extractUnitIDFromPrompt(prompt string) string {
	const marker = "one unit (`"
	i := strings.Index(prompt, marker)
	if i == -1 {
		return ""
	}
	rest := prompt[i+len(marker):]
	j := strings.Index(rest, "`")
	if j == -1 {
		return ""
	}
	return rest[:j]
}

// fakeUnitReviewEngine scripts a fixed sequence of review verdicts --
// verdicts[i] answers the i-th call; the last entry repeats for any call
// beyond the end of the slice.
type fakeUnitReviewEngine struct {
	verdicts []string
	calls    atomic.Int32
}

func (f *fakeUnitReviewEngine) Name() string { return "fake-unit-review" }

func (f *fakeUnitReviewEngine) BuildCommand(dir, prompt, resumeSessionID string) (*exec.Cmd, string) {
	return exec.Command("true"), ""
}

func (f *fakeUnitReviewEngine) ParseLine(line string, state *engine.RunState) {}

func (f *fakeUnitReviewEngine) ClassifyExit(waitErr error, stderrTail string, state engine.RunState) error {
	return waitErr
}

func (f *fakeUnitReviewEngine) BuildReviewCommand(dir, prompt string) *exec.Cmd { return exec.Command("true") }

func (f *fakeUnitReviewEngine) ParseReviewAnswer(stdout []byte) (string, error) {
	i := int(f.calls.Add(1)) - 1
	if i >= len(f.verdicts) {
		i = len(f.verdicts) - 1
	}
	return f.verdicts[i], nil
}

func (f *fakeUnitReviewEngine) StartupTimeout() time.Duration { return 0 }

// fakeUnitFailingCodingEngine simulates a coding invocation that exits
// non-zero without ever writing the note-copy -- the live RBG-48 bug
// (TestUnitCodingErrorBlocks) this package's unit loop must now block on
// instead of stranding the task at in_progress.
type fakeUnitFailingCodingEngine struct{}

func (f *fakeUnitFailingCodingEngine) Name() string { return "fake-unit-coding-crash" }

func (f *fakeUnitFailingCodingEngine) BuildCommand(dir, prompt, resumeSessionID string) (*exec.Cmd, string) {
	return exec.Command("false"), ""
}

func (f *fakeUnitFailingCodingEngine) ParseLine(line string, state *engine.RunState) {}

func (f *fakeUnitFailingCodingEngine) ClassifyExit(waitErr error, stderrTail string, state engine.RunState) error {
	return waitErr
}

func (f *fakeUnitFailingCodingEngine) BuildReviewCommand(dir, prompt string) *exec.Cmd { return exec.Command("true") }

func (f *fakeUnitFailingCodingEngine) ParseReviewAnswer(stdout []byte) (string, error) { return "", nil }

func (f *fakeUnitFailingCodingEngine) StartupTimeout() time.Duration { return 0 }

// fakeUnitFailingCodingEngineWithStderr simulates a coding invocation that
// exits non-zero after writing multi-line stderr -- RBG-56's MNP-2 case,
// where the claude CLI read a prompt starting with "--- FAIL" as a flag
// and printed a multi-line usage error before exiting 1.
type fakeUnitFailingCodingEngineWithStderr struct{}

func (f *fakeUnitFailingCodingEngineWithStderr) Name() string { return "fake-unit-coding-crash-stderr" }

func (f *fakeUnitFailingCodingEngineWithStderr) BuildCommand(dir, prompt, resumeSessionID string) (*exec.Cmd, string) {
	return exec.Command("sh", "-c", "echo 'error: unknown option' 1>&2; echo 'second line of stderr' 1>&2; exit 1"), ""
}

func (f *fakeUnitFailingCodingEngineWithStderr) ParseLine(line string, state *engine.RunState) {}

func (f *fakeUnitFailingCodingEngineWithStderr) ClassifyExit(waitErr error, stderrTail string, state engine.RunState) error {
	return waitErr
}

func (f *fakeUnitFailingCodingEngineWithStderr) BuildReviewCommand(dir, prompt string) *exec.Cmd {
	return exec.Command("true")
}

func (f *fakeUnitFailingCodingEngineWithStderr) ParseReviewAnswer(stdout []byte) (string, error) {
	return "", nil
}

func (f *fakeUnitFailingCodingEngineWithStderr) StartupTimeout() time.Duration { return 0 }

// fakeUnitUsageLimitCodingEngine simulates a coding invocation that hits
// its usage limit -- ClassifyExit always reports engine.UsageLimitError
// regardless of the underlying process's own exit, same pattern as
// planner_test.go's fakeUsageLimitPlannerEngine.
type fakeUnitUsageLimitCodingEngine struct{}

func (f *fakeUnitUsageLimitCodingEngine) Name() string { return "fake-unit-coding-usagelimit" }

func (f *fakeUnitUsageLimitCodingEngine) BuildCommand(dir, prompt, resumeSessionID string) (*exec.Cmd, string) {
	return exec.Command("true"), ""
}

func (f *fakeUnitUsageLimitCodingEngine) ParseLine(line string, state *engine.RunState) {}

func (f *fakeUnitUsageLimitCodingEngine) ClassifyExit(waitErr error, stderrTail string, state engine.RunState) error {
	return &engine.UsageLimitError{}
}

func (f *fakeUnitUsageLimitCodingEngine) BuildReviewCommand(dir, prompt string) *exec.Cmd {
	return exec.Command("true")
}

func (f *fakeUnitUsageLimitCodingEngine) ParseReviewAnswer(stdout []byte) (string, error) {
	return "", nil
}

func (f *fakeUnitUsageLimitCodingEngine) StartupTimeout() time.Duration { return 0 }

// fakeUnitFailingReviewEngine simulates a review invocation that exits
// non-zero (the review CLI itself crashed, exactly as the Claude review of
// RBG-48's unit U2 did live on 2026-11-07) -- distinct from
// fakeUnitReviewEngine's scripted APPROVE/CONCERNS verdicts, which always
// run `true` and parse a canned answer.
type fakeUnitFailingReviewEngine struct{}

func (f *fakeUnitFailingReviewEngine) Name() string { return "fake-unit-review-crash" }

func (f *fakeUnitFailingReviewEngine) BuildCommand(dir, prompt, resumeSessionID string) (*exec.Cmd, string) {
	return exec.Command("true"), ""
}

func (f *fakeUnitFailingReviewEngine) ParseLine(line string, state *engine.RunState) {}

func (f *fakeUnitFailingReviewEngine) ClassifyExit(waitErr error, stderrTail string, state engine.RunState) error {
	return waitErr
}

func (f *fakeUnitFailingReviewEngine) BuildReviewCommand(dir, prompt string) *exec.Cmd { return exec.Command("false") }

func (f *fakeUnitFailingReviewEngine) ParseReviewAnswer(stdout []byte) (string, error) { return "", nil }

func (f *fakeUnitFailingReviewEngine) StartupTimeout() time.Duration { return 0 }

const unitLoopTestRepoKey = "phase6-test-repo"

func unitLoopRepoCfg() config.RepoConfig {
	return config.RepoConfig{Path: testTargetRepoPath, Remote: "local/phase6-test-repo", DefaultBranch: "main"}
}

// twoUnitPlan is a trivial two-unit plan whose verify commands always pass
// -- used by tests whose subject matter is the review/session loop, not
// verify itself.
const twoUnitPlan = "Two units.\n\n```yaml\n" +
	"- id: U1\n  title: Do part one\n  paths: [internal/foo.go]\n  accept: \"part one works\"\n  verify: \"true\"\n" +
	"- id: U2\n  title: Do part two\n  paths: [internal/bar.go]\n  depends_on: [U1]\n  accept: \"part two works\"\n  verify: \"true\"\n" +
	"```\n"

// oneUnitPlan is a single-unit plan, verify always passing.
const oneUnitPlan = "One unit.\n\n```yaml\n" +
	"- id: U1\n  title: Do the only part\n  paths: [internal/foo.go]\n  accept: \"it works\"\n  verify: \"true\"\n" +
	"```\n"

// seedUnitLoopNote seeds a fresh multi-unit task note (in_progress,
// multi_unit: true, the given Plan body and units: frontmatter) into the
// throwaway test vault, returning the synced Vault and the note's
// vault-relative path.
func seedUnitLoopNote(t *testing.T, slug, planBody string, units []notetask.UnitState, currentUnit string) (*vaultgit.Vault, string) {
	t.Helper()
	relPath := fmt.Sprintf("Tasks/%s.md", slug)

	v := vaultgit.New(testvault.Path, "master")
	if err := v.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}

	multiUnitTrue := true
	testvault.Seed(t, relPath, notetask.Frontmatter{
		Status: "in_progress", Repo: unitLoopTestRepoKey, Created: "2026-11-06",
		MultiUnit: &multiUnitTrue,
	}, "Trivial multi-unit task.")

	err := v.WriteNote(relPath, "test: seed plan+units "+slug, func(n *notetask.Note) error {
		n.HasPlan = true
		n.Plan = planBody
		n.Frontmatter.Units = units
		cur := currentUnit
		n.Frontmatter.CurrentUnit = &cur
		return nil
	})
	if err != nil {
		t.Fatalf("seeding plan+units: %v", err)
	}
	return v, relPath
}

// setupUnitLoopBranch creates and checks out the task branch runUnitLoop
// expects to already be sitting on (same contract as ProcessTask's own
// pullAndBranch call before it ever reaches processMultiUnit), returning
// that branch's starting commit SHA.
func setupUnitLoopBranch(t *testing.T, slug string) (branchName, startSHA string) {
	t.Helper()
	branchName = "task/" + slug
	cleanupTaskBranch(t, slug)
	if err := pullAndBranch(unitLoopRepoCfg(), branchName); err != nil {
		t.Fatalf("pullAndBranch: %v", err)
	}
	sha, err := gitRevParse(testTargetRepoPath, branchName)
	if err != nil {
		t.Fatalf("gitRevParse: %v", err)
	}
	return branchName, sha
}

// TestUnitLoopTwoUnitsHappyPath confirms a clean two-unit run: both units
// reach done, in plan order, and `## Handoff` accumulates "### U1" before
// "### U2".
func TestUnitLoopTwoUnitsHappyPath(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-happy-" + run

	units := []notetask.UnitState{
		{ID: "U1", Status: notetask.UnitStatusPending},
		{ID: "U2", Status: notetask.UnitStatusPending},
	}
	v, relPath := seedUnitLoopNote(t, slug, twoUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nfine."}}

	deps := Deps{Vault: v, Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()}}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	if err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err != nil {
		t.Fatalf("runUnitLoop: %v", err)
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	for _, u := range noteAfter.Frontmatter.Units {
		if u.Status != notetask.UnitStatusDone {
			t.Errorf("unit %q status = %q, want %q", u.ID, u.Status, notetask.UnitStatusDone)
		}
	}
	if noteAfter.Frontmatter.CurrentUnit != nil {
		t.Errorf("current_unit = %v, want nil", *noteAfter.Frontmatter.CurrentUnit)
	}
	i1 := strings.Index(noteAfter.Handoff, "### U1")
	i2 := strings.Index(noteAfter.Handoff, "### U2")
	if i1 == -1 || i2 == -1 || i1 > i2 {
		t.Errorf("Handoff = %q, want \"### U1\" before \"### U2\"", noteAfter.Handoff)
	}
}

// TestUnitLoopConcernsResumesSameSession confirms a CONCERNS verdict
// resumes the exact same coding session_id the unit's build round
// captured, counts one review round, and a following APPROVE finishes the
// unit.
func TestUnitLoopConcernsResumesSameSession(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-concerns-" + run

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: CONCERNS\n\nfix it.", "VERDICT: APPROVE\n\nfine now."}}

	deps := Deps{Vault: v, Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()}}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	reporter := &recordingReporter{}
	if err := runUnitLoop(deps, reporter, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err != nil {
		t.Fatalf("runUnitLoop: %v", err)
	}

	wantStages := []string{
		"unit U1 (1/1): building",
		"unit U1 (1/1): verify",
		"unit U1 (1/1): review round 1",
		"unit U1 (1/1): building",
		"unit U1 (1/1): verify",
		"unit U1 (1/1): review round 2",
	}
	if got := reporter.stagesSeen(); !reflect.DeepEqual(got, wantStages) {
		t.Errorf("reported stages = %v, want %v", got, wantStages)
	}

	resumes := codingEng.resumeSessionsSeen()
	if len(resumes) < 2 {
		t.Fatalf("coding engine saw %d calls, want at least 2 (fresh build + CONCERNS resume): %v", len(resumes), resumes)
	}
	const firstSession = "fake-unit-session-1"
	if resumes[1] != firstSession {
		t.Errorf("second coding call's resumeSessionID = %q, want %q (U1's own session_id from round 1)", resumes[1], firstSession)
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	u, ok := findUnitState(noteAfter.Frontmatter.Units, "U1")
	if !ok {
		t.Fatal("unit U1 missing from units after the loop")
	}
	if u.Status != notetask.UnitStatusDone {
		t.Errorf("unit U1 status = %q, want %q", u.Status, notetask.UnitStatusDone)
	}
	if u.ReviewRounds != 1 {
		t.Errorf("unit U1 review_rounds = %d, want 1", u.ReviewRounds)
	}
}

// TestUnitLoopVerifyFailureCountsRound confirms a failing verify command
// resumes the coding session with its output and counts one review round.
func TestUnitLoopVerifyFailureCountsRound(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-verifyfail-" + run

	// Passes only once the fake coding engine's own round counter (written
	// to .fake-unit-calls and committed every invocation) reaches 2 --
	// fails on the fresh build (round 1), passes after the verify-failure
	// resume (round 2).
	plan := "One unit.\n\n```yaml\n" +
		"- id: U1\n  title: Do the only part\n  paths: [internal/foo.go]\n  accept: \"it works\"\n" +
		"  verify: \"test $(cat .fake-unit-calls 2>/dev/null || echo 0) -ge 2\"\n" +
		"```\n"

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, plan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nfine."}}

	deps := Deps{Vault: v, Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()}}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	if err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err != nil {
		t.Fatalf("runUnitLoop: %v", err)
	}

	if got := codingEng.callCount(); got != 2 {
		t.Errorf("coding engine ran %d times, want 2 (fresh build + verify-failure resume)", got)
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	u, ok := findUnitState(noteAfter.Frontmatter.Units, "U1")
	if !ok {
		t.Fatal("unit U1 missing from units after the loop")
	}
	if u.ReviewRounds != 1 {
		t.Errorf("unit U1 review_rounds = %d, want 1 (one verify-failure round)", u.ReviewRounds)
	}
	if u.Status != notetask.UnitStatusDone {
		t.Errorf("unit U1 status = %q, want %q (verify passed on round 2, review approved)", u.Status, notetask.UnitStatusDone)
	}
}

// TestUnitLoopPerUnitCapBlocks confirms 3 straight CONCERNS verdicts block
// the task, preserve the branch's work, and alert naming the unit that hit
// the cap.
func TestUnitLoopPerUnitCapBlocks(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-cap-" + run

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{
		"VERDICT: CONCERNS\n\nfix 1.",
		"VERDICT: CONCERNS\n\nfix 2.",
		"VERDICT: CONCERNS\n\nfix 3.",
	}}

	var gotAlert *AlertPayload
	deps := Deps{
		Vault: v,
		Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
		OnBlocked: func(j worker.Job, payload AlertPayload) {
			gotAlert = &payload
		},
	}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng)
	if err == nil {
		t.Fatal("runUnitLoop returned nil error, want an error once the per-unit cap is hit")
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	if noteAfter.Frontmatter.Status != "blocked" {
		t.Errorf("status = %q, want %q", noteAfter.Frontmatter.Status, "blocked")
	}
	u, ok := findUnitState(noteAfter.Frontmatter.Units, "U1")
	if !ok {
		t.Fatal("unit U1 missing from units after the loop")
	}
	if u.Status != notetask.UnitStatusBlocked {
		t.Errorf("unit U1 status = %q, want %q", u.Status, notetask.UnitStatusBlocked)
	}

	if gotAlert == nil {
		t.Fatal("OnBlocked was never called")
	}
	if !strings.Contains(gotAlert.ExitErrText, "U1") {
		t.Errorf("alert ExitErrText = %q, want it to name unit U1", gotAlert.ExitErrText)
	}
	if gotAlert.PreserveErr != "" {
		t.Errorf("PreserveErr = %q, want the branch's work to have been preserved cleanly", gotAlert.PreserveErr)
	}
}

// TestUnitLoopTaskBudgetBlocks confirms the task-wide round budget
// (2 * len(units)) blocks a unit needing one more round even when that
// unit's own per-unit cap is nowhere close -- 4 rounds already spent
// across 2 units, a 5th (for either unit) exceeds the budget.
func TestUnitLoopTaskBudgetBlocks(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-budget-" + run

	units := []notetask.UnitState{
		{ID: "U1", Status: notetask.UnitStatusPending, ReviewRounds: 0},
		{ID: "U2", Status: notetask.UnitStatusDone, ReviewRounds: 4},
	}
	// U1's verify always fails, so its very first round would need a
	// second one -- the task budget (2*2=4, already fully spent by U2)
	// blocks it before a per-unit cap (3) ever would.
	failingPlan := "Two units.\n\n```yaml\n" +
		"- id: U1\n  title: Do part one\n  paths: [internal/foo.go]\n  accept: \"part one works\"\n  verify: \"false\"\n" +
		"- id: U2\n  title: Do part two\n  paths: [internal/bar.go]\n  depends_on: [U1]\n  accept: \"part two works\"\n  verify: \"true\"\n" +
		"```\n"
	v, relPath := seedUnitLoopNote(t, slug, failingPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nunused."}}

	var gotAlert *AlertPayload
	deps := Deps{
		Vault: v,
		Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
		OnBlocked: func(j worker.Job, payload AlertPayload) {
			gotAlert = &payload
		},
	}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng)
	if err == nil {
		t.Fatal("runUnitLoop returned nil error, want an error once the task budget is hit")
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	if noteAfter.Frontmatter.Status != "blocked" {
		t.Errorf("status = %q, want %q", noteAfter.Frontmatter.Status, "blocked")
	}
	if gotAlert == nil {
		t.Fatal("OnBlocked was never called")
	}
	if !strings.Contains(gotAlert.ExitErrText, "budget") {
		t.Errorf("alert ExitErrText = %q, want it to name the task-wide budget", gotAlert.ExitErrText)
	}
}

// TestUnitCodingErrorBlocks is RBG-49's fix for the live RBG-48 incident:
// a coding engine whose invocation itself fails (exits non-zero, never
// writes the note-copy) must block the task -- not bubble a bare error out
// of processMultiUnit and strand the note at in_progress with no alert.
// The unit's own status stays building, per RBG-49's resume rule: a later
// blocker_resolved re-enters the building branch and tries a fresh coding
// round, rather than skipping straight to a review that never happened.
func TestUnitCodingErrorBlocks(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-codingerr-" + run

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitFailingCodingEngine{}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nunused."}}

	var alertCalls int
	var gotAlert *AlertPayload
	deps := Deps{
		Vault: v,
		Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
		OnBlocked: func(j worker.Job, payload AlertPayload) {
			alertCalls++
			gotAlert = &payload
		},
	}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng)
	if err == nil {
		t.Fatal("runUnitLoop returned nil error, want an error after the coding invocation failed")
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	if noteAfter.Frontmatter.Status != "blocked" {
		t.Errorf("status = %q, want %q", noteAfter.Frontmatter.Status, "blocked")
	}
	u, ok := findUnitState(noteAfter.Frontmatter.Units, "U1")
	if !ok {
		t.Fatal("unit U1 missing from units after the loop")
	}
	if u.Status != notetask.UnitStatusBuilding {
		t.Errorf("unit U1 status = %q, want %q", u.Status, notetask.UnitStatusBuilding)
	}

	if alertCalls != 1 {
		t.Errorf("OnBlocked called %d times, want 1", alertCalls)
	}
	if gotAlert == nil {
		t.Fatal("OnBlocked was never called")
	}
	if gotAlert.PreserveErr != "" {
		t.Errorf("PreserveErr = %q, want the branch's work to have been preserved cleanly", gotAlert.PreserveErr)
	}

	// RBG-56: fakeUnitFailingCodingEngine's underlying process ("false")
	// never writes any stderr, so the reason must stay exactly today's
	// text, with no "- stderr:" suffix appended.
	wantReason := fmt.Sprintf("unit U1: coding engine %s invocation failed: exit status 1", codingEng.Name())
	if gotAlert.ExitErrText != wantReason {
		t.Errorf("ExitErrText = %q, want %q (empty stderr must leave the reason unchanged)", gotAlert.ExitErrText, wantReason)
	}
}

// TestUnitCodingErrorReasonIncludesStderrTail is RBG-56's fix for the live
// MNP-2 incident: a coding invocation that fails with the claude CLI's own
// multi-line stderr (e.g. "error: unknown option '--- FAIL: ...'" for a
// prompt that starts with a dash) must fold that text into the block
// reason, not just the bare exit status -- collapsed to one line so
// notetask.AppendRunnerLog never sees an embedded newline, and bounded so
// it can't blow up the reason's length.
func TestUnitCodingErrorReasonIncludesStderrTail(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-codingerr-stderr-" + run

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitFailingCodingEngineWithStderr{}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nunused."}}

	var gotAlert *AlertPayload
	deps := Deps{
		Vault: v,
		Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
		OnBlocked: func(j worker.Job, payload AlertPayload) {
			gotAlert = &payload
		},
	}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	if err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err == nil {
		t.Fatal("runUnitLoop returned nil error, want an error after the coding invocation failed")
	}
	if gotAlert == nil {
		t.Fatal("OnBlocked was never called")
	}

	reason := gotAlert.ExitErrText
	if strings.Contains(reason, "\n") {
		t.Errorf("ExitErrText = %q, contains a newline, want a single line", reason)
	}
	if !strings.Contains(reason, "error: unknown option") || !strings.Contains(reason, "second line of stderr") {
		t.Errorf("ExitErrText = %q, want it to contain the engine's own stderr text", reason)
	}
	if runes := []rune(reason); len(runes) > len("unit U1: coding engine fake-unit-coding-crash-stderr invocation failed: exit status 1 - stderr: ")+stderrTailMaxRunesInReason {
		t.Errorf("ExitErrText = %q (%d runes), exceeds the stderr-tail cap of %d runes plus the fixed prefix", reason, len(runes), stderrTailMaxRunesInReason)
	}
}

// TestUnitCodingUsageLimitReasonUnchanged pins RBG-56's compatibility
// requirement: a coding invocation that hits its usage limit must keep
// today's fixed reason text -- the stderr-tail change only touches the
// plain-invocation-failure branch, never the usage-limit one.
func TestUnitCodingUsageLimitReasonUnchanged(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-codingerr-usagelimit-" + run

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitUsageLimitCodingEngine{}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nunused."}}

	var gotAlert *AlertPayload
	deps := Deps{
		Vault: v,
		Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
		OnBlocked: func(j worker.Job, payload AlertPayload) {
			gotAlert = &payload
		},
	}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	if err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err == nil {
		t.Fatal("runUnitLoop returned nil error, want an error after the coding invocation hit its usage limit")
	}
	if gotAlert == nil {
		t.Fatal("OnBlocked was never called")
	}

	wantReason := fmt.Sprintf("unit U1: coding engine %s hit its usage limit", codingEng.Name())
	if gotAlert.ExitErrText != wantReason {
		t.Errorf("ExitErrText = %q, want %q (usage-limit reason must stay unchanged)", gotAlert.ExitErrText, wantReason)
	}
}

// TestUnitReviewErrorBlocks is RBG-49's fix for the exact failure seen live
// in RBG-48 on 2026-11-07: the Claude review of unit U2 exited with status
// 1, runUnitLoop returned that as a plain error, and the note was left
// in_progress with no alert and the unit's commits pushed nowhere. A review
// invocation that fails outright must block the task instead, leaving the
// unit's own status at review -- per RBG-49's resume rule, a later
// blocker_resolved re-enters this same case and runs a fresh review, never
// a coding round.
func TestUnitReviewErrorBlocks(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-reviewerr-" + run

	units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusPending}}
	v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
	branchName, _ := setupUnitLoopBranch(t, slug)

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitFailingReviewEngine{}

	var alertCalls int
	var gotAlert *AlertPayload
	deps := Deps{
		Vault: v,
		Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
		OnBlocked: func(j worker.Job, payload AlertPayload) {
			alertCalls++
			gotAlert = &payload
		},
	}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng)
	if err == nil {
		t.Fatal("runUnitLoop returned nil error, want an error after the review invocation failed")
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	if noteAfter.Frontmatter.Status != "blocked" {
		t.Errorf("status = %q, want %q", noteAfter.Frontmatter.Status, "blocked")
	}
	u, ok := findUnitState(noteAfter.Frontmatter.Units, "U1")
	if !ok {
		t.Fatal("unit U1 missing from units after the loop")
	}
	if u.Status != notetask.UnitStatusReview {
		t.Errorf("unit U1 status = %q, want %q", u.Status, notetask.UnitStatusReview)
	}

	if alertCalls != 1 {
		t.Errorf("OnBlocked called %d times, want 1", alertCalls)
	}
	if gotAlert == nil {
		t.Fatal("OnBlocked was never called")
	}
	if !strings.Contains(gotAlert.ExitErrText, "U1") {
		t.Errorf("alert ExitErrText = %q, want it to name unit U1", gotAlert.ExitErrText)
	}
	if gotAlert.PreserveErr != "" {
		t.Errorf("PreserveErr = %q, want the branch's work to have been preserved cleanly", gotAlert.PreserveErr)
	}
}

// TestUnitLoopErrorReturnsNeverLeaveInProgress is a table test over every
// kind of plain-error return RBG-49 converted into a block: a generic
// infrastructure failure (a vault write/read, a git command, a note-copy
// write) now routes through blockUnitTaskOnErr, forcing the unit's own
// status to blocked since there's no specific resumable state worth
// preserving there, and a verify command that can't even start routes
// through the same path rather than being retried as an ordinary verify
// failure. Every case must leave the note blocked, never in_progress.
func TestUnitLoopErrorReturnsNeverLeaveInProgress(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	cases := []struct {
		name  string
		label string
		err   error
	}{
		{"resolving base_sha", "resolving base_sha", fmt.Errorf("git rev-parse: exit status 128")},
		{"writing building status", "writing building status", fmt.Errorf("vault write: disk full")},
		{"writing note-copy", "writing note-copy", fmt.Errorf("open: permission denied")},
		{"writing coding round", "writing coding round", fmt.Errorf("vault write: disk full")},
		{"verify command failed to start", "verify", errVerifyStartFailed},
		{"writing done status", "writing done status", fmt.Errorf("vault write: disk full")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := fmt.Sprintf("%d", time.Now().UnixNano())
			slug := "unitloop-errreturn-" + run

			units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusBuilding}}
			v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
			branchName, _ := setupUnitLoopBranch(t, slug)

			var gotAlert *AlertPayload
			deps := Deps{
				Vault: v,
				Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
				OnBlocked: func(j worker.Job, payload AlertPayload) {
					gotAlert = &payload
				},
			}
			job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

			err := blockUnitTaskOnErr(deps, job, unitLoopRepoCfg(), branchName, "U1", "fake-unit-coding", tc.label, tc.err)
			if err == nil {
				t.Fatal("blockUnitTaskOnErr returned nil error, want a non-nil error")
			}

			noteAfter, err := v.ReadNote(relPath)
			if err != nil {
				t.Fatalf("reading note back: %v", err)
			}
			if noteAfter.Frontmatter.Status == "in_progress" {
				t.Errorf("status = %q, want never in_progress after a %s error", noteAfter.Frontmatter.Status, tc.name)
			}
			if noteAfter.Frontmatter.Status != "blocked" {
				t.Errorf("status = %q, want %q", noteAfter.Frontmatter.Status, "blocked")
			}
			if gotAlert == nil {
				t.Fatal("OnBlocked was never called")
			}
		})
	}
}

// TestUnitLoopResumeAtBuilding confirms a note left at U2 building with a
// session_id already recorded resumes that exact session, and U1 (already
// done) is never touched.
func TestUnitLoopResumeAtBuilding(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-resumebuilding-" + run

	branchName, startSHA := setupUnitLoopBranch(t, slug)

	units := []notetask.UnitState{
		{ID: "U1", Status: notetask.UnitStatusDone, BaseSHA: startSHA, HeadSHA: startSHA, SessionID: "sess-u1-done"},
		{ID: "U2", Status: notetask.UnitStatusBuilding, BaseSHA: startSHA, SessionID: "sess-u2-prior"},
	}
	v, relPath := seedUnitLoopNote(t, slug, twoUnitPlan, units, "U2")

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nfine."}}

	deps := Deps{Vault: v, Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()}}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	if err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err != nil {
		t.Fatalf("runUnitLoop: %v", err)
	}

	resumes := codingEng.resumeSessionsSeen()
	if len(resumes) == 0 {
		t.Fatal("coding engine was never called for U2")
	}
	if resumes[0] != "sess-u2-prior" {
		t.Errorf("first coding call's resumeSessionID = %q, want %q (U2's prior session_id)", resumes[0], "sess-u2-prior")
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	u1, _ := findUnitState(noteAfter.Frontmatter.Units, "U1")
	if u1.SessionID != "sess-u1-done" {
		t.Errorf("U1 session_id = %q, want it untouched (%q) -- U1 must never re-run", u1.SessionID, "sess-u1-done")
	}
	u2, _ := findUnitState(noteAfter.Frontmatter.Units, "U2")
	if u2.Status != notetask.UnitStatusDone {
		t.Errorf("U2 status = %q, want %q", u2.Status, notetask.UnitStatusDone)
	}
}

// TestUnitLoopResumeAtReview confirms a note left at U2 review re-reviews
// with no coding call at all.
func TestUnitLoopResumeAtReview(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	slug := "unitloop-resumereview-" + run

	branchName, startSHA := setupUnitLoopBranch(t, slug)

	units := []notetask.UnitState{
		{ID: "U1", Status: notetask.UnitStatusDone, BaseSHA: startSHA, HeadSHA: startSHA, SessionID: "sess-u1-done"},
		{ID: "U2", Status: notetask.UnitStatusReview, BaseSHA: startSHA, HeadSHA: startSHA, SessionID: "sess-u2-done"},
	}
	v, relPath := seedUnitLoopNote(t, slug, twoUnitPlan, units, "U2")

	codingEng := &fakeUnitCodingEngine{copyName: copyFileName(slug)}
	reviewEng := &fakeUnitReviewEngine{verdicts: []string{"VERDICT: APPROVE\n\nfine."}}

	deps := Deps{Vault: v, Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()}}
	job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

	if err := runUnitLoop(deps, noopReporter{}, job, unitLoopRepoCfg(), branchName, codingEng, reviewEng); err != nil {
		t.Fatalf("runUnitLoop: %v", err)
	}

	if got := codingEng.callCount(); got != 0 {
		t.Errorf("coding engine ran %d times, want 0 -- resuming at review must not make a coding call", got)
	}
	if got := reviewEng.calls.Load(); got != 1 {
		t.Errorf("review engine ran %d times, want 1", got)
	}

	noteAfter, err := v.ReadNote(relPath)
	if err != nil {
		t.Fatalf("reading note back: %v", err)
	}
	u2, ok := findUnitState(noteAfter.Frontmatter.Units, "U2")
	if !ok {
		t.Fatal("unit U2 missing from units after the loop")
	}
	if u2.Status != notetask.UnitStatusDone {
		t.Errorf("U2 status = %q, want %q", u2.Status, notetask.UnitStatusDone)
	}
	if noteAfter.Frontmatter.CurrentUnit != nil {
		t.Errorf("current_unit = %v, want nil once both units are done", *noteAfter.Frontmatter.CurrentUnit)
	}
}

// TestUnitVerifyTimeoutKillsChildren confirms a verify command that
// outlives its timeout has every descendant killed, not just the `sh`
// wrapper exec.CommandContext alone would reach. The verify command
// backgrounds one child and writes that child's own PID to a file, so the
// test can check for that exact PID afterward -- never find or kill
// processes by command-line pattern (`pgrep -f`, `pkill -f`, `killall`)
// here, or anywhere else: the runner passes this whole task note to the
// coding engine as a command-line argument, so any such pattern written
// into a test (or even this comment, which is why it never names one) also
// matches the builder's own process and would kill it -- confirmed live
// during this very task, see its Work Log.
func TestUnitVerifyTimeoutKillsChildren(t *testing.T) {
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "child.pid")

	_, err := runUnitVerify(tmp, fmt.Sprintf("sleep 300 & echo $! > %s; wait", pidFile), time.Second)
	if err == nil {
		t.Fatal("runUnitVerify returned nil error, want a timeout error")
	}

	pidData, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("reading child pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatalf("parsing child pid %q: %v", pidData, err)
	}

	// Give the SIGKILL a brief moment to actually land before checking.
	time.Sleep(200 * time.Millisecond)

	if killErr := syscall.Kill(pid, 0); killErr != syscall.ESRCH {
		t.Errorf("syscall.Kill(%d, 0) = %v, want ESRCH (child still running after the verify timeout)", pid, killErr)
	}
}

// TestBlockUnitTaskOpensBlocker pins the numbered-blocker contract for
// blockUnitTask's blocked write: "### Blocker 1" with the expected Cause
// line, payload.BlockerN, and " (Blocker 1)" in the resulting Discord
// message. Covers the three cause shapes this call site builds: a unit
// named in both the argument and the reason (no duplicate prefix), no unit
// id at all, and a mid-loop usage limit (which reuses
// handleCrashFallback's usage_limit cause and, being a "**paused**"
// message, carries no blocker clause in Discord).
func TestBlockUnitTaskOpensBlocker(t *testing.T) {
	testvault.SkipIfAbsent(t)
	t.Cleanup(testvault.Lock(t))

	resetAt := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name          string
		unitID        string
		scenario      Scenario
		reason        string
		usageLimit    *UsageLimitInfo
		engineName    string
		wantCause     string
		wantInDiscord bool
	}{
		{
			name:          "unit named",
			unitID:        "U1",
			scenario:      ScenarioUnitLoopBlocked,
			reason:        "unit U1: hit its per-unit review-round cap (3)",
			wantCause:     "unit_loop_blocked: unit U1: hit its per-unit review-round cap (3)",
			wantInDiscord: true,
		},
		{
			name:          "no unit id",
			unitID:        "",
			scenario:      ScenarioUnitLoopBlocked,
			reason:        "task hit its total review-round budget (4)",
			wantCause:     "unit_loop_blocked: task hit its total review-round budget (4)",
			wantInDiscord: true,
		},
		{
			name:          "usage limit",
			unitID:        "",
			scenario:      ScenarioUsageLimit,
			reason:        "unit U1: coding engine claude hit its usage limit",
			usageLimit:    &UsageLimitInfo{ResetsAt: &resetAt},
			engineName:    "claude",
			wantCause:     "usage_limit: claude, auto-resumes at 2026-11-10T15:00:00Z",
			wantInDiscord: false,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := fmt.Sprintf("%d-%d", time.Now().UnixNano(), i)
			slug := "unitblock-blocker-" + run

			units := []notetask.UnitState{{ID: "U1", Status: notetask.UnitStatusBuilding}}
			v, relPath := seedUnitLoopNote(t, slug, oneUnitPlan, units, "U1")
			branchName, _ := setupUnitLoopBranch(t, slug)

			var gotAlert *AlertPayload
			deps := Deps{
				Vault: v,
				Repos: map[string]config.RepoConfig{unitLoopTestRepoKey: unitLoopRepoCfg()},
				OnBlocked: func(j worker.Job, payload AlertPayload) {
					gotAlert = &payload
				},
			}
			job := worker.Job{NotePath: relPath, Repo: unitLoopTestRepoKey, Slug: slug}

			err := blockUnitTask(deps, job, unitLoopRepoCfg(), branchName, tc.unitID, tc.scenario, tc.reason, tc.usageLimit, tc.engineName)
			if err == nil {
				t.Fatal("blockUnitTask returned nil error, want a non-nil error")
			}
			if gotAlert == nil {
				t.Fatal("OnBlocked was never called")
			}
			if gotAlert.Scenario != tc.scenario {
				t.Errorf("alert scenario = %v, want %v", gotAlert.Scenario, tc.scenario)
			}
			assertNumberedBlocker(t, v, relPath, gotAlert, tc.wantCause, tc.wantInDiscord)
		})
	}
}

// TestSummarizeStderrTail exercises the helper runCodingRound uses to fold
// invokeEngine's stderr tail into a block reason directly -- whitespace
// collapsing, the rune cap, and that cutting at the cap never splits a
// multi-byte rune, independent of the slower runUnitLoop-level tests above.
func TestSummarizeStderrTail(t *testing.T) {
	if got := summarizeStderrTail("", 300); got != "" {
		t.Errorf("empty input: got %q, want \"\"", got)
	}
	if got := summarizeStderrTail("   \n\t  ", 300); got != "" {
		t.Errorf("all-whitespace input: got %q, want \"\"", got)
	}
	if got := summarizeStderrTail("line one\nline two\n\nline three", 300); got != "line one line two line three" {
		t.Errorf("whitespace collapsing: got %q, want %q", got, "line one line two line three")
	}

	long := strings.Repeat("é", 400) // multi-byte rune throughout, deliberately
	got := summarizeStderrTail(long, 300)
	gotRunes := []rune(got)
	if len(gotRunes) != 300 {
		t.Fatalf("len([]rune(got)) = %d, want 300", len(gotRunes))
	}
	if !strings.Contains(got, "é") || strings.ContainsRune(got, '�') {
		t.Errorf("got %q, want only intact 'é' runes (no mangled/replacement characters from a mid-rune cut)", got)
	}

	// "the end of that text": the cap keeps the tail, not the head.
	mixed := strings.Repeat("a", 310) + "TAIL"
	got = summarizeStderrTail(mixed, 300)
	if !strings.HasSuffix(got, "TAIL") {
		t.Errorf("got %q, want it to end with %q (cap keeps the end of the text)", got, "TAIL")
	}
}
