// Package codex drives the Codex CLI: flag construction, the three exec forms
// quorum uses, and recovery of a session id so later steps can resume it.
package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/yungweng/quorum/internal/engine/spec"
	"github.com/yungweng/quorum/internal/envexec"
	"github.com/yungweng/quorum/internal/usagelimit"
)

// Options are the model settings for one Codex invocation.
type Options struct {
	Bin    string // the codex binary to run
	Model  string // empty leaves the user's Codex default
	Effort string // empty leaves the user's Codex default

	// Bypass adds --dangerously-bypass-approvals-and-sandbox. The fix sessions
	// need it: they run tests, use gh and push, unattended, and a sandboxed or
	// approval-gated exec would silently skip exactly those commands. The
	// review side never sets it: reviewers and aggregation run read-only, while
	// verification also uses the read-only sandbox.
	Bypass bool

	// DisableSerena turns the Serena MCP server off. It adds nothing to a diff
	// review and its per-reviewer server spawns have deadlocked runs before
	// (hung write_memory, duplicate instances).
	DisableSerena bool
}

func (o Options) flags() []string {
	var f []string
	if o.Model != "" {
		f = append(f, "-m", o.Model)
	}
	if o.Effort != "" {
		f = append(f, "-c", "model_reasoning_effort="+o.Effort)
	}
	if o.DisableSerena {
		f = append(f, "-c", "mcp_servers.serena.enabled=false")
	}
	if o.Bypass {
		f = append(f, "--dangerously-bypass-approvals-and-sandbox")
	}
	return f
}

// reviewFlags adds the review-specific model override. Codex has a separate
// review_model setting that takes precedence over -m, so both have to be set
// or a user's config could silently select a different model for the reviewers
// than the one that was asked for and paid for.
func (o Options) reviewFlags() []string {
	f := o.flags()
	if o.Model != "" {
		f = append(f, "-c", "review_model="+tomlString(o.Model))
	}
	return f
}

// tomlString quotes s as a TOML basic string for `codex -c key=value`.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04X`, r)
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// usageLimitLine is Codex's refusal when the account has no quota left. The
// full message names the reset time, which run passes along.
var usageLimitLine = "hit your usage limit"

// run is the single place every Codex invocation goes through. It tees the
// combined output into a bounded tail beside the caller's log and, when Codex
// itself exits nonzero, classifies a usage-limit refusal into the typed error
// the agent and the fix loop branch on. A timeout, a cancelled context or a
// missing binary are not classified: only an actual exit is a message from
// Codex. The match is anchored to the last lines of the output: a real
// refusal ends the transcript, while a session that merely quotes the phrase
// - reviewing code or docs that mention usage limits - keeps printing past
// it.
func (o Options) run(ctx context.Context, env envexec.Env, timeout time.Duration, args []string, stdin io.Reader, log io.Writer) error {
	var tail usagelimit.Tail
	// One writer value for both streams, so os/exec merges them into a single
	// pipe.
	w := io.MultiWriter(log, &tail)
	err := env.Run(ctx, timeout, envexec.Cmd{
		Name: o.Bin, Args: args, Stdin: stdin, Stdout: w, Stderr: w,
	})
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	line, ok := usagelimit.RefusalLine(tail.String(), usageLimitLine)
	if !ok {
		return err
	}
	return &usagelimit.Error{ResetAt: usagelimit.ParseResetAt(line), Line: line}
}

// Review runs `codex exec review` against the task's base and writes the reviewer's
// findings to outFile. --ephemeral keeps the run out of the session history:
// reviewers are throwaway and nothing ever resumes them.
func (o Options) Review(ctx context.Context, env envexec.Env, timeout time.Duration, task spec.ReviewTask, outFile string, log io.Writer) error {
	return o.run(ctx, env, timeout, o.reviewArgs(task, outFile), nil, log)
}

// reviewArgs builds the argument list for one reviewer pass. Without rules
// and focus it is the plain `--base` review. With either it cannot be: codex rejects --base
// next to the positional custom-instructions argument, so the prompt itself
// has to carry the diff task codex would otherwise derive from --base. The
// built-in review rubric stays the session's system prompt either way; only
// the task prompt is replaced.
func (o Options) reviewArgs(task spec.ReviewTask, outFile string) []string {
	args := append([]string{"exec", "review"}, o.reviewFlags()...)
	if task.Rules == "" && task.Previous == "" {
		return append(args, "--base", task.BaseRef, "--ephemeral", "-o", outFile)
	}
	return append(args, "--ephemeral", "-o", outFile, reviewInstructions(task))
}

// reviewInstructions mirrors the task prompt codex builds for --base, with the
// focus of a follow-up review and the repository's own rules appended.
func reviewInstructions(task spec.ReviewTask) string {
	text := fmt.Sprintf(`Review the code changes against the base '%s'. Start by finding the merge base (git merge-base HEAD %s), then run git diff against that SHA to inspect the changes. Perform the full general review and provide prioritized, actionable findings.`, task.BaseRef, task.BaseRef)
	if focus := task.Focus(); focus != "" {
		text += "\n\n" + focus
	}
	if task.Rules != "" {
		text += fmt.Sprintf(`

In addition, this repository defines its own review rules below. A violation of one of these rules is a real finding at the severity the rule states, even where a general review would not report it:

%s`, task.Rules)
	}
	return text
}

// Prompt runs a read-only, ephemeral pass: prompt as the argument and the
// material it works on - the reviewer outputs, the candidate report, the
// final diff - on stdin. Aggregation, verification, the PR description and
// the divergence analysis all run here; the description in particular runs
// outside the resumable fix session, so it describes the finished diff
// without inheriting the round-by-round conversation.
func (o Options) Prompt(ctx context.Context, env envexec.Env, timeout time.Duration, prompt, outFile string, stdin io.Reader, log io.Writer) error {
	args := append([]string{"exec"}, o.flags()...)
	args = append(args, "--sandbox", "read-only", "--ephemeral", "-o", outFile, prompt)
	return o.run(ctx, env, timeout, args, stdin, log)
}

// Exec starts a new resumable session, writes the final message to outFile
// and returns the session id recovered from ~/.codex/sessions. The lookup is
// keyed on the worktree path, which is unique per run; see findSession.
func (o Options) Exec(ctx context.Context, env envexec.Env, timeout time.Duration, prompt, outFile string, log io.Writer) (string, error) {
	args := append([]string{"exec"}, o.flags()...)
	args = append(args, "-o", outFile, prompt)
	if err := o.run(ctx, env, timeout, args, nil, log); err != nil {
		return "", err
	}
	id, err := findSession(env.Worktree, time.Now())
	if err != nil {
		return "", fmt.Errorf("could not find the Codex session for %s: %w", env.Worktree, err)
	}
	return id, nil
}

// Resume continues an existing session, so context carries from the CI fixes
// through every review round.
func (o Options) Resume(ctx context.Context, env envexec.Env, timeout time.Duration, sessionID, prompt, outFile string, log io.Writer) error {
	args := append([]string{"exec", "resume", sessionID}, o.flags()...)
	args = append(args, "-o", outFile, prompt)
	return o.run(ctx, env, timeout, args, nil, log)
}
