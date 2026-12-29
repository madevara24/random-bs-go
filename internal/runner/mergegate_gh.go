package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/madevara24/random-bs-go/internal/engine"
)

// GhMergeGateOps is the real MergeGateOps: a fresh claude -p review
// session (no --resume, no vault access), gh run list for CI (Actions
// API, never gh pr checks --watch -- confirmed structurally broken, 403,
// per the bash design's own hard-won finding), and gh pr merge executed
// by the runner itself.
type GhMergeGateOps struct {
	RepoPath string

	// PRURL is the PR's own URL (the task note's real pr_url) -- every
	// `gh pr` call (view/comment/merge) is keyed off this, never a branch
	// name: the runner's own constructed branch name (see ProcessTask's
	// branchName in runner.go) is stable per task, but still only tracks
	// what the runner itself last fetched/checked out -- the PR's actual
	// head could have moved past that if a resumed session rebased or
	// reconciled it against the default branch (see
	// resumeReconciliationNotice) before this merge-gate loop ever ran.
	PRURL         string
	DefaultBranch string

	// CodingEngine is the engine ResumeWithFeedback resumes the original
	// coding session with -- nil defaults to the claude engine (see
	// codingEngine()). Must be the same engine that task actually coded
	// with; resuming a different engine's session_id means nothing to it.
	CodingEngine engine.Engine

	// ReviewEngine is the engine RunReview uses for the fresh (no
	// --resume) reviewer session -- resolved independently of
	// CodingEngine, see resolveReviewEngineName. nil defaults to the
	// claude engine (see reviewEngine()).
	ReviewEngine engine.Engine

	CodingSession string // the original coding session's session_id, to resume with feedback

	// ReviewTimeout bounds one review invocation -- a review session isn't
	// covered by the coding session's own idle watchdog, so it needs its
	// own bound against a hang. Defaults to 5 minutes if zero.
	ReviewTimeout time.Duration

	// IntegrationCheck, set only by the multi-unit finish path (see
	// multiunit.go's finishMultiUnitTask), swaps RunReview's prompt from
	// the whole-diff review every single-session task gets to
	// buildIntegrationPrompt's: the PR body, a `git diff --stat`, and
	// Handoff below -- never the full diff, which can be too large for one
	// review session to hold once several units' worth of changes are
	// combined into it. false (the default) leaves RunReview's behavior
	// byte-identical to before this field existed.
	IntegrationCheck bool

	// Handoff is the multi-unit task's full `## Handoff` text -- every
	// unit's own "what changed, interfaces later units rely on" entry,
	// concatenated in plan order. Only read when IntegrationCheck is true.
	Handoff string

	// headRef caches the PR's actual head branch name, resolved once from
	// PRURL via `gh pr view --json headRefName` -- needed anywhere a real
	// git ref is required (gh run list --branch, gitDiff), since PRURL
	// itself isn't a ref git or the Actions API understands.
	headRef string

	// reviewedSHA is the commit RunReview most recently confirmed matches
	// both origin/<branch> and the PR's own headRefOid -- overwritten each
	// round. WaitForCI only counts a `gh run list` row whose headSha equals
	// this, and Merge passes it to `--match-head-commit`, so CI and the
	// actual merge are always pinned to the exact commit that was reviewed,
	// never a newer or older one GitHub happens to report first.
	reviewedSHA string
}

func (g *GhMergeGateOps) reviewTimeout() time.Duration {
	if g.ReviewTimeout > 0 {
		return g.ReviewTimeout
	}
	return 5 * time.Minute
}

func (g *GhMergeGateOps) codingEngine() engine.Engine {
	if g.CodingEngine == nil {
		return engine.NewClaude("")
	}
	return g.CodingEngine
}

func (g *GhMergeGateOps) reviewEngine() engine.Engine {
	if g.ReviewEngine == nil {
		return engine.NewClaude("")
	}
	return g.ReviewEngine
}

func (g *GhMergeGateOps) runGh(args ...string) (string, error) {
	cmd := exec.Command("gh", args...)
	cmd.Dir = g.RepoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("gh %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// headBranch resolves and caches the PR's actual head branch name --
// resolved once per GhMergeGateOps (it's reused across every round of the
// same loop), so repeated calls across a round's RunReview+WaitForCI don't
// each pay for their own `gh pr view`.
func (g *GhMergeGateOps) headBranch() (string, error) {
	if g.headRef != "" {
		return g.headRef, nil
	}
	out, err := g.runGh("pr", "view", g.PRURL, "--json", "headRefName", "--jq", ".headRefName")
	if err != nil {
		return "", fmt.Errorf("resolving head branch for %s: %w", g.PRURL, err)
	}
	g.headRef = strings.TrimSpace(out)
	return g.headRef, nil
}

// verifiedReviewCommit fetches origin/<branch> fresh and returns its local
// head commit, but only once that commit matches the PR's own headRefOid
// per GitHub. The two can disagree when a resumed coding session committed
// a fix without pushing it (see unitCompletionContract -- unit sessions
// never push themselves) and PushHead's own push attempt was skipped or
// failed in a way that didn't stop the loop; reviewing (and later merging)
// whatever the mismatch leaves behind would mean the gate never actually
// looked at the commit GitHub thinks is the PR's head, or vice versa.
func (g *GhMergeGateOps) verifiedReviewCommit(branch string) (string, error) {
	fetchOut, err := exec.Command("git", "-C", g.RepoPath, "fetch", "origin", branch).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git fetch origin %s: %w\n%s", branch, err, fetchOut)
	}
	headOut, err := exec.Command("git", "-C", g.RepoPath, "rev-parse", "FETCH_HEAD").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse FETCH_HEAD (branch %s): %w\n%s", branch, err, headOut)
	}
	localHead := strings.TrimSpace(string(headOut))

	oidOut, err := g.runGh("pr", "view", g.PRURL, "--json", "headRefOid", "--jq", ".headRefOid")
	if err != nil {
		return "", fmt.Errorf("fetching PR head SHA: %w", err)
	}
	prHead := strings.TrimSpace(oidOut)

	if localHead != prHead {
		return "", fmt.Errorf("local head %s does not match PR head %s -- review not started", shortSHA(localHead), shortSHA(prHead))
	}
	return localHead, nil
}

// shortSHA mirrors git's own default abbreviation length, used only for
// human-readable error text -- never for comparison, which always uses the
// full SHA.
func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// RunReview implements MergeGateOps -- fetches the PR body, current diff,
// and (round 2+) the existing comment thread fresh on every call, so a
// later round genuinely sees whatever an earlier round's resumed coding
// session pushed, not a stale pre-fix snapshot.
func (g *GhMergeGateOps) RunReview(round int) (ReviewVerdict, string, error) {
	branch, err := g.headBranch()
	if err != nil {
		return "", "", fmt.Errorf("resolving head branch: %w", err)
	}

	// Pin down exactly which commit this round reviews, and confirm GitHub
	// agrees that's actually the PR's head, before spending anything on the
	// review itself -- see RBG-57's MNP-5 incident, where a fix that never
	// got pushed meant the local clone and GitHub's headRefOid disagreed,
	// and the gate went on to approve/merge a commit it never looked at.
	reviewedSHA, err := g.verifiedReviewCommit(branch)
	if err != nil {
		return "", "", err
	}
	g.reviewedSHA = reviewedSHA

	prBody, err := fetchPRBody(g.RepoPath, g.PRURL)
	if err != nil {
		return "", "", fmt.Errorf("fetching PR body: %w", err)
	}

	var verdict ReviewVerdict
	var feedback string
	if g.IntegrationCheck {
		diffStat, err := gitDiffStat(g.RepoPath, g.DefaultBranch, branch)
		if err != nil {
			return "", "", fmt.Errorf("fetching diff stat: %w", err)
		}
		verdict, feedback, err = reviewIntegrationOnce(g.reviewEngine(), g.RepoPath, g.reviewTimeout(), prBody, diffStat, g.Handoff)
		if err != nil {
			return "", "", err
		}
	} else {
		diff, err := gitDiff(g.RepoPath, g.DefaultBranch, branch)
		if err != nil {
			return "", "", fmt.Errorf("fetching diff: %w", err)
		}

		var priorComments string
		if round > 0 {
			// Best-effort -- reading the thread failing shouldn't block the
			// review itself, it just loses this round's "was my feedback
			// addressed" framing.
			priorComments, _ = fetchPRComments(g.RepoPath, g.PRURL)
		}

		verdict, feedback, err = reviewOnce(g.reviewEngine(), g.RepoPath, g.reviewTimeout(), round, prBody, diff, priorComments)
		if err != nil {
			return "", "", err
		}
	}

	// Post the verdict as a real PR comment -- best-effort: a comment-post
	// failure shouldn't fail the review itself (the verdict was still
	// genuinely reached), but is worth surfacing.
	if _, err := g.runGh("pr", "comment", g.PRURL, "--body", fmt.Sprintf("**Round %d review: %s**\n\n%s", round, verdict, feedback)); err != nil {
		fmt.Printf("[runner] mergegate: posting review comment failed (round %d): %v\n", round, err)
	}

	return verdict, feedback, nil
}

// reviewOnce is the actual review invocation + verdict parsing, pulled out
// of RunReview so it's directly testable with hand-built prBody/diff
// content (see TestRealReviewInvocation) without needing a real PR/gh
// state to fetch from. It's eng's other invocation, separate from
// invokeEngine -- claude's build uses --output-format json, not
// stream-json, so it never streams a rate_limit_event line and isn't
// covered by this task's usage-limit detection/pause (RBG-24, out of
// scope). A review session hitting the limit mid-loop would surface as a
// plain invocation error here, handled (or not) by whatever already calls
// RunReview, not by pause.State.
//
// The review timeout is enforced here, generic over eng: start the
// command eng builds, and kill it (not the whole process group -- a review
// session isn't expected to spawn the same kind of Bash-tool subshells a
// coding session's idle watchdog guards against) if it outlives timeout.
func reviewOnce(eng engine.Engine, repoPath string, timeout time.Duration, round int, prBody, diff, priorComments string) (ReviewVerdict, string, error) {
	prompt := buildReviewPrompt(round, prBody, diff, priorComments)
	return runReviewPrompt(eng, repoPath, timeout, prompt)
}

// reviewIntegrationOnce is reviewOnce's multi-unit counterpart: same
// invocation + verdict parsing, built from buildIntegrationPrompt's prompt
// instead of buildReviewPrompt's -- see GhMergeGateOps.IntegrationCheck.
func reviewIntegrationOnce(eng engine.Engine, repoPath string, timeout time.Duration, prBody, diffStat, handoff string) (ReviewVerdict, string, error) {
	prompt := buildIntegrationPrompt(prBody, diffStat, handoff)
	return runReviewPrompt(eng, repoPath, timeout, prompt)
}

// runReviewPrompt is reviewOnce/reviewIntegrationOnce's shared invocation
// body: start eng's review command with prompt, enforce timeout, and parse
// the verdict -- the actual mechanics, generic over whichever prompt the
// caller built.
func runReviewPrompt(eng engine.Engine, repoPath string, timeout time.Duration, prompt string) (ReviewVerdict, string, error) {
	cmd := eng.BuildReviewCommand(repoPath, prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", "", fmt.Errorf("starting review invocation: %w", err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case err := <-waitDone:
		if err != nil {
			return "", "", fmt.Errorf("review invocation: %w\n%s", err, stderr.String())
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-waitDone
		return "", "", fmt.Errorf("review invocation: timed out after %s", timeout)
	}

	answer, err := eng.ParseReviewAnswer(stdout.Bytes())
	if err != nil {
		return "", "", err
	}

	verdict, feedback := parseReviewVerdict(answer)
	return verdict, feedback, nil
}

// buildReviewPrompt asks for a specific, parseable format: a VERDICT line
// followed by feedback -- review sessions get the task's PR description
// and diff, never the task note or its copy (no vault access, no shared
// context with the coding session).
func buildReviewPrompt(round int, prBody, diff, priorComments string) string {
	var b strings.Builder
	if round > 0 {
		b.WriteString("This is a follow-up review round -- the coding session already attempted a fix based on your (or CI's) previous feedback. Check whether your own prior feedback below was actually addressed before deciding.\n\n")
		if priorComments != "" {
			b.WriteString("## Prior review comment thread\n\n")
			b.WriteString(priorComments)
			b.WriteString("\n\n")
		}
	}
	b.WriteString("You are reviewing a pull request as an independent reviewer. You have zero shared context with the session that wrote this code -- judge it purely on the PR description and diff below. Do not run any git/gh commands yourself; you are given everything you need.\n\n")
	b.WriteString("Respond with your verdict as the exact first line `VERDICT: APPROVE` or `VERDICT: CONCERNS`, followed by a blank line, then your reasoning (and, if CONCERNS, exactly what needs to change).\n\n")
	b.WriteString("## PR description\n\n")
	b.WriteString(prBody)
	b.WriteString("\n\n## Diff\n\n```diff\n")
	b.WriteString(diff)
	b.WriteString("\n```\n")
	return b.String()
}

// buildIntegrationPrompt is RunReview's prompt when IntegrationCheck is
// true: a multi-unit PR's diff can be too large for one review session to
// hold, so this carries the PR body, a `git diff --stat` (file-level shape
// only, never the full diff), and the task's full `## Handoff` -- every
// unit's own "what changed, interfaces later units rely on" note -- and
// asks the reviewer to run the repo's own test suite itself (nothing here
// does that for it) and judge whether the units fit together as a whole
// (interfaces, contracts, scope), not re-review each unit's code line by
// line -- that already happened once per unit, see unitreview.go's
// reviewUnit. Same VERDICT/feedback format as buildReviewPrompt, so
// parseReviewVerdict needs no changes to handle either.
func buildIntegrationPrompt(prBody, diffStat, handoff string) string {
	var b strings.Builder
	b.WriteString("You are reviewing a multi-unit pull request as an independent integration reviewer. Each unit's own diff was already reviewed on its own merits by a separate review session -- your job is judging whether the units fit together as a whole (interfaces, contracts, scope), not re-reviewing each unit's code line by line. The PR's diff is too large to include here in full, so you are given its shape (a diff stat) and the handoff each unit's coding session left for the next -- run this repository's own test suite yourself (nothing has run it for you) and judge the result together with the integration question. Do not run any git/gh commands beyond what you need to inspect the checked-out working tree; you are given everything else you need.\n\n")
	b.WriteString("Respond with your verdict as the exact first line `VERDICT: APPROVE` or `VERDICT: CONCERNS`, followed by a blank line, then your reasoning (and, if CONCERNS, exactly what needs to change).\n\n")
	b.WriteString("## PR description\n\n")
	b.WriteString(prBody)
	b.WriteString("\n\n## Diff stat\n\n```\n")
	b.WriteString(diffStat)
	b.WriteString("\n```\n\n## Handoff\n\n")
	b.WriteString(handoff)
	b.WriteString("\n")
	return b.String()
}

// parseReviewVerdict finds the first line starting with "VERDICT:"
// (case/whitespace insensitive) anywhere in text -- a reviewer that leads
// with other commentary before its verdict line must still be read
// correctly (RBG-52: three straight APPROVE verdicts were lost to this
// because the verdict wasn't the first line). If no such line exists, it
// falls back to judging the first line, same as before this function
// looked past it.
func parseReviewVerdict(text string) (ReviewVerdict, string) {
	trimmed := strings.TrimSpace(text)
	lines := strings.Split(trimmed, "\n")

	verdictIdx := 0
	for i, line := range lines {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "VERDICT:") {
			verdictIdx = i
			break
		}
	}

	verdictLine := strings.ToUpper(strings.TrimSpace(lines[verdictIdx]))
	feedback := trimmed
	if verdictIdx+1 < len(lines) {
		feedback = strings.TrimSpace(strings.Join(lines[verdictIdx+1:], "\n"))
	}
	if strings.Contains(verdictLine, "APPROVE") {
		return VerdictApprove, feedback
	}
	// Anything else (including a malformed/missing VERDICT line) is
	// treated as CONCERNS -- conservative default, never silently approve
	// on an unparseable response.
	return VerdictConcerns, feedback
}

// ciRun is the subset of `gh run list`'s JSON this package needs. HeadSHA
// is what lets WaitForCI tell a run for the reviewed commit apart from a
// run for whatever commit preceded it on the same branch.
type ciRun struct {
	DatabaseID int64  `json:"databaseId"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HeadSHA    string `json:"headSha"`
}

// hasCIWorkflows reports whether the local clone at repoPath has any
// GitHub Actions workflow files at all. Checked against the repo itself so
// this can never drift from what's actually configured.
func hasCIWorkflows(repoPath string) bool {
	for _, ext := range []string{"yml", "yaml"} {
		matches, _ := filepath.Glob(filepath.Join(repoPath, ".github", "workflows", "*."+ext))
		if len(matches) > 0 {
			return true
		}
	}
	return false
}

// ciRunListLimit is how many recent runs on the branch WaitForCI asks `gh
// run list` for -- enough that the reviewed commit's own run is still in
// the list even if GitHub reports a newer or older commit's run first
// (e.g. the window right after a push where the previous commit's run is
// still the most recent to finish).
const ciRunListLimit = 10

// WaitForCI implements MergeGateOps -- polls `gh run list` (Actions API)
// for a run matching the commit RunReview most recently confirmed as
// reviewed, until that run completes. Never uses `gh pr checks --watch`
// (the Checks API): confirmed structurally broken (403 Resource not
// accessible), not flaky, per the bash design's own hard-won finding.
//
// A completed, successful run for any other commit on the branch is
// ignored -- see RBG-57's MNP-5 incident, where the newest run at review
// time belonged to the commit before a just-pushed fix, and would have
// looked like a green light for a commit nobody reviewed.
//
// If the repo has no workflow files at all, there's nothing CI will ever
// report -- return success immediately instead of polling for 30 minutes.
func (g *GhMergeGateOps) WaitForCI() (string, string, error) {
	if !hasCIWorkflows(g.RepoPath) {
		return "success", "", nil
	}
	branch, err := g.headBranch()
	if err != nil {
		return "", "", fmt.Errorf("resolving head branch: %w", err)
	}
	deadline := time.Now().Add(30 * time.Minute)
	for {
		out, err := g.runGh("run", "list", "--branch", branch, "--json", "databaseId,status,conclusion,headSha", "--limit", fmt.Sprintf("%d", ciRunListLimit))
		if err != nil {
			return "", "", fmt.Errorf("gh run list: %w", err)
		}
		var runs []ciRun
		if err := json.Unmarshal([]byte(out), &runs); err != nil {
			return "", "", fmt.Errorf("parsing gh run list output: %w\n%s", err, out)
		}

		var run *ciRun
		for i := range runs {
			if runs[i].HeadSHA == g.reviewedSHA {
				run = &runs[i]
				break
			}
		}

		if run == nil || run.Status != "completed" {
			if time.Now().After(deadline) {
				return "", "", fmt.Errorf("no completed CI run for reviewed commit %s on branch %s within the wait window", shortSHA(g.reviewedSHA), branch)
			}
			time.Sleep(10 * time.Second)
			continue
		}
		if run.Conclusion == "success" {
			return run.Conclusion, "", nil
		}
		logOut, _ := g.runGh("run", "view", fmt.Sprintf("%d", run.DatabaseID), "--log-failed")
		return run.Conclusion, logOut, nil
	}
}

// Merge implements MergeGateOps -- --match-head-commit pins the merge to
// the exact commit RunReview last confirmed was reviewed, so GitHub itself
// refuses the merge if the PR's head moved again after that (e.g. another
// push landed between the last review and this call).
func (g *GhMergeGateOps) Merge() error {
	_, err := g.runGh("pr", "merge", g.PRURL, "--squash", "--match-head-commit", g.reviewedSHA)
	return err
}

// PRState implements MergeGateOps -- the PR's current GitHub state
// (OPEN, MERGED, CLOSED), re-fetched fresh on every call rather than
// cached like headBranch, since the whole point is noticing a change
// made after the loop started.
func (g *GhMergeGateOps) PRState() (string, error) {
	out, err := g.runGh("pr", "view", g.PRURL, "--json", "state", "--jq", ".state")
	if err != nil {
		return "", fmt.Errorf("checking PR state for %s: %w", g.PRURL, err)
	}
	return strings.TrimSpace(out), nil
}

// ResumeWithFeedback implements MergeGateOps -- resumes the *coding*
// session (not the review session, which is always fresh) with the
// review's CONCERNS or CI's failure text.
func (g *GhMergeGateOps) ResumeWithFeedback(text string) error {
	_, _, err := invokeEngine(g.codingEngine(), g.RepoPath, text, g.CodingSession, 15*time.Minute, nil)
	return err
}

// PushHead implements MergeGateOps -- a plain `git push` (never --force) of
// the PR's resolved head branch to origin, so whatever the just-resumed
// coding session committed is actually what the next round's RunReview/
// WaitForCI sees. A push with nothing new to send still returns nil (git
// itself treats that as success); a rejected push (e.g. origin has
// diverged) returns an error naming the branch and carrying git's own
// rejection message, same shape as runGitCommand's other callers in this
// package (see blockpreserve.go's preserveBlockedWork).
func (g *GhMergeGateOps) PushHead() error {
	branch, err := g.headBranch()
	if err != nil {
		return fmt.Errorf("resolving head branch: %w", err)
	}
	if err := runGitCommand(g.RepoPath, "push", "origin", branch); err != nil {
		return fmt.Errorf("pushing %s: %w", branch, err)
	}
	return nil
}

// AlertRoundLimitHit implements MergeGateOps.
func (g *GhMergeGateOps) AlertRoundLimitHit() {
	fmt.Printf("[runner] mergegate: hit round limit (%d) on PR %s without a clean merge\n", MaxMergeGateRounds, g.PRURL)
}

// fetchPRBody reads the PR description via `gh pr view` -- the review
// session's task summary: review sessions read the PR's own description,
// never the task note or its copy. Returns an error (caller falls back to
// the Work Log) if gh isn't functional here at all, e.g. a local-only
// disposable repo with no GitHub remote.
func fetchPRBody(repoPath, prURL string) (string, error) {
	cmd := exec.Command("gh", "pr", "view", prURL, "--json", "body", "--jq", ".body")
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("gh pr view %s: %w\n%s", prURL, err, out)
	}
	return string(out), nil
}

// fetchPRComments reads the PR's existing comment thread -- used from
// round 2+ so the reviewer can check whether its own prior feedback was
// actually addressed.
func fetchPRComments(repoPath, prURL string) (string, error) {
	cmd := exec.Command("gh", "pr", "view", prURL, "--json", "comments", "--jq", ".comments[].body")
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("gh pr view %s (comments): %w\n%s", prURL, err, out)
	}
	return string(out), nil
}

// gitDiff is the review session's other input -- the actual code change.
// Diffs against a freshly fetched origin/<branch>, never the local branch
// ref directly: by review time the runner's own local clone may never have
// checked the branch out, or may have since deleted/moved past it (e.g. a
// prior round's coding session left it behind), while the branch always
// still exists on origin as long as the PR is open.
func gitDiff(repoPath, base, branch string) (string, error) {
	if out, err := exec.Command("git", "-C", repoPath, "fetch", "origin", branch).CombinedOutput(); err != nil {
		return string(out), fmt.Errorf("git fetch origin %s: %w", branch, err)
	}
	out, err := exec.Command("git", "-C", repoPath, "diff", base+"...FETCH_HEAD").CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git diff %s...FETCH_HEAD (branch %s): %w", base, branch, err)
	}
	return string(out), nil
}

// gitDiffStat is gitDiff's --stat counterpart -- the integration review's
// one input besides the PR body and Handoff, deliberately never the full
// diff (see buildIntegrationPrompt).
func gitDiffStat(repoPath, base, branch string) (string, error) {
	if out, err := exec.Command("git", "-C", repoPath, "fetch", "origin", branch).CombinedOutput(); err != nil {
		return string(out), fmt.Errorf("git fetch origin %s: %w", branch, err)
	}
	out, err := exec.Command("git", "-C", repoPath, "diff", "--stat", base+"...FETCH_HEAD").CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git diff --stat %s...FETCH_HEAD (branch %s): %w", base, branch, err)
	}
	return string(out), nil
}
