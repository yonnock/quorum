package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/yungweng/quorum/internal/atomicfile"
	"github.com/yungweng/quorum/internal/gh"
	"github.com/yungweng/quorum/internal/target"
)

const runTargetSchema = 4

// runTarget preserves the target contract that produced a run's reviewer
// outputs. A resume must aggregate and publish under that same contract.
type runTarget struct {
	Schema     int        `json:"schema"`
	Repo       string     `json:"repo"`
	Number     int        `json:"number,omitempty"`
	Branch     string     `json:"branch"`
	BaseBranch string     `json:"base_branch"`
	BaseSHA    string     `json:"base_sha"`
	BranchOnly bool       `json:"branch_only"`
	PR         *gh.FullPR `json:"pr,omitempty"`
	// LocalHead pins the exact unpushed commit a local-head run reviewed. A
	// resume must review that same commit again rather than re-resolving the
	// branch from origin, which never had it.
	LocalHead      string    `json:"local_head,omitempty"`
	Previous       *Previous `json:"previous,omitempty"`
	FinalHead      string    `json:"final_head,omitempty"`
	FollowUpReport string    `json:"follow_up_report,omitempty"`
}

func (r *Runner) resolveRunTarget(ctx context.Context, o *Options) (target.Target, runPaths, error) {
	var run runPaths
	var saved *runTarget

	if o.ResumeRun != "" {
		var err error
		run, err = o.runDir(0, "")
		if err != nil {
			return target.Target{}, runPaths{}, err
		}
		meta, err := readRunTarget(run.target)
		if errors.Is(err, os.ErrNotExist) {
			return target.Target{}, runPaths{}, fmt.Errorf(
				"%w: the run has no target metadata, so its original target and base cannot be verified; start a new review",
				ErrResumeUnusable,
			)
		} else if err != nil {
			return target.Target{}, runPaths{}, fmt.Errorf("%w: %v", ErrResumeUnusable, err)
		}
		if err := applyRunTarget(o, meta); err != nil {
			return target.Target{}, runPaths{}, fmt.Errorf("%w: %v", ErrResumeUnusable, err)
		}
		saved = &meta
	}

	var tgt target.Target
	var err error
	if o.LocalHead {
		// The head is unpushed, so it cannot be resolved from origin and cannot
		// drift: only the caller's worktree can move it.
		if o.LocalPR != nil {
			pr := *o.LocalPR
			pr.HeadRefName = o.Branch
			pr.HeadRefOid = o.HeadSHA
			pr.BaseRefName = o.BaseBranch
			tgt = target.Target{PR: pr}
		} else {
			tgt, err = target.ResolvePinned(ctx, r.Git, o.RepoRoot, o.Branch, o.HeadSHA, o.BaseBranch)
		}
		if err != nil {
			return target.Target{}, runPaths{}, err
		}
	} else {
		tgt, err = target.Resolve(ctx, r.GH, r.Git, o.RepoRoot, o.Number, o.Branch, o.BaseBranch)
		if err != nil {
			return target.Target{}, runPaths{}, err
		}
		if o.HeadSHA != "" {
			if !tgt.BranchOnly {
				return target.Target{}, runPaths{}, fmt.Errorf("a pinned head SHA requires a branch-only target")
			}
			if tgt.PR.HeadRefOid != o.HeadSHA {
				return target.Target{}, runPaths{}, fmt.Errorf(
					"%w: pipeline worktree is %s, origin/%s is %s",
					ErrHeadDrifted, o.HeadSHA, tgt.PR.HeadRefName, tgt.PR.HeadRefOid,
				)
			}
		}
	}
	if o.ResumeRun == "" {
		run, err = o.runDir(tgt.PR.Number, tgt.PR.HeadRefName)
		if err != nil {
			return target.Target{}, runPaths{}, err
		}
	}
	if saved != nil {
		if err := saved.matches(tgt); err != nil {
			return target.Target{}, runPaths{}, fmt.Errorf("%w: %v", ErrResumeUnusable, err)
		}
	}
	return tgt, run, nil
}

func newRunTarget(o Options, tgt target.Target, baseBranch, baseSHA string) runTarget {
	meta := runTarget{
		Schema:         runTargetSchema,
		Previous:       o.Previous,
		FinalHead:      o.FinalHead,
		FollowUpReport: o.FollowUpReport,
		BaseSHA:        baseSHA,
		Repo:           o.Repo,
		Number:         tgt.PR.Number,
		Branch:         tgt.PR.HeadRefName,
		BaseBranch:     baseBranch,
		BranchOnly:     tgt.BranchOnly,
	}
	if !tgt.BranchOnly {
		pr := tgt.PR
		meta.PR = &pr
	}
	if o.LocalHead {
		meta.LocalHead = o.HeadSHA
	}
	return meta
}

func applyRunTarget(o *Options, meta runTarget) error {
	if err := meta.validate(); err != nil {
		return err
	}
	// A whole review cannot reuse a follow-up panel, or vice versa.
	if o.FinalHead != meta.FinalHead || o.FollowUpReport != meta.FollowUpReport ||
		(o.Previous == nil) != (meta.Previous == nil) || (o.Previous != nil && *o.Previous != *meta.Previous) {
		return fmt.Errorf("resume run used a different review scope")
	}
	if o.Repo != meta.Repo {
		return fmt.Errorf("resume run belongs to %s, not %s", meta.Repo, o.Repo)
	}
	if o.Number != 0 && o.Number != meta.Number {
		return fmt.Errorf("resume run targets PR #%d, not PR #%d", meta.Number, o.Number)
	}
	if o.Branch != "" && o.Branch != meta.Branch {
		return fmt.Errorf("resume run targets branch %s, not %s", meta.Branch, o.Branch)
	}
	if o.BaseBranch != "" && o.BaseBranch != meta.BaseBranch {
		return fmt.Errorf("resume run uses base %s, not %s", meta.BaseBranch, o.BaseBranch)
	}
	if meta.LocalHead != "" {
		if o.HeadSHA != "" && o.HeadSHA != meta.LocalHead {
			return fmt.Errorf("resume run reviewed local head %s, not %s", meta.LocalHead, o.HeadSHA)
		}
		o.LocalHead = true
		o.HeadSHA = meta.LocalHead
	} else if o.LocalHead {
		return fmt.Errorf("resume run did not review a local head")
	}
	o.resumeBase = meta.BaseSHA
	o.Number = meta.Number
	o.Branch = meta.Branch
	o.BaseBranch = meta.BaseBranch
	if meta.PR != nil {
		pr := *meta.PR
		o.LocalPR = &pr
	}
	return nil
}

func (m runTarget) validate() error {
	if m.Schema != runTargetSchema {
		return fmt.Errorf("resume target metadata has schema %d, want %d", m.Schema, runTargetSchema)
	}
	if m.Repo == "" || m.Branch == "" || m.BaseBranch == "" || m.BaseSHA == "" {
		return fmt.Errorf("resume target metadata is incomplete")
	}
	if m.BranchOnly == (m.Number > 0) {
		return fmt.Errorf("resume target metadata has inconsistent target kind")
	}
	if m.Number > 0 && (m.PR == nil || m.PR.Number != m.Number) {
		return fmt.Errorf("resume target metadata is missing PR metadata")
	}
	if m.Number == 0 && m.PR != nil {
		return fmt.Errorf("resume target metadata has PR metadata for a branch target")
	}
	return nil
}

func (m runTarget) matches(tgt target.Target) error {
	if m.BranchOnly != tgt.BranchOnly ||
		m.Number != tgt.PR.Number ||
		m.Branch != tgt.PR.HeadRefName {
		return fmt.Errorf("resolved target differs from the target saved for this run")
	}
	return nil
}

func readRunTarget(path string) (runTarget, error) {
	var meta runTarget
	data, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("read resume target metadata: %w", err)
	}
	if err := meta.validate(); err != nil {
		return meta, err
	}
	return meta, nil
}

func writeRunTarget(path string, meta runTarget) error {
	return atomicfile.WriteJSON(path, meta)
}
