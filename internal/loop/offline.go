package loop

import (
	"fmt"
	"strings"

	"github.com/yungweng/quorum/internal/review"
)

// finalizeOffline publishes a converged offline run: one optional suggestion
// round, one push, one CI run. It reports whether the run settled - the
// pushed branch still carries the head the clean review described. When CI
// repairs moved the head, the caller sends the run through another review
// round, unless a suggestion round already ran: then further reviews only
// gate, and a blocking finding stops the run without another fix round.
func (r *run) finalizeOffline(res *Result, round int, findings review.Findings, comment string) (bool, error) {
	terminalSuggestion := false
	if suggestionRoundDue(r.o, findings) && !r.suggestionDone {
		// The guard is per run, not per convergence: a CI repair after the
		// push can bring the run back here, and the suggestion triage stays
		// strictly terminal.
		r.suggestionDone = true
		pushed, err := r.suggestionRound(round, findings, comment, findings.HeadSHA)
		if pushed {
			res.SuggestionCommits = true
			terminalSuggestion = true
		}
		if err != nil {
			return false, err
		}
		if pushed && r.verifiesSuggestionRound() {
			// Reviewed here, before the push: the review that follows is
			// then the one whose comment the run posts and whose head it
			// publishes.
			if comment, err = r.reviewSuggestionCommits(res, round+1); err != nil {
				return false, err
			}
			findings, round = res.LastFindings, round+1
		}
	}
	if !terminalSuggestion {
		if err := r.ensureTestsGreen(); err != nil {
			return false, err
		}
	}
	for updates := 1; ; updates++ {
		current, err := r.p.Git.RevParse(r.ctx, r.worktree, "HEAD")
		if err != nil {
			return false, err
		}
		if current != findings.HeadSHA {
			if terminalSuggestion {
				r.rep.Info("terminal suggestion changes passed the local test gate")
			} else {
				r.rep.Info("local test fixes moved the head past the clean review; reviewing the repaired head")
				return false, nil
			}
		}
		baseUpdated, err := r.updateBase(!terminalSuggestion)
		if err != nil {
			return false, err
		}
		if baseUpdated {
			r.rep.Info("base branch update moved the head past the clean review; reviewing the updated head")
			if !terminalSuggestion {
				return false, nil
			}
			if updates > terminalBaseUpdates {
				return false, r.errBaseKeptMoving(res)
			}
			if comment, err = r.reviewSuggestionCommits(res, round+1); err != nil {
				return false, err
			}
			findings, round = res.LastFindings, round+1
			// The base may have moved again during that review, and a
			// branch without a pull request gets no later check of it.
			continue
		}

		r.rep.Step("Push")
		if err := r.pushBranchWithFixes(); err != nil {
			return false, err
		}
		if err := r.flushFixComments(); err != nil {
			return false, err
		}
		// A push the repository's own verification refused is repaired by a fix
		// session, and its commit is one the review has not seen either. Ending
		// here would leave the review without a head to post to, and a run that
		// was going to merge would end unmerged without a word.
		if current == findings.HeadSHA && r.headSHA != current {
			r.rep.Info("push repairs moved the head past the reviewed commit; reviewing the repaired head")
			if !terminalSuggestion {
				return false, nil
			}
			// After the suggestion round the review of the repaired head gates
			// like the one before it: handing it to the loop would let a
			// finding start the fix round a suggestion round must not have.
			if comment, err = r.reviewSuggestionCommits(res, round+1); err != nil {
				return false, err
			}
			findings, round = res.LastFindings, round+1
		}

		if !r.target.BranchOnly {
			prePushSHA := r.headSHA
			r.rep.Step("CI")
			if err := r.ensureCIGreen(); err != nil {
				return false, err
			}
			if r.headSHA != prePushSHA {
				r.rep.Info("CI repairs moved the head past the reviewed commit; reviewing the repaired head")
				if !terminalSuggestion {
					return false, nil
				}
				if comment, err = r.reviewSuggestionCommits(res, round+1); err != nil {
					return false, err
				}
				findings, round = res.LastFindings, round+1
			}
			baseUpdated, err := r.updateBase(!terminalSuggestion)
			if err != nil {
				return false, err
			}
			if baseUpdated {
				r.rep.Info("base branch advanced during CI; reviewing the updated head")
				if !terminalSuggestion {
					return false, nil
				}
				if updates > terminalBaseUpdates {
					return false, r.errBaseKeptMoving(res)
				}
				if comment, err = r.reviewSuggestionCommits(res, round+1); err != nil {
					return false, err
				}
				findings, round = res.LastFindings, round+1
				// The offline base update is still local. Publish it and wait
				// for its checks without returning to the ordinary fix loop.
				continue
			}
			if err := r.requirePublishedHead(r.headSHA); err != nil {
				return false, fmt.Errorf("checking the pull request head after CI: %w", err)
			}
		}
		if err := r.postFinalReviewComment(res, round, findings, comment); err != nil {
			return false, err
		}
		return true, nil
	}
}

// queueFixComment captures one offline round's fix log for the consolidated
// comment flushed after the final push. Its online counterpart is
// postFixComment; the parts held back here are exactly what that would have
// posted, minus the per-round review backlinks no posted review exists for.
func (r *run) queueFixComment(step fixOutcome, label, preSHA string) {
	if r.target.BranchOnly || !r.o.Post {
		return
	}
	commits := r.p.Git.LogOneline(r.ctx, r.worktree, preSHA+"..HEAD")
	if commits == "" {
		return
	}
	r.pendingFixComments = append(r.pendingFixComments,
		fixCommentBody(label, "", "", step.last, step.first, commits))
}

// flushFixComments posts the queued offline rounds as one comment. The queue
// empties before posting so a later flush cannot duplicate a comment after a
// partial GitHub failure; the caller receives that failure and stops the run.
func (r *run) flushFixComments() error {
	parts := r.pendingFixComments
	r.pendingFixComments = nil
	if len(parts) == 0 || r.target.BranchOnly || !r.o.Post {
		return nil
	}
	if err := r.requirePublishedHead(r.headSHA); err != nil {
		return fmt.Errorf("checking the pull request head before posting offline fix logs: %w", err)
	}
	if _, posted := r.postPRComment("fix-log comment", strings.Join(parts, "\n\n"), ""); !posted {
		return fmt.Errorf("could not post offline fix logs to PR #%d", r.pr.Number)
	}
	return nil
}

// postFinalReviewComment publishes the clean review's comment once its head is
// public. Offline rounds review unpushed commits, so review.Runner could not
// post at review time the way an online round does; the push barrier that just
// completed is what guarantees GitHub now has the reviewed commit.
//
// It posts the verified text the review returned, not the review's
// final-pr-comment.md. The review run directory is released when the review
// finishes, and the push and CI wait in between take long enough for cache
// collection to remove it; the text in hand is the same validated comment.
func (r *run) postFinalReviewComment(res *Result, round int, findings review.Findings, comment string) error {
	if r.target.BranchOnly || !r.o.Post {
		return nil
	}
	if findings.HeadSHA != r.headSHA {
		r.rep.Info("suggestion changes moved the head past the clean review; skipping its stale comment")
		return nil
	}
	if strings.TrimSpace(comment) == "" {
		return fmt.Errorf("review round %d returned no comment text to post to PR #%d", round, r.pr.Number)
	}
	if err := r.requirePublishedHead(findings.HeadSHA); err != nil {
		return fmt.Errorf("checking the pull request head before posting review round %d's comment: %w", round, err)
	}
	url, err := r.p.GH.Comment(r.ctx, r.o.RepoRoot, r.pr.Number, comment)
	if err != nil {
		return fmt.Errorf("posting review round %d's comment to PR #%d: %w", round, r.pr.Number, err)
	}
	res.LastFindings.Posted = true
	if url != "" {
		res.LastFindings.CommentURL = &url
	}
	return nil
}

func (r *run) requirePublishedHead(expected string) error {
	current, err := r.p.GH.HeadSHA(r.ctx, r.o.RepoRoot, r.pr.Number)
	if err != nil {
		return err
	}
	if current != expected {
		return fmt.Errorf("the pushed head is %s but GitHub reports %s; refusing to post", expected, current)
	}
	return nil
}
