package git

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Exec struct {
	dir string
}

// Keep squash detection bounded; exact per-commit matches are handled by git cherry first.
const squashPatchScanLimit = 100

// Branches further ahead of the merge base than this are never treated as
// squash-merged: their diffs can be gigabytes and take minutes to hash.
var squashBranchCommitLimit = 500

func NewExec(dir string) *Exec {
	return &Exec{dir: dir}
}

func (g *Exec) WorktreeListPorcelain() ([]byte, error) {
	return g.run(g.dir, "worktree", "list", "--porcelain")
}

func (g *Exec) AvailableBaseRefs(candidates []string) ([]string, error) {
	var refs []string
	for _, candidate := range candidates {
		_, err := g.run(g.dir, "rev-parse", "--verify", "--quiet", candidate+"^{commit}")
		if err == nil {
			refs = append(refs, candidate)
			continue
		}
		if exitCode(err) == 1 {
			continue
		}
		return nil, err
	}
	return refs, nil
}

func (g *Exec) MergedIntoAny(branch string, baseRefs []string) (bool, error) {
	for _, base := range baseRefs {
		merged, err := g.isAncestor(branch, base)
		if err != nil {
			return false, err
		}
		if merged {
			return true, nil
		}

		merged, err = g.hasEquivalentPatches(branch, base)
		if err != nil {
			return false, err
		}
		if merged {
			return true, nil
		}
	}
	return false, nil
}

func (g *Exec) isAncestor(branch string, base string) (bool, error) {
	_, err := g.run(g.dir, "merge-base", "--is-ancestor", branch, base)
	if err == nil {
		return true, nil
	}
	if exitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

func (g *Exec) hasEquivalentPatches(branch string, base string) (bool, error) {
	out, err := g.run(g.dir, "rev-list", "--count", base+".."+branch)
	if err != nil {
		return false, err
	}
	ahead, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return false, fmt.Errorf("parse rev-list count %q: %w", out, err)
	}
	if ahead > squashBranchCommitLimit {
		return false, nil
	}

	merged, err := g.allBranchCommitsHaveEquivalentPatch(branch, base)
	if err != nil || merged {
		return merged, err
	}
	return g.branchDiffMatchesBaseCommit(branch, base)
}

func (g *Exec) allBranchCommitsHaveEquivalentPatch(branch string, base string) (bool, error) {
	out, err := g.run(g.dir, "cherry", base, branch)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "+") {
			return false, nil
		}
		if !strings.HasPrefix(line, "-") {
			return false, fmt.Errorf("parse git cherry output line %q", line)
		}
	}
	return true, nil
}

func (g *Exec) branchDiffMatchesBaseCommit(branch string, base string) (bool, error) {
	out, err := g.run(g.dir, "merge-base", branch, base)
	if err != nil {
		return false, err
	}
	mergeBase := strings.TrimSpace(string(out))
	if mergeBase == "" {
		return false, fmt.Errorf("merge-base %s %s returned empty output", branch, base)
	}

	branchPatchIDs, err := g.streamPatchIDs("diff", mergeBase, branch)
	if err != nil || len(branchPatchIDs) == 0 {
		return false, err
	}
	var branchPatchID string
	for patchID := range branchPatchIDs {
		branchPatchID = patchID
	}

	basePatchIDs, err := g.streamPatchIDs("log", "--first-parent", "--max-count="+strconv.Itoa(squashPatchScanLimit), "--format=medium", "--patch", mergeBase+".."+base)
	if err != nil {
		return false, err
	}
	return basePatchIDs[branchPatchID], nil
}

// streamPatchIDs pipes `git <args>` straight into `git patch-id --stable` so a
// large diff is never held in memory.
func (g *Exec) streamPatchIDs(args ...string) (map[string]bool, error) {
	producer := exec.Command("git", args...)
	producer.Dir = g.dir
	var producerErr bytes.Buffer
	producer.Stderr = &producerErr

	hasher := exec.Command("git", "patch-id", "--stable")
	hasher.Dir = g.dir
	pipe, err := producer.StdoutPipe()
	if err != nil {
		return nil, err
	}
	hasher.Stdin = pipe
	var hasherOut, hasherErr bytes.Buffer
	hasher.Stdout = &hasherOut
	hasher.Stderr = &hasherErr

	if err := producer.Start(); err != nil {
		return nil, err
	}
	if err := hasher.Start(); err != nil {
		_ = producer.Process.Kill()
		_ = producer.Wait()
		return nil, err
	}
	hashErr := hasher.Wait()
	if hashErr != nil {
		_ = producer.Process.Kill()
	}
	if err := producer.Wait(); err != nil && hashErr == nil {
		return nil, commandError{args: args, output: producerErr.Bytes(), err: err}
	}
	if hashErr != nil {
		return nil, commandError{args: []string{"patch-id", "--stable"}, output: hasherErr.Bytes(), err: hashErr}
	}

	patchIDs := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(hasherOut.String()), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		patchIDs[fields[0]] = true
	}
	return patchIDs, nil
}

func (g *Exec) IsDirty(worktreePath string) (bool, error) {
	out, err := g.run(worktreePath, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return len(bytes.TrimSpace(out)) != 0, nil
}

func (g *Exec) LastCommit(worktreePath string) (int64, string, error) {
	out, err := g.run(worktreePath, "log", "-1", "--format=%ct%x00%s")
	if err != nil {
		return 0, "", err
	}

	parts := bytes.SplitN(bytes.TrimSuffix(out, []byte("\n")), []byte{0}, 2)
	if len(parts) != 2 {
		return 0, "", fmt.Errorf("parse last commit: expected unix seconds and subject, got %q", out)
	}
	unixSeconds, err := strconv.ParseInt(string(parts[0]), 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("parse last commit unix seconds %q: %w", parts[0], err)
	}
	return unixSeconds, string(parts[1]), nil
}

func (g *Exec) RemoveWorktree(path string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, path)
	_, err := g.run(g.dir, args...)
	return err
}

func (g *Exec) DeleteBranch(branch string) error {
	_, err := g.run(g.dir, "branch", "-D", branch)
	return err
}

// HeadContainedIn returns the first base ref, then local or remote branch,
// that contains the worktree's HEAD, or "" if no ref does.
func (g *Exec) HeadContainedIn(worktreePath string, baseRefs []string) (string, error) {
	out, err := g.run(worktreePath, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(out))
	for _, base := range baseRefs {
		ok, err := g.isAncestor(head, base)
		if err != nil {
			return "", err
		}
		if ok {
			return base, nil
		}
	}
	out, err = g.run(g.dir, "for-each-ref", "--contains", head, "--count=1", "--format=%(refname:short)", "refs/heads", "refs/remotes")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// dirtyFileStatLimit bounds how many uncommitted paths LastActivity stats.
const dirtyFileStatLimit = 500

// LastActivity returns the newest mtime among the worktree's HEAD and reflog
// and its uncommitted files. It never writes to the repository.
func (g *Exec) LastActivity(worktreePath string) (time.Time, error) {
	out, err := g.run(worktreePath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return time.Time{}, err
	}
	adminDir := strings.TrimSpace(string(out))
	var newest time.Time
	consider := func(path string) {
		if info, err := os.Lstat(path); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	consider(filepath.Join(adminDir, "HEAD"))
	consider(filepath.Join(adminDir, "logs", "HEAD"))

	out, err = g.run(worktreePath, "--no-optional-locks", "status", "--porcelain", "-z")
	if err != nil {
		return time.Time{}, err
	}
	fields := strings.Split(string(out), "\x00")
	for i, n := 0, 0; i < len(fields) && n < dirtyFileStatLimit; i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		consider(filepath.Join(worktreePath, f[3:]))
		n++
		if f[0] == 'R' || f[0] == 'C' {
			i++
		}
	}
	return newest, nil
}

func (g *Exec) UpdateRef(ref, sha string) error {
	_, err := g.run(g.dir, "update-ref", ref, sha)
	return err
}

func (g *Exec) PruneWorktrees() error {
	_, err := g.run(g.dir, "worktree", "prune")
	return err
}

// SalvagePatch returns a binary diff of tracked and untracked (non-ignored)
// changes against HEAD, using a throwaway index so the worktree is untouched.
func (g *Exec) SalvagePatch(worktreePath string) ([]byte, error) {
	tmp, err := os.MkdirTemp("", "chainsaw-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}

	if _, err := g.runEnv(worktreePath, env, "read-tree", "HEAD"); err != nil {
		return nil, err
	}
	if _, err := g.runEnv(worktreePath, env, "add", "-A"); err != nil {
		return nil, err
	}
	cmd := exec.Command("git", "diff", "--cached", "--binary", "HEAD")
	cmd.Dir = worktreePath
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, commandError{args: []string{"diff", "--cached", "--binary", "HEAD"}, output: stderr.Bytes(), err: err}
	}
	return out, nil
}

func (g *Exec) run(dir string, args ...string) ([]byte, error) {
	return g.runEnv(dir, nil, args...)
}

func (g *Exec) runEnv(dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, commandError{args: args, output: out, err: err}
	}
	return out, nil
}

type commandError struct {
	args   []string
	output []byte
	err    error
}

func (e commandError) Error() string {
	out := strings.TrimSpace(string(e.output))
	if out == "" {
		return fmt.Sprintf("git %v failed: %v", e.args, e.err)
	}
	return fmt.Sprintf("git %v failed: %v\n%s", e.args, e.err, out)
}

func (e commandError) Unwrap() error {
	return e.err
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}
