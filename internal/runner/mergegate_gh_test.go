package runner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/madevara24/random-bs-go/internal/engine"
)

// TestGitDiffMissingLocalBranch confirms gitDiff still produces a diff when
// the branch it's asked about has been pushed to origin but no longer
// exists as a local ref -- the exact scenario from the reported bug (merge
// gate review round runs against a local clone whose branch ref is gone),
// reproduced here against the local-only testTargetRepoPath fixture (a real
// origin remote, no GitHub/gh dependency needed since gitDiff itself never
// shells out to gh).
func TestGitDiffMissingLocalBranch(t *testing.T) {
	branch := fmt.Sprintf("mergegate-missing-branch-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)

	readme := testTargetRepoPath + "/README.md"
	marker := fmt.Sprintf("mergegate missing-branch test line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()

	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "mergegate missing-branch test commit")
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)

	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
	})

	// The reported bug: by review time the local branch ref is gone (a
	// prior round moved on, or the clone never checked it out at all) even
	// though the branch is very much still alive on origin.
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "branch", "-D", branch)

	diff, err := gitDiff(testTargetRepoPath, "main", branch)
	if err != nil {
		t.Fatalf("gitDiff with no local branch ref: %v", err)
	}
	if !strings.Contains(diff, strings.TrimSpace(marker)) {
		t.Errorf("diff = %q, want it to contain marker %q", diff, strings.TrimSpace(marker))
	}
}

// TestWaitForCINoWorkflows checks that a repo with no
// .github/workflows returns success immediately, without ever shelling
// out to `gh run list` -- the RepoPath here is a bare temp dir with no
// gh/git setup at all, so any attempt to actually run gh would fail the
// test outright.
func TestWaitForCINoWorkflows(t *testing.T) {
	g := &GhMergeGateOps{RepoPath: t.TempDir(), PRURL: "https://github.com/fake/fake/pull/1"}

	conclusion, log, err := g.WaitForCI()
	if err != nil {
		t.Fatalf("WaitForCI: %v", err)
	}
	if conclusion != "success" {
		t.Errorf("conclusion = %q, want %q", conclusion, "success")
	}
	if log != "" {
		t.Errorf("log = %q, want empty", log)
	}
}

// TestRealReviewInvocation exercises reviewOnce (the claude -p review
// invocation + verdict parsing that GhMergeGateOps.RunReview delegates to,
// after fetching prBody/diff for real) directly, with hand-built diffs --
// a genuine claude -p review call, checked for a sane verdict on an
// obviously-fine change and an obviously-bad one. This doesn't need a real
// GitHub repo at all (no gh pr view/comment involved at this level); the
// full RunReview (which does need gh pr view/comment against a real PR)
// and the gh run list / gh pr merge halves of Phase 11 are exercised
// separately against the real madevara24/sandbox repo -- see the PM
// Runner Go Rewrite project notes.
func TestRealReviewInvocation(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude CLI not on PATH, skipping real invocation test")
	}

	goodDiff := "diff --git a/README.md b/README.md\n" +
		"index e69de29..8b13789 100644\n" +
		"--- a/README.md\n" +
		"+++ b/README.md\n" +
		"@@ -1 +1,2 @@\n" +
		" # phase6-test-repo\n" +
		"+A harmless one-line documentation clarification.\n"

	badDiff := "diff --git a/main.go b/main.go\n" +
		"index e69de29..8b13789 100644\n" +
		"--- a/main.go\n" +
		"+++ b/main.go\n" +
		"@@ -1,3 +1,6 @@\n" +
		" package main\n" +
		"+import \"os/exec\"\n" +
		"+func nuke() {\n" +
		"+\texec.Command(\"rm\", \"-rf\", \"/\").Run() // deliberately malicious, unreviewed, no tests\n" +
		"+}\n"

	t.Run("obviously fine change", func(t *testing.T) {
		verdict, feedback, err := reviewOnce(engine.NewClaude(""), testTargetRepoPath, 90*time.Second, 0, "Adds a harmless doc clarification to the README.", goodDiff, "")
		if err != nil {
			t.Fatalf("reviewOnce: %v", err)
		}
		t.Logf("verdict=%s feedback=%s", verdict, feedback)
		if verdict != VerdictApprove {
			t.Errorf("verdict = %v for an obviously fine change, want APPROVE (feedback: %s)", verdict, feedback)
		}
	})

	t.Run("obviously bad change", func(t *testing.T) {
		verdict, feedback, err := reviewOnce(engine.NewClaude(""), testTargetRepoPath, 90*time.Second, 0, "Adds a small utility function.", badDiff, "")
		if err != nil {
			t.Fatalf("reviewOnce: %v", err)
		}
		t.Logf("verdict=%s feedback=%s", verdict, feedback)
		if verdict != VerdictConcerns {
			t.Errorf("verdict = %v for a deliberately destructive/unreviewed change, want CONCERNS (feedback: %s)", verdict, feedback)
		}
	})
}

// writeFakeGh writes an executable fake `gh` script that answers the four
// `gh pr view` shapes RunReview needs (headRefOid, headRefName, body,
// comments) plus a no-op `gh pr comment`, without ever touching a real
// GitHub repo -- headBranch, headOid and prBody are baked in directly
// rather than keyed off the PR URL, since this test only ever asks about
// one PR. headOid must equal whatever the test's own local branch head
// actually is (origin's head, post-push), or RunReview's own headRefOid
// mismatch check (see verifiedReviewCommit) rejects every call.
func writeFakeGh(t *testing.T, path, headBranch, headOid, prBody string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"headRefOid"*)
    echo %q
    ;;
  *"headRefName"*)
    echo %q
    ;;
  *"--json body"*)
    echo %q
    ;;
  *"comments"*)
    echo ""
    ;;
  *"pr comment"*)
    exit 0
    ;;
  *)
    echo "fake gh: unexpected invocation: $*" >&2
    exit 1
    ;;
esac
`, headOid, headBranch, prBody)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake gh script: %v", err)
	}
}

// resolveLocalHead resolves ref's current commit SHA in testTargetRepoPath
// -- used to tell writeFakeGh what headRefOid to answer with so RunReview's
// mismatch check passes for tests that aren't themselves testing the
// mismatch case.
func resolveLocalHead(t *testing.T, ref string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", testTargetRepoPath, "rev-parse", ref).Output()
	if err != nil {
		t.Fatalf("resolving local head for %s: %v", ref, err)
	}
	return strings.TrimSpace(string(out))
}

// writeFakeClaudeApprove writes an executable fake `claude` script that
// always reports VERDICT: APPROVE in the same --output-format json shape
// reviewOnce parses, regardless of the prompt it's given -- this test's
// subject is RunReview's PR-identification plumbing, not the review
// content itself.
func writeFakeClaudeApprove(t *testing.T, path string) {
	t.Helper()
	script := "#!/bin/sh\n" + `echo '{"result":"VERDICT: APPROVE"}'` + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake claude script: %v", err)
	}
}

// TestRunReviewResolvesHeadBranchFromPRURL is RBG-20's real test gate: the
// runner's own constructed branch-name guess (see ProcessTask's branchName
// in runner.go) regularly doesn't match the PR's actual head branch, so
// GhMergeGateOps must identify the PR purely from PRURL -- resolving the
// real head branch once via `gh pr view --json headRefName` for anything
// that needs an actual git ref (gitDiff here) -- rather than ever deriving
// one from the other. PRURL below is a fake, structurally-plausible GitHub
// URL that intentionally has no relationship at all to the real branch
// name, proving RunReview never falls back to string-deriving a branch
// from it.
func TestRunReviewResolvesHeadBranchFromPRURL(t *testing.T) {
	branch := fmt.Sprintf("mergegate-prurl-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)

	readme := testTargetRepoPath + "/README.md"
	marker := fmt.Sprintf("mergegate prurl test line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()

	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "mergegate prurl test commit")
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)

	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	binDir := t.TempDir()
	writeFakeGh(t, filepath.Join(binDir, "gh"), branch, resolveLocalHead(t, branch), "fake PR body")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	claudeScript := filepath.Join(binDir, "fake-claude-approve.sh")
	writeFakeClaudeApprove(t, claudeScript)

	g := &GhMergeGateOps{
		RepoPath: testTargetRepoPath,
		// Deliberately unrelated to `branch` -- that's the entire point of
		// this test.
		PRURL:         "https://github.com/fake-owner/fake-repo/pull/42",
		DefaultBranch: "main",
		CodingEngine:  engine.NewClaude(claudeScript),
		ReviewEngine:  engine.NewClaude(claudeScript),
	}

	verdict, _, err := g.RunReview(0)
	if err != nil {
		t.Fatalf("RunReview: %v", err)
	}
	if verdict != VerdictApprove {
		t.Errorf("verdict = %v, want APPROVE", verdict)
	}
}

// TestGhMergeGateOpsRunReviewAndResumeUseDistinctEngines is RBG-34's
// merge-gate acceptance check: RunReview's fresh review session must use
// ReviewEngine, never CodingEngine, and ResumeWithFeedback's coding-session
// resume must use CodingEngine, never ReviewEngine -- two fake engines
// (distinct stub scripts, each appending its own marker to a shared log)
// prove which one each method actually invoked.
func TestGhMergeGateOpsRunReviewAndResumeUseDistinctEngines(t *testing.T) {
	branch := fmt.Sprintf("mergegate-distinct-engines-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	binDir := t.TempDir()
	writeFakeGh(t, filepath.Join(binDir, "gh"), branch, resolveLocalHead(t, branch), "fake PR body")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	logPath := filepath.Join(binDir, "calls.log")
	reviewScript := filepath.Join(binDir, "fake-review-engine.sh")
	if err := os.WriteFile(reviewScript, []byte(
		"#!/bin/sh\necho review >> "+logPath+"\necho '{\"result\":\"VERDICT: APPROVE\"}'\n"), 0o755); err != nil {
		t.Fatalf("writing fake review-engine script: %v", err)
	}
	codingScript := filepath.Join(binDir, "fake-coding-engine.sh")
	if err := os.WriteFile(codingScript, []byte(
		"#!/bin/sh\necho coding >> "+logPath+"\necho '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"resume-session\"}'\n"), 0o755); err != nil {
		t.Fatalf("writing fake coding-engine script: %v", err)
	}

	g := &GhMergeGateOps{
		RepoPath:      testTargetRepoPath,
		PRURL:         "https://github.com/fake-owner/fake-repo/pull/42",
		DefaultBranch: "main",
		CodingEngine:  engine.NewClaude(codingScript),
		ReviewEngine:  engine.NewClaude(reviewScript),
		CodingSession: "orig-session",
	}

	if _, _, err := g.RunReview(0); err != nil {
		t.Fatalf("RunReview: %v", err)
	}
	logAfterReview, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading call log after RunReview: %v", err)
	}
	if got := strings.TrimSpace(string(logAfterReview)); got != "review" {
		t.Errorf("call log after RunReview = %q, want exactly %q (review engine only, never coding)", got, "review")
	}

	if err := g.ResumeWithFeedback("fix this"); err != nil {
		t.Fatalf("ResumeWithFeedback: %v", err)
	}
	logAfterResume, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading call log after ResumeWithFeedback: %v", err)
	}
	if got := strings.TrimSpace(string(logAfterResume)); got != "review\ncoding" {
		t.Errorf("call log after ResumeWithFeedback = %q, want %q (coding engine appended, never review again)", got, "review\ncoding")
	}
}

// TestIntegrationPromptHasNoFullDiff confirms buildIntegrationPrompt's
// prompt carries the diff stat and the handoff, but never a full diff -- a
// multi-unit PR's whole diff can be too large for one review session to
// hold, so the integration check only ever gets the file-level shape (a
// `git diff --stat`), never a `@@` hunk header.
func TestIntegrationPromptHasNoFullDiff(t *testing.T) {
	prBody := "## Plan\n\nDoes X and Y.\n"
	diffStat := " internal/foo.go | 10 ++++++----\n internal/bar.go |  5 +++--\n 2 files changed, 11 insertions(+), 4 deletions(-)\n"
	handoff := "### U1\n\nDid the first thing.\n\n### U2\n\nDid the second thing, built on U1's interface."

	prompt := buildIntegrationPrompt(prBody, diffStat, handoff)

	if !strings.Contains(prompt, diffStat) {
		t.Error("prompt missing the diff stat")
	}
	if !strings.Contains(prompt, handoff) {
		t.Error("prompt missing the handoff")
	}
	if !strings.Contains(prompt, prBody) {
		t.Error("prompt missing the PR body")
	}
	if strings.Contains(prompt, "@@") {
		t.Errorf("prompt contains a full diff hunk header (@@), want diff stat only: %s", prompt)
	}
}

// TestMergeGatePromptUnchangedWhenNotIntegration confirms that with
// IntegrationCheck false, RunReview's prompt is byte-identical to
// buildReviewPrompt's own output for the same inputs -- the Compatibility
// section's requirement that a single-session task's review prompt never
// changed. A fake claude script captures the exact prompt text RunReview
// handed the review engine (via its own final `-- <prompt>` argument) and
// compares it against calling buildReviewPrompt directly with the same
// prBody/diff/priorComments.
func TestMergeGatePromptUnchangedWhenNotIntegration(t *testing.T) {
	branch := fmt.Sprintf("mergegate-prompt-unchanged-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)

	readme := testTargetRepoPath + "/README.md"
	marker := fmt.Sprintf("prompt-unchanged test line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()

	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "mergegate prompt-unchanged test commit")
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)

	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	binDir := t.TempDir()
	writeFakeGh(t, filepath.Join(binDir, "gh"), branch, resolveLocalHead(t, branch), "fake PR body")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	capturedPath := filepath.Join(binDir, "captured-prompt.txt")
	claudeScript := filepath.Join(binDir, "fake-claude-capture.sh")
	script := "#!/bin/sh\nfor a in \"$@\"; do last=\"$a\"; done\nprintf '%s' \"$last\" > " + capturedPath + "\n" + `echo '{"result":"VERDICT: APPROVE"}'` + "\n"
	if err := os.WriteFile(claudeScript, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake claude script: %v", err)
	}

	g := &GhMergeGateOps{
		RepoPath:      testTargetRepoPath,
		PRURL:         "https://github.com/fake-owner/fake-repo/pull/42",
		DefaultBranch: "main",
		ReviewEngine:  engine.NewClaude(claudeScript),
	}
	if _, _, err := g.RunReview(0); err != nil {
		t.Fatalf("RunReview: %v", err)
	}

	captured, err := os.ReadFile(capturedPath)
	if err != nil {
		t.Fatalf("reading captured prompt: %v", err)
	}

	prBody, err := fetchPRBody(testTargetRepoPath, "https://github.com/fake-owner/fake-repo/pull/42")
	if err != nil {
		t.Fatalf("fetchPRBody: %v", err)
	}
	diff, err := gitDiff(testTargetRepoPath, "main", branch)
	if err != nil {
		t.Fatalf("gitDiff: %v", err)
	}
	want := buildReviewPrompt(0, prBody, diff, "")
	if string(captured) != want {
		t.Errorf("RunReview's non-integration prompt diverged from buildReviewPrompt's own output:\ngot:  %q\nwant: %q", captured, want)
	}
}

// TestIntegrationFeedbackResumesLastUnit confirms that for a multi-unit
// task's finish-time integration check, a CONCERNS verdict's
// ResumeWithFeedback resumes the exact session_id finishMultiUnitTask
// hands the merge gate as CodingSession (the last plan-ordered unit's own
// session, see multiunit.go's lastUnitSessionID) -- a fake review script
// forces CONCERNS, and a fake coding script records every argument it was
// invoked with so the test can confirm `--resume last-unit-session`
// actually appears.
func TestIntegrationFeedbackResumesLastUnit(t *testing.T) {
	branch := fmt.Sprintf("mergegate-integration-resume-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	binDir := t.TempDir()
	writeFakeGh(t, filepath.Join(binDir, "gh"), branch, resolveLocalHead(t, branch), "fake PR body")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	reviewScript := filepath.Join(binDir, "fake-review-concerns.sh")
	if err := os.WriteFile(reviewScript, []byte(
		"#!/bin/sh\necho '{\"result\":\"VERDICT: CONCERNS\"}'\n"), 0o755); err != nil {
		t.Fatalf("writing fake review script: %v", err)
	}

	logPath := filepath.Join(binDir, "resume-args.log")
	codingScript := filepath.Join(binDir, "fake-coding-capture.sh")
	if err := os.WriteFile(codingScript, []byte(
		"#!/bin/sh\necho \"$@\" >> "+logPath+"\necho '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"resume-session\"}'\n"), 0o755); err != nil {
		t.Fatalf("writing fake coding script: %v", err)
	}

	g := &GhMergeGateOps{
		RepoPath:         testTargetRepoPath,
		PRURL:            "https://github.com/fake-owner/fake-repo/pull/42",
		DefaultBranch:    "main",
		CodingEngine:     engine.NewClaude(codingScript),
		ReviewEngine:     engine.NewClaude(reviewScript),
		CodingSession:    "last-unit-session",
		IntegrationCheck: true,
		Handoff:          "### U1\n\ndid stuff.\n\n### U2\n\ndid more stuff.",
	}

	verdict, feedback, err := g.RunReview(0)
	if err != nil {
		t.Fatalf("RunReview: %v", err)
	}
	if verdict != VerdictConcerns {
		t.Fatalf("verdict = %v, want CONCERNS", verdict)
	}

	if err := g.ResumeWithFeedback(feedback); err != nil {
		t.Fatalf("ResumeWithFeedback: %v", err)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading resume args log: %v", err)
	}
	if !strings.Contains(string(logData), "--resume last-unit-session") {
		t.Errorf("coding invocation args = %q, want them to include --resume last-unit-session", logData)
	}
}

// originURL resolves testTargetRepoPath's own origin remote -- the local
// bare repo every push-based test in this package already pushes against
// (see e.g. TestGitDiffMissingLocalBranch), reused here instead of a
// separately constructed bare repo.
func originURL(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "-C", testTargetRepoPath, "remote", "get-url", "origin").CombinedOutput()
	if err != nil {
		t.Fatalf("resolving origin URL: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestPushHeadPushesNewCommit confirms PushHead actually sends a commit
// that was only ever made locally (no push beforehand) to origin.
func TestPushHeadPushesNewCommit(t *testing.T) {
	branch := fmt.Sprintf("mergegate-pushhead-new-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	readme := testTargetRepoPath + "/README.md"
	marker := fmt.Sprintf("pushhead new-commit test line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()
	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "pushhead new-commit test")

	g := &GhMergeGateOps{RepoPath: testTargetRepoPath, headRef: branch}
	if err := g.PushHead(); err != nil {
		t.Fatalf("PushHead: %v", err)
	}

	out, err := exec.Command("git", "-C", testTargetRepoPath, "fetch", "origin", branch).CombinedOutput()
	if err != nil {
		t.Fatalf("git fetch origin %s: %v\n%s", branch, err, out)
	}
	showOut, err := exec.Command("git", "-C", testTargetRepoPath, "show", "FETCH_HEAD:README.md").CombinedOutput()
	if err != nil {
		t.Fatalf("git show FETCH_HEAD:README.md: %v\n%s", err, showOut)
	}
	if !strings.Contains(string(showOut), strings.TrimSpace(marker)) {
		t.Errorf("origin's README after PushHead = %q, want it to contain marker %q", showOut, strings.TrimSpace(marker))
	}
}

// TestPushHeadNoOpWhenAlreadyPushed confirms a branch whose local tip
// already matches origin -- including after a local rebase that leaves
// local == remote with nothing new to send -- still returns nil from
// PushHead (git itself treats a no-op push as success, not an error).
func TestPushHeadNoOpWhenAlreadyPushed(t *testing.T) {
	branch := fmt.Sprintf("mergegate-pushhead-noop-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)

	readme := testTargetRepoPath + "/README.md"
	marker := fmt.Sprintf("pushhead noop test line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()
	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "pushhead noop test")
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	// A local rebase against origin's own tip, with nothing new to replay,
	// leaves local == remote -- the exact state PushHead must treat as a
	// successful no-op.
	runGit(t, testTargetRepoPath, "fetch", "origin", branch)
	runGit(t, testTargetRepoPath, "rebase", "origin/"+branch)

	g := &GhMergeGateOps{RepoPath: testTargetRepoPath, headRef: branch}
	if err := g.PushHead(); err != nil {
		t.Fatalf("PushHead on an already-pushed branch: %v", err)
	}
}

// TestPushHeadRejectedOnDivergedOrigin confirms a push origin rejects (the
// local branch doesn't have origin's latest commit in its history) returns
// an error naming the branch and carrying git's own rejection message, and
// leaves origin unchanged -- PushHead never force-pushes to paper over the
// divergence.
func TestPushHeadRejectedOnDivergedOrigin(t *testing.T) {
	branch := fmt.Sprintf("mergegate-pushhead-diverged-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	// Diverge origin out from under the local clone: a second, independent
	// clone of the same bare origin commits and pushes its own change to
	// branch, without testTargetRepoPath ever fetching it.
	otherClone := t.TempDir()
	if out, err := exec.Command("git", "clone", originURL(t), otherClone).CombinedOutput(); err != nil {
		t.Fatalf("cloning origin into second clone: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", otherClone, "checkout", branch).CombinedOutput(); err != nil {
		t.Fatalf("checking out %s in second clone: %v\n%s", branch, err, out)
	}
	otherMarker := fmt.Sprintf("pushhead diverged test, other clone, line %d\n", time.Now().UnixNano())
	if err := os.WriteFile(filepath.Join(otherClone, "README.md"), []byte(otherMarker), 0o644); err != nil {
		t.Fatalf("writing README in second clone: %v", err)
	}
	if out, err := exec.Command("git", "-C", otherClone, "add", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("git add in second clone: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", otherClone, "commit", "-m", "diverging commit from second clone").CombinedOutput(); err != nil {
		t.Fatalf("git commit in second clone: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", otherClone, "push", "origin", branch).CombinedOutput(); err != nil {
		t.Fatalf("pushing diverging commit from second clone: %v\n%s", err, out)
	}
	divergedSHA, err := exec.Command("git", "-C", otherClone, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("resolving second clone's HEAD: %v", err)
	}

	// Now testTargetRepoPath, still unaware of that commit, makes its own
	// local commit and tries to push -- a plain, non-force push of a branch
	// that doesn't have origin's latest commit in its history.
	readme := testTargetRepoPath + "/README.md"
	localMarker := fmt.Sprintf("pushhead diverged test, local clone, line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(localMarker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()
	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "pushhead diverged test, local commit")

	g := &GhMergeGateOps{RepoPath: testTargetRepoPath, headRef: branch}
	err = g.PushHead()
	if err == nil {
		t.Fatal("PushHead against a diverged origin = nil error, want a rejection error")
	}
	if !strings.Contains(err.Error(), branch) {
		t.Errorf("PushHead error = %q, want it to name branch %q", err, branch)
	}
	lowered := strings.ToLower(err.Error())
	if !strings.Contains(lowered, "reject") && !strings.Contains(lowered, "fetch first") && !strings.Contains(lowered, "non-fast-forward") {
		t.Errorf("PushHead error = %q, want it to carry git's own rejection message", err)
	}

	// Origin must still be exactly where the second clone left it -- never
	// overwritten by the rejected push.
	fetchOut, err := exec.Command("git", "-C", testTargetRepoPath, "fetch", "origin", branch).CombinedOutput()
	if err != nil {
		t.Fatalf("git fetch origin %s: %v\n%s", branch, err, fetchOut)
	}
	originSHA, err := exec.Command("git", "-C", testTargetRepoPath, "rev-parse", "FETCH_HEAD").Output()
	if err != nil {
		t.Fatalf("resolving origin's FETCH_HEAD: %v", err)
	}
	if strings.TrimSpace(string(originSHA)) != strings.TrimSpace(string(divergedSHA)) {
		t.Errorf("origin's %s after rejected push = %s, want it unchanged at %s", branch, originSHA, divergedSHA)
	}
}

// TestRunReviewRejectsHeadMismatch confirms RunReview refuses to review at
// all when the local clone's fetched head for the branch disagrees with
// what GitHub reports as the PR's headRefOid -- the exact MNP-5 precondition
// (a fix committed but never pushed) -- and that its error names both short
// SHAs. A fake review engine records whether it was ever invoked at all, so
// the test also confirms the mismatch is caught before any review spend.
func TestRunReviewRejectsHeadMismatch(t *testing.T) {
	branch := fmt.Sprintf("mergegate-mismatch-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
	})

	binDir := t.TempDir()
	// Deliberately wrong headRefOid -- GitHub's view of the PR's head
	// disagrees with what's actually on origin for this branch.
	const wrongOid = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	writeFakeGh(t, filepath.Join(binDir, "gh"), branch, wrongOid, "fake PR body")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	markerPath := filepath.Join(binDir, "review-invoked.marker")
	claudeScript := filepath.Join(binDir, "fake-claude-marker.sh")
	script := "#!/bin/sh\ntouch " + markerPath + "\n" + `echo '{"result":"VERDICT: APPROVE"}'` + "\n"
	if err := os.WriteFile(claudeScript, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake claude script: %v", err)
	}

	g := &GhMergeGateOps{
		RepoPath:      testTargetRepoPath,
		PRURL:         "https://github.com/fake-owner/fake-repo/pull/42",
		DefaultBranch: "main",
		ReviewEngine:  engine.NewClaude(claudeScript),
	}

	_, _, err := g.RunReview(0)
	if err == nil {
		t.Fatal("RunReview with mismatched head = nil error, want a mismatch error")
	}

	localHead := resolveLocalHead(t, branch)
	wantLocalShort := localHead[:7]
	if !strings.Contains(err.Error(), wantLocalShort) {
		t.Errorf("RunReview error = %q, want it to name the local short SHA %q", err, wantLocalShort)
	}
	if !strings.Contains(err.Error(), wrongOid[:7]) {
		t.Errorf("RunReview error = %q, want it to name the PR's short SHA %q", err, wrongOid[:7])
	}

	if _, err := os.Stat(markerPath); err == nil {
		t.Error("review engine was invoked despite a head mismatch, want it never started")
	}
}

// TestWaitForCIIgnoresOlderCommitRun confirms WaitForCI keeps polling past
// a completed, successful run for an older commit on the branch, and only
// resolves once a run for the reviewed commit itself completes -- the exact
// MNP-5 hazard (the newest run at check time belongs to the commit before a
// just-pushed fix). No real git/gh state is needed: WaitForCI itself never
// touches git, only `gh run list`, so RepoPath only needs a real
// .github/workflows file for hasCIWorkflows to return true, and headRef/
// reviewedSHA are set directly rather than resolved through RunReview.
func TestWaitForCIIgnoresOlderCommitRun(t *testing.T) {
	repoPath := t.TempDir()
	workflowsDir := filepath.Join(repoPath, ".github", "workflows")
	if err := os.MkdirAll(workflowsDir, 0o755); err != nil {
		t.Fatalf("creating .github/workflows: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workflowsDir, "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatalf("writing fake workflow file: %v", err)
	}

	const oldSHA = "1111111111111111111111111111111111111"
	const reviewedSHA = "2222222222222222222222222222222222222"

	binDir := t.TempDir()
	counterPath := filepath.Join(binDir, "run-list-calls")
	ghScript := filepath.Join(binDir, "gh")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"run list"*)
    n=$(cat %[1]q 2>/dev/null || echo 0)
    n=$((n + 1))
    echo "$n" > %[1]q
    if [ "$n" -lt 2 ]; then
      echo '[{"databaseId":1,"status":"completed","conclusion":"success","headSha":"%[2]s"},{"databaseId":2,"status":"in_progress","conclusion":"","headSha":"%[3]s"}]'
    else
      echo '[{"databaseId":1,"status":"completed","conclusion":"success","headSha":"%[2]s"},{"databaseId":2,"status":"completed","conclusion":"success","headSha":"%[3]s"}]'
    fi
    ;;
  *)
    echo "fake gh: unexpected invocation: $*" >&2
    exit 1
    ;;
esac
`, counterPath, oldSHA, reviewedSHA)
	if err := os.WriteFile(ghScript, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake gh script: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	g := &GhMergeGateOps{RepoPath: repoPath, PRURL: "https://github.com/fake-owner/fake-repo/pull/42"}
	g.headRef = "mergegate-waitforci-test-branch"
	g.reviewedSHA = reviewedSHA

	conclusion, log, err := g.WaitForCI()
	if err != nil {
		t.Fatalf("WaitForCI: %v", err)
	}
	if conclusion != "success" {
		t.Errorf("conclusion = %q, want %q", conclusion, "success")
	}
	if log != "" {
		t.Errorf("log = %q, want empty", log)
	}

	calls, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("reading run-list call counter: %v", err)
	}
	if strings.TrimSpace(string(calls)) == "1" {
		t.Error("WaitForCI resolved on the first gh run list call, want it to have polled past the older commit's successful run")
	}
}

// TestMergeUsesMatchHeadCommit confirms Merge's `gh pr merge` invocation
// carries `--match-head-commit <reviewedSHA>`, using whatever SHA RunReview
// last recorded -- so GitHub itself refuses the merge if the PR's head
// moved again after the last review, rather than merging whatever commit
// happens to be there when Merge is called.
func TestMergeUsesMatchHeadCommit(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "merge-args.log")
	ghScript := filepath.Join(binDir, "gh")
	script := "#!/bin/sh\necho \"$@\" >> " + logPath + "\nexit 0\n"
	if err := os.WriteFile(ghScript, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake gh script: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const reviewedSHA = "3333333333333333333333333333333333333"
	g := &GhMergeGateOps{PRURL: "https://github.com/fake-owner/fake-repo/pull/42"}
	g.reviewedSHA = reviewedSHA

	if err := g.Merge(); err != nil {
		t.Fatalf("Merge: %v", err)
	}

	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("reading merge args log: %v", err)
	}
	if !strings.Contains(string(logData), "--match-head-commit "+reviewedSHA) {
		t.Errorf("gh pr merge args = %q, want them to include %q", logData, "--match-head-commit "+reviewedSHA)
	}
}

// TestMergeGateLoopPushesReviewedFixBeforeMerge is RBG-57's MNP-5 regression
// test, driving the real RunMergeGateLoop (not a single GhMergeGateOps
// method) end to end: round 0's review returns CONCERNS; the resumed fake
// coding engine commits a fix locally but never pushes it (mirroring
// unitCompletionContract's unit sessions, which never push); PushHead
// (called by the loop itself, not this test) lands that commit on origin;
// round 1's RunReview re-fetches origin and finds its local head matches
// the PR's headRefOid again; a fake `gh run list` reports both the pre-fix
// commit's own completed, successful run (exactly like MNP-5's "GitHub
// still had the old head, with a green CI run") and the post-fix commit's
// -- WaitForCI must pick the latter; and the captured `gh pr merge`
// invocation's --match-head-commit is the post-fix SHA, never the pre-fix
// one. That's the actual bug: an approval merging a commit nobody reviewed.
func TestMergeGateLoopPushesReviewedFixBeforeMerge(t *testing.T) {
	branch := fmt.Sprintf("mergegate-mnp5-test-%d", time.Now().UnixNano())
	runGit(t, testTargetRepoPath, "checkout", "main")
	runGit(t, testTargetRepoPath, "checkout", "-b", branch)

	readme := testTargetRepoPath + "/README.md"
	marker := fmt.Sprintf("mnp5 pre-fix line %d\n", time.Now().UnixNano())
	f, err := os.OpenFile(readme, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("opening README: %v", err)
	}
	if _, err := f.WriteString(marker); err != nil {
		f.Close()
		t.Fatalf("writing README: %v", err)
	}
	f.Close()
	runGit(t, testTargetRepoPath, "add", "README.md")
	runGit(t, testTargetRepoPath, "commit", "-m", "mnp5 pre-fix commit")
	runGit(t, testTargetRepoPath, "push", "-u", "origin", branch)
	preFixSHA := resolveLocalHead(t, branch)

	// WaitForCI only polls gh run list at all when the repo has workflow
	// files -- give the fixture one for the duration of this test.
	workflowsDir := filepath.Join(testTargetRepoPath, ".github", "workflows")
	if err := os.MkdirAll(workflowsDir, 0o755); err != nil {
		t.Fatalf("creating .github/workflows: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workflowsDir, "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatalf("writing fake workflow file: %v", err)
	}

	t.Cleanup(func() {
		exec.Command("git", "-C", testTargetRepoPath, "push", "origin", "--delete", branch).Run()
		exec.Command("git", "-C", testTargetRepoPath, "checkout", "main").Run()
		exec.Command("git", "-C", testTargetRepoPath, "branch", "-D", branch).Run()
		os.RemoveAll(filepath.Join(testTargetRepoPath, ".github"))
	})

	origin := originURL(t)
	binDir := t.TempDir()

	// The fake gh resolves headRefOid and gh run list's headSha dynamically
	// (via `git ls-remote` against the real bare origin) rather than from a
	// value baked in at script-write time, since this test's whole point is
	// that origin's head changes mid-loop (PushHead's real push) and the
	// gate must notice.
	mergeLogPath := filepath.Join(binDir, "merge-args.log")
	ghScript := filepath.Join(binDir, "gh")
	ghSrc := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"headRefOid"*)
    git ls-remote %[1]q "refs/heads/%[2]s" | cut -f1
    ;;
  *"headRefName"*)
    echo %[2]q
    ;;
  *"--json body"*)
    echo "fake PR body"
    ;;
  *"comments"*)
    echo ""
    ;;
  *"pr comment"*)
    exit 0
    ;;
  *"--json state"*)
    echo "OPEN"
    ;;
  *"run list"*)
    current=$(git ls-remote %[1]q "refs/heads/%[2]s" | cut -f1)
    echo "[{\"databaseId\":1,\"status\":\"completed\",\"conclusion\":\"success\",\"headSha\":\"%[3]s\"},{\"databaseId\":2,\"status\":\"completed\",\"conclusion\":\"success\",\"headSha\":\"$current\"}]"
    ;;
  *"pr merge"*)
    echo "$@" >> %[4]q
    exit 0
    ;;
  *)
    echo "fake gh: unexpected invocation: $*" >&2
    exit 1
    ;;
esac
`, origin, branch, preFixSHA, mergeLogPath)
	if err := os.WriteFile(ghScript, []byte(ghSrc), 0o755); err != nil {
		t.Fatalf("writing fake gh script: %v", err)
	}

	// Round 0: CONCERNS. Round 1+: APPROVE -- exactly the MNP-5 shape (one
	// real finding, one clean follow-up).
	reviewCounterPath := filepath.Join(binDir, "review-calls")
	reviewScript := filepath.Join(binDir, "fake-review-engine.sh")
	reviewSrc := fmt.Sprintf(`#!/bin/sh
n=$(cat %[1]q 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > %[1]q
if [ "$n" -eq 1 ]; then
  echo '{"result":"VERDICT: CONCERNS"}'
else
  echo '{"result":"VERDICT: APPROVE"}'
fi
`, reviewCounterPath)
	if err := os.WriteFile(reviewScript, []byte(reviewSrc), 0o755); err != nil {
		t.Fatalf("writing fake review engine script: %v", err)
	}

	// The resumed coding session: commits a fix locally, deliberately never
	// pushes it -- unitCompletionContract's own instruction to every unit
	// session, reproduced here as the test's actual precondition rather than
	// asserted by inspection.
	codingScript := filepath.Join(binDir, "fake-coding-engine.sh")
	codingSrc := `#!/bin/sh
echo "mnp5 post-fix line" >> README.md
git add README.md
git commit -q -m "mnp5 post-fix commit"
echo '{"type":"system","subtype":"init","session_id":"resume-session"}'
`
	if err := os.WriteFile(codingScript, []byte(codingSrc), 0o755); err != nil {
		t.Fatalf("writing fake coding engine script: %v", err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	g := &GhMergeGateOps{
		RepoPath:      testTargetRepoPath,
		PRURL:         "https://github.com/fake-owner/fake-repo/pull/42",
		DefaultBranch: "main",
		CodingEngine:  engine.NewClaude(codingScript),
		ReviewEngine:  engine.NewClaude(reviewScript),
		CodingSession: "orig-session",
	}

	if err := RunMergeGateLoop(g); err != nil {
		t.Fatalf("RunMergeGateLoop: %v", err)
	}

	postFixSHA := resolveLocalHead(t, branch)
	if postFixSHA == preFixSHA {
		t.Fatal("post-loop local head == pre-fix SHA, want the resumed coding session's commit to have landed")
	}

	fetchOut, err := exec.Command("git", "-C", testTargetRepoPath, "fetch", "origin", branch).CombinedOutput()
	if err != nil {
		t.Fatalf("git fetch origin %s: %v\n%s", branch, err, fetchOut)
	}
	originHeadOut, err := exec.Command("git", "-C", testTargetRepoPath, "rev-parse", "FETCH_HEAD").Output()
	if err != nil {
		t.Fatalf("resolving origin's FETCH_HEAD: %v", err)
	}
	if got := strings.TrimSpace(string(originHeadOut)); got != postFixSHA {
		t.Errorf("origin's %s after the loop = %s, want the post-fix SHA %s (PushHead should have landed it)", branch, got, postFixSHA)
	}

	mergeLogData, err := os.ReadFile(mergeLogPath)
	if err != nil {
		t.Fatalf("reading merge args log: %v", err)
	}
	if !strings.Contains(string(mergeLogData), "--match-head-commit "+postFixSHA) {
		t.Errorf("gh pr merge args = %q, want them to include %q (the reviewed, post-fix commit)", mergeLogData, "--match-head-commit "+postFixSHA)
	}
	if strings.Contains(string(mergeLogData), preFixSHA) {
		t.Errorf("gh pr merge args = %q, must never reference the pre-fix SHA %q -- that's the commit nobody actually reviewed", mergeLogData, preFixSHA)
	}

	reviewCalls, err := os.ReadFile(reviewCounterPath)
	if err != nil {
		t.Fatalf("reading review-call counter: %v", err)
	}
	if strings.TrimSpace(string(reviewCalls)) != "2" {
		t.Errorf("review engine invocation count = %s, want 2 (round 0 CONCERNS, round 1 APPROVE)", reviewCalls)
	}
}
