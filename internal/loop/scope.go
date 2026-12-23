package loop

import (
	"fmt"

	"github.com/yungweng/quorum/internal/review"
)

// wholeReviewLimit is how many reviews of the whole change one run needs at
// most. The first round is one, and one more follows once the fixes are clean.
// Every commit made after the second is covered by a follow-up review, so the
// whole change has been read twice and each later line once more. Without the
// bound a large change never converges: each full panel finds something new in
// code the previous ones had already read.
const wholeReviewLimit = 2

// coverage is what the finished reviews of this run have looked at.
type coverage struct {
	base   string // base tip used by that review, not the current tracking ref
	head   string // the head the latest review covered; empty before the first
	report string // its verified report
	// followUp is true when that review only looked at the commits since the
	// one before it.
	followUp bool
	whole    int  // finished reviews of the whole change
	clean    bool // the latest of those found no Blocker and no Critical
}

// record adds a finished review.
func (c *coverage) record(findings review.Findings, report string, followUp bool) {
	c.head, c.base, c.report, c.followUp = findings.HeadSHA, findings.BaseSHA, report, followUp
	if !followUp {
		c.whole++
		c.clean = findings.Blocking() == 0
	}
}

// wholeReviewDue reports whether the run may not end yet although its latest
// review is clean: that review only covered the latest fixes, and the whole
// change has neither been found clean nor been read twice.
func (c *coverage) wholeReviewDue() bool {
	return c.followUp && !c.clean && c.whole < wholeReviewLimit
}

// previousReview is what the next review builds on, or nil when it has to
// cover the whole change. Reviews of the whole change are the safe side, so
// anything that is not a plain continuation of the reviewed head gets one:
// the first review, a base merge in between, which brings in code no review
// of this branch has seen beside its own, and a git error.
func (r *run) previousReview() *review.Previous {
	c := r.coverage
	if r.wholeNext || c.head == "" || c.base == "" || c.report == "" {
		return nil
	}
	head, err := r.p.Git.RevParse(r.ctx, r.worktree, "HEAD")
	if err != nil || head == c.head {
		return nil
	}
	if ok, err := r.p.Git.IsAncestor(r.ctx, r.worktree, c.head, head); err != nil || !ok {
		return nil
	}
	base := "origin/" + r.pr.BaseRefName
	before, err := r.p.Git.MergeBase(r.ctx, r.worktree, c.base, c.head)
	if err != nil {
		return nil
	}
	if after, err := r.p.Git.MergeBase(r.ctx, r.worktree, base, head); err != nil || after != before {
		return nil
	}
	return &review.Previous{HeadSHA: c.head, TargetSHA: head, BoundarySHA: before, Report: c.report}
}

// reviewWhole runs the review of the whole change that follows a clean review
// of the latest fixes. It belongs to the same round: nothing changed since.
func (r *run) reviewWhole(round int) (review.Findings, string, error) {
	r.rep.Info("the latest fixes are clean; reviewing the whole change once more")
	r.wholeNext = true
	followUp := r.coverage
	findings, comment, err := r.finishReview(round)
	if err != nil {
		return findings, comment, err
	}
	if findings.HeadSHA != followUp.head {
		return review.Findings{}, "", fmt.Errorf("whole review covered %s, not the follow-up head %s", findings.HeadSHA, followUp.head)
	}
	return findings, comment, nil
}
