package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// RepoRules reads the user-local review rules for repo ("owner/repo") from
// dir, the rules root (~/.config/quorum/rules). The file existing is what
// activates the rules; a missing file simply means none. Any other read
// failure is returned: rules that exist but silently stop applying are the
// failure this file layout is meant to prevent.
//
// The rules live user-local rather than inside the target repository on
// purpose: a rules file in the repo would let the PR under review soften its
// own review.
func RepoRules(dir, repo string) (string, error) {
	if strings.Contains(repo, "..") {
		return "", nil
	}
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(repo)+".md"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// RepoTestCmd reads the user-local test command for repo ("owner/repo") from
// dir, the test command root (~/.config/quorum/testcmd). The file holds one
// shell command; the offline babysit loop runs it in the worktree after every
// fix round. It is the personal override: a missing file falls back to the
// repository's own tracked .quorum/testcmd, which the pipeline reads from the
// base branch so the change under review cannot weaken its own gate.
// set is true when the file exists, including when it explicitly contains no
// command and therefore disables the fallback gate.
func RepoTestCmd(dir, repo string) (cmd string, set bool, err error) {
	if strings.Contains(repo, "..") {
		return "", false, nil
	}
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(repo)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(b)), true, nil
}

// RepoQuickCheck reads the user-local quick check for repo from dir
// (~/.config/quorum/quickcheck), which works like the test command root.
func RepoQuickCheck(dir, repo string) (cmd string, set bool, err error) {
	return RepoTestCmd(dir, repo)
}
