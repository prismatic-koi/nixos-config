// Package git provides helpers for querying git worktree state.
package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

// ErrNotAWorktree is returned by ResolveWorktreeGitDir when worktreePath's
// .git entry is a directory rather than a "gitdir: " pointer file — i.e. the
// path is a normal git clone, not a prism bare+worktree checkout. Callers
// must treat this as a distinguishable non-error condition (there is no
// private git-state dir to resolve), not the same as a malformed or missing
// pointer file, which remains a hard error.
var ErrNotAWorktree = errors.New("not a git worktree: .git is a directory")

// DiffStat holds a summary of uncommitted changes in a worktree.
type DiffStat struct {
	Files      int
	Insertions int
	Deletions  int
}

// String returns a compact representation, e.g. "3 files +42 -7".
// Returns an empty string if there are no changes.
func (d DiffStat) String() string {
	if d.Files == 0 {
		return ""
	}
	fileWord := "files"
	if d.Files == 1 {
		fileWord = "file"
	}
	return fmt.Sprintf("%d %s +%d -%d", d.Files, fileWord, d.Insertions, d.Deletions)
}

// Stat returns a DiffStat for the given directory, combining unstaged and
// staged changes relative to HEAD. Returns an error if dir is empty, does not
// exist, or is not a git repository, or if any underlying git command fails.
// A nil error with a zero DiffStat means the worktree is clean.
func Stat(dir string) (DiffStat, error) {
	if dir == "" {
		return DiffStat{}, fmt.Errorf("empty directory path")
	}

	// --numstat gives machine-readable "added\tdeleted\tfile" lines.
	// Collect both unstaged and staged, deduplicating by filename.
	seen := map[string]bool{}
	var total DiffStat
	var firstErr error

	repo, err := OpenDir(dir)
	if err != nil {
		return DiffStat{}, err
	}
	// --ignore-submodules=all on the command line: a submodule entry in
	// .gitmodules can override the config default, and a submodule status
	// runs git in the submodule, with its own config.
	for _, args := range [][]string{
		{"diff", "--numstat", "--ignore-submodules=all", "HEAD"},
		{"diff", "--numstat", "--ignore-submodules=all", "--cached"},
	} {
		out, err := repo.Command(context.Background(), args...).Output()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "\t", 3)
			if len(parts) < 3 {
				continue
			}
			filename := parts[2]
			ins, _ := strconv.Atoi(parts[0])
			del, _ := strconv.Atoi(parts[1])
			if !seen[filename] {
				seen[filename] = true
				total.Files++
				total.Insertions += ins
				total.Deletions += del
			}
		}
	}
	// Both commands must succeed for a valid result. If either failed, the stat
	// is unreliable — return the error so callers can distinguish "clean" from
	// "unknown".
	if firstErr != nil {
		return DiffStat{}, firstErr
	}
	return total, nil
}

// IsBareRepo returns true if dir contains a .bare entry (prism bare layout).
// Accepts both a directory (standard git clone --bare) and a regular file
// (gitdir pointer in alternate configurations) so the detection is consistent
// with cmd.deriveBareRoot.
func IsBareRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".bare"))
	return err == nil
}

// IsRawBareGitDir returns true if dir is itself a raw git bare repository
// (i.e. contains HEAD and objects/ directly, without a .bare wrapper).
// This is used to detect the container layout where the bare repo is mounted
// directly at /prism-git rather than being a project root containing .bare/.
func IsRawBareGitDir(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "objects")); err != nil {
		return false
	}
	return true
}

// IsRegularRepo returns true if dir is a regular (non-bare) git repo.
func IsRegularRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && !IsBareRepo(dir)
}

// IsInsideRegularRepo returns true if dir or any of its parents is a regular
// (non-bare) git repo. Mirrors the walk-up logic used by BareRoot.
func IsInsideRegularRepo(dir string) bool {
	p := dir
	for {
		if IsRegularRepo(p) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return false
}

// DefaultBranch returns the default branch name for a bare-layout repo.
// It tries refs/remotes/origin/HEAD first, then falls back to main/master.
func DefaultBranch(projectPath string) string {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return ""
	}
	ref, err := bare.Output("symbolic-ref", "refs/remotes/origin/HEAD")
	if err == nil && ref != "" {
		parts := strings.Split(ref, "/")
		return parts[len(parts)-1]
	}
	for _, branch := range []string{"main", "master"} {
		if err := bare.Run("rev-parse", "--verify", "refs/heads/"+branch); err == nil {
			return branch
		}
	}
	return ""
}

// Worktrees returns the list of worktree paths for a bare-layout repo,
// with the default branch worktree first.
func Worktrees(projectPath string) []string {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return nil
	}
	out, err := bare.Output("worktree", "list", "--porcelain")
	if err != nil {
		return nil
	}

	var worktrees []string
	var current string
	isBare := false
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			if current != "" && !isBare {
				worktrees = append(worktrees, current)
			}
			current = strings.TrimPrefix(line, "worktree ")
			isBare = false
		} else if strings.TrimSpace(line) == "bare" {
			isBare = true
		}
	}
	if current != "" && !isBare {
		worktrees = append(worktrees, current)
	}

	// Put default branch first.
	defaultBranch := DefaultBranch(projectPath)
	if defaultBranch != "" {
		defaultPath := filepath.Join(projectPath, defaultBranch)
		var others []string
		hasDefault := false
		for _, w := range worktrees {
			if w == defaultPath {
				hasDefault = true
			} else {
				others = append(others, w)
			}
		}
		if hasDefault {
			worktrees = append([]string{defaultPath}, others...)
		}
	}
	return worktrees
}

// CreatedWorktree describes the result of a successful CreateWorktree call,
// carrying what RollbackCreatedWorktree needs to undo the creation when a
// later spawn step fails.
type CreatedWorktree struct {
	// Path is the filesystem path of the created worktree.
	Path string
	// Branch is the branch the worktree was created at.
	Branch string
	// BranchForked is true only when CreateWorktree freshly forked the
	// branch from the repo's default branch (the `worktree add -b <branch>
	// <base>` path, taken when the branch existed neither locally nor on
	// the remote). It is false when the branch already existed locally and
	// false when the branch was checked out from a pre-existing remote
	// branch — in both cases the branch ref must survive a rollback.
	BranchForked bool
	// ForkPoint is the commit the branch pointed at immediately after
	// creation. Populated only when BranchForked is true;
	// RollbackCreatedWorktree deletes the branch only while its tip still
	// equals ForkPoint (i.e. no commits were made beyond the fork point).
	ForkPoint string
}

// CreateWorktree creates a new git worktree for a bare-layout repo.
// branchName must already be sanitised. Returns a CreatedWorktree describing
// what was created so callers can register a rollback.
func CreateWorktree(projectPath, branchName string) (CreatedWorktree, error) {
	return CreateWorktreeFrom(projectPath, branchName, "")
}

// ResolveForkBase fetches origin and returns the start point for a new
// branch: "origin/<default>" when the fetch succeeds and that ref exists.
// Otherwise it prints a warning to stderr that names the cause and returns
// the local default branch name ("HEAD" when there is none). It never moves
// the local default branch ref and never fails.
func ResolveForkBase(projectPath string) string {
	local := DefaultBranch(projectPath)
	if local == "" {
		local = "HEAD"
	}
	bare, err := OpenBare(projectPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: not fetching origin (%v); forking from local %s\n", err, local)
		return local
	}
	if err := FetchRemote(projectPath); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v; forking from local %s, which can be behind origin\n", err, local)
		return local
	}
	if local == "HEAD" {
		return local
	}
	remoteRef := "refs/remotes/origin/" + local
	if err := bare.Run("rev-parse", "--verify", remoteRef); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s does not exist after fetch; forking from local %s, which can be behind origin\n", remoteRef, local)
		return local
	}
	return "origin/" + local
}

// CreateWorktreeFrom is CreateWorktree with an explicit start point for a
// new branch. An empty base means ResolveForkBase, evaluated only when the
// branch is new. Callers that create several branches that must share one
// fork commit (abtest) resolve once and pass the result to each call.
func CreateWorktreeFrom(projectPath, branchName, base string) (CreatedWorktree, error) {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return CreatedWorktree{}, err
	}
	worktreePath := filepath.Join(projectPath, branchName)
	// git runs in the bare dir, so give it an absolute path.
	worktreeArg, err := filepath.Abs(worktreePath)
	if err != nil {
		return CreatedWorktree{}, err
	}

	// Check if branch already exists locally.
	localErr := bare.Run("rev-parse", "--verify", "refs/heads/"+branchName)
	if localErr == nil {
		// Branch exists locally — add worktree at that branch. The branch
		// pre-exists, so a rollback must never delete it.
		if out, err := bare.CombinedOutput("worktree", "add",
			worktreeArg, branchName); err != nil {
			return CreatedWorktree{}, fmt.Errorf("worktree add: %w: %s", err, out)
		}
		return CreatedWorktree{Path: worktreePath, Branch: branchName}, nil
	}

	// Check if branch exists on remote.
	remoteErr := bare.Run("rev-parse", "--verify", "refs/remotes/origin/"+branchName)
	if remoteErr == nil {
		// Track the remote branch. The local ref is created here (via -b),
		// but it checks out a pre-existing remote branch — a rollback must
		// not delete it (a failed `prism pr` keeps the PR branch and
		// loses only the worktree).
		if out, err := bare.CombinedOutput("worktree", "add",
			worktreeArg, "-b", branchName, "origin/"+branchName); err != nil {
			return CreatedWorktree{}, fmt.Errorf("worktree add (remote): %w: %s", err, out)
		}
		return CreatedWorktree{Path: worktreePath, Branch: branchName}, nil
	}

	// New branch — fork from default.
	if base == "" {
		base = ResolveForkBase(projectPath)
	}
	if out, err := bare.CombinedOutput("worktree", "add", "--no-track",
		"-b", branchName, worktreeArg, base); err != nil {
		return CreatedWorktree{}, fmt.Errorf("worktree add (new): %w: %s", err, out)
	}
	// Record the fork point so a rollback can prove the branch still has no
	// commits of its own before deleting it. If the lookup fails, stay
	// conservative: report the branch as not-forked so a rollback keeps it.
	forkPoint, fpErr := bare.Output("rev-parse", "--verify", "refs/heads/"+branchName)
	if fpErr != nil || forkPoint == "" {
		return CreatedWorktree{Path: worktreePath, Branch: branchName}, nil
	}
	return CreatedWorktree{
		Path:         worktreePath,
		Branch:       branchName,
		BranchForked: true,
		ForkPoint:    forkPoint,
	}, nil
}

// RollbackCreatedWorktree undoes a CreateWorktree call after a later step of
// a spawn fails. It removes the created worktree and then deletes
// the branch — but only when the branch was freshly forked by that
// CreateWorktree call AND its tip is still at the fork point (no commits
// were made on it). Branches that pre-existed locally, were checked out
// from a pre-existing remote branch, or have accumulated commits are never
// deleted.
//
// The rollback is idempotent: a worktree or branch that is already gone is
// treated as success. All failures are collected into a single returned
// error so the caller can log them; callers must never let this error mask
// the original spawn failure.
func RollbackCreatedWorktree(projectPath string, c CreatedWorktree) error {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return fmt.Errorf("rollback created worktree: %w", err)
	}
	var errs []string

	if err := RemoveWorktree(projectPath, c.Path); err != nil {
		// `git worktree remove` fails when the worktree is already
		// unregistered or its directory was deleted out from under git.
		// Both are already-unwound states: prune stale bookkeeping, then
		// report a failure only if the worktree is still registered.
		_ = bare.Run("worktree", "prune")
		if isWorktreeRegistered(projectPath, c.Path) {
			errs = append(errs, fmt.Sprintf("remove worktree %q: %v", c.Path, err))
		}
	}

	if c.BranchForked && c.Branch != "" {
		tip, tipErr := bare.Output("rev-parse", "--verify", "refs/heads/"+c.Branch)
		switch {
		case tipErr != nil:
			// Branch already gone — idempotent success.
		case tip != c.ForkPoint:
			// Commits were made beyond the fork point — keep the branch.
		default:
			if delErr := ForceDeleteBranch(projectPath, c.Branch); delErr != nil {
				errs = append(errs, fmt.Sprintf("delete branch %q: %v", c.Branch, delErr))
			}
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("rollback created worktree: %s", strings.Join(errs, "; "))
	}
	return nil
}

// isWorktreeRegistered reports whether path is still registered as a
// worktree of the bare-layout repo at projectPath. Both sides are
// symlink-resolved where possible so paths under symlinked prefixes (e.g.
// /tmp → /private/tmp on Darwin) compare equal; a path whose leaf no longer
// exists falls back to resolving its parent.
func isWorktreeRegistered(projectPath, path string) bool {
	want := resolvePathBestEffort(path)
	for _, w := range Worktrees(projectPath) {
		if resolvePathBestEffort(w) == want {
			return true
		}
	}
	return false
}

// resolvePathBestEffort resolves symlinks in p, falling back to resolving
// the parent directory when p itself no longer exists, and to a lexical
// Clean when neither resolves.
func resolvePathBestEffort(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if r, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(r, filepath.Base(p))
	}
	return filepath.Clean(p)
}

// convertToBareStepHook is called at each named step inside ConvertToBare.
// If it returns a non-nil error that error is returned as if the step itself
// failed, triggering rollback. The hook is nil in production and is set only
// by tests via the package-internal convertToBareTestHook variable.
var convertToBareStepHook func(step string) error

// ConvertToBare converts a regular git repo at dir to the prism bare+worktree
// layout in-place. progress receives human-readable step messages.
// Returns the path to the default-branch worktree on success.
func ConvertToBare(dir string, progress func(string)) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	barePath := filepath.Join(dir, ".bare")
	gitFile := filepath.Join(dir, ".git")
	origGit := filepath.Join(dir, ".git.orig")

	// A sandbox cannot record the .bare, so the host would refuse it.
	if inSandbox() {
		return "", fmt.Errorf("convert %s: %w", dir, ErrBareInSandbox)
	}

	// OpenBare refuses the converted root later, so refuse it before the
	// clone.
	if err := requireProjectRoot(dir); err != nil {
		return "", err
	}

	// A session in the root or above it can write the .bare that this makes
	// (#3381). convertPlainClone stops each session in the root first.
	if err := refuseSessionsAtOrAboveDir("convert "+dir, dir); err != nil {
		return "", err
	}

	progress("converting " + filepath.Base(dir) + " to bare+worktree layout...")

	src, err := OpenDir(dir)
	if err != nil {
		return "", err
	}

	// Detect current branch.
	headOut, err := src.Output("symbolic-ref", "--short", "HEAD")
	defaultBranch := "main"
	if err == nil && headOut != "" {
		defaultBranch = headOut
	}
	progress("  default branch: " + defaultBranch)

	// Get remote URL.
	remoteURL, err := src.Output("remote", "get-url", "origin")
	if err != nil || remoteURL == "" {
		return "", fmt.Errorf("could not get remote URL")
	}
	progress("  remote: " + remoteURL)

	// The root session of the clone can write the root, and it sets the
	// branch through .git/HEAD. An entry that it plants at the worktree
	// path, for example a symlink to .bare, makes the move below write into
	// the target of that entry (#3361). So the worktree path must be new.
	if !filepath.IsLocal(defaultBranch) {
		return "", fmt.Errorf("convert %s: the branch %q is not a path inside the root", dir, defaultBranch)
	}
	topLevelPath := filepath.Join(dir, strings.SplitN(defaultBranch, "/", 2)[0])
	if _, err := os.Lstat(topLevelPath); err == nil {
		return "", fmt.Errorf("convert %s: %s exists, and the conversion moves the working tree there. Move it out of the root, then convert again", dir, topLevelPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("convert %s: %w", dir, err)
	}

	// Back up .git.
	if err := os.Rename(gitFile, origGit); err != nil {
		return "", fmt.Errorf("rename .git: %w", err)
	}

	// rollback restores the repo to its pre-conversion state. It is safe to
	// call at any point after .git has been renamed to .git.orig. After the
	// file-move loop completes, worktreePath and barePath may also be
	// populated; rollback removes them and moves files back to dir.
	//
	// rollback is idempotent: calling it when the state is already clean is a
	// no-op. If any individual step fails, the remaining steps are still
	// attempted, and the caller receives a combined error describing what
	// could not be cleaned up.
	var rollbackErr error
	rollback := func(worktreePath string) {
		var errs []string

		// If .git exists as a file/dir (the .bare pointer written mid-way),
		// remove it so we can restore .git.orig unconditionally.
		if info, e := os.Stat(gitFile); e == nil && !info.IsDir() {
			// It's the gitfile we wrote, not the original directory — remove it.
			if re := os.Remove(gitFile); re != nil {
				errs = append(errs, fmt.Sprintf("remove .git file: %v", re))
			}
		}

		// If worktreePath was populated, move entries back to dir.
		if worktreePath != "" {
			if entries, re := os.ReadDir(worktreePath); re == nil {
				for _, e := range entries {
					if e.Name() == ".git" {
						// The worktree .git file we may have written — just remove it.
						_ = os.Remove(filepath.Join(worktreePath, ".git"))
						continue
					}
					src := filepath.Join(worktreePath, e.Name())
					dst := filepath.Join(dir, e.Name())
					if re2 := os.Rename(src, dst); re2 != nil {
						errs = append(errs, fmt.Sprintf("move %s back: %v", e.Name(), re2))
					}
				}
			} else if !os.IsNotExist(re) {
				errs = append(errs, fmt.Sprintf("readdir worktree for rollback: %v", re))
			}
			// Remove the now-empty worktree directory (and any parent dirs for
			// slash-branch names like "feat/foo" whose "feat" dir was created).
			_ = os.Remove(worktreePath)
			// If branch contains a slash, also remove the top-level segment dir.
			_ = os.Remove(filepath.Join(dir, strings.SplitN(defaultBranch, "/", 2)[0]))
		}

		// Remove .bare.
		if _, e := os.Stat(barePath); e == nil {
			if re := forgetBare(barePath); re != nil {
				errs = append(errs, fmt.Sprintf("forget .bare: %v", re))
			}
			if re := os.RemoveAll(barePath); re != nil {
				errs = append(errs, fmt.Sprintf("remove .bare: %v", re))
			}
		}

		// Restore .git.orig → .git.
		if _, e := os.Stat(origGit); e == nil {
			if _, e2 := os.Stat(gitFile); e2 != nil {
				if re := os.Rename(origGit, gitFile); re != nil {
					errs = append(errs, fmt.Sprintf("rename .git.orig → .git: %v", re))
				}
			}
		}

		if len(errs) > 0 {
			rollbackErr = fmt.Errorf("rollback incomplete — manual recovery needed: %s",
				strings.Join(errs, "; "))
		}
	}

	// Clone bare.
	progress("  cloning bare repo (this may take a moment)...")
	if out, err := CloneCommand(dir, "--bare", remoteURL, barePath).
		CombinedOutput(); err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("bare clone failed: %w: %s", err, out)
	}
	progress("  bare clone done")

	if err := recordBare(barePath); err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", err
	}

	bare, err := OpenBare(dir)
	if err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", err
	}

	// Configure fetch refspec.
	progress("  configuring remote tracking refs...")
	if out, err := bare.CombinedOutput("config",
		"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("config fetch refspec: %w: %s", err, out)
	}
	if out, err := bare.CombinedOutput("fetch", "origin"); err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("fetch origin: %w: %s", err, out)
	}

	// Write .git pointer.
	if err := os.WriteFile(gitFile, []byte("gitdir: ./.bare\n"), 0o644); err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("write .git: %w", err)
	}

	// Set upstream.
	_ = bare.Run("branch", "--set-upstream-to", "origin/"+defaultBranch, defaultBranch)

	// Move working tree contents into <defaultBranch>/.
	// Make each dir of the worktree path with os.Mkdir, so that an entry
	// that appears at the path after the check above, a symlink included,
	// stops the conversion. Do not let rollback read such an entry: it moves
	// the entries of the worktree path into the root.
	progress("  moving working tree into " + defaultBranch + "/...")
	worktreePath := filepath.Join(dir, defaultBranch)
	var madeDirs []string
	p := dir
	for _, part := range strings.Split(filepath.Clean(defaultBranch), string(filepath.Separator)) {
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o755); err != nil {
			for i := len(madeDirs) - 1; i >= 0; i-- {
				_ = os.Remove(madeDirs[i])
			}
			rollback("")
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", fmt.Errorf("mkdir worktree: %w", err)
		}
		madeDirs = append(madeDirs, p)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		rollback("")
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("readdir: %w", err)
	}
	// topLevelBranchComponent is the first path segment of the branch name.
	// When the branch is "feat/foo", os.ReadDir returns "feat" as the entry
	// name (not "feat/foo"), so we skip based on that top-level segment.
	topLevelBranchComponent := strings.SplitN(defaultBranch, "/", 2)[0]
	skip := map[string]bool{".bare": true, ".git": true, ".git.orig": true, topLevelBranchComponent: true}
	for _, e := range entries {
		if skip[e.Name()] {
			continue
		}
		src := filepath.Join(dir, e.Name())
		dst := filepath.Join(worktreePath, e.Name())
		if err := os.Rename(src, dst); err != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", fmt.Errorf("move %s: %w", e.Name(), err)
		}
	}

	// Manually register the worktree instead of using `git worktree add --force`.
	// `git worktree add --force` refuses to adopt a directory that already contains
	// files, so we write the four worktree bookkeeping files by hand:
	//
	//   worktree/.git     – a gitfile whose content is "gitdir: <worktreesDir>",
	//                       telling git where this worktree's private state lives.
	//   worktrees/<b>/gitdir     – a relative path back to the worktree's .git
	//                              file, used by git to locate the working tree
	//                              from the bare repo side.
	//   worktrees/<b>/commondir  – contains "..", pointing at the bare repo so
	//                              the worktree shares objects, refs, and config.
	//   worktrees/<b>/HEAD       – the symbolic ref for the branch checked out in
	//                              this worktree (e.g. "ref: refs/heads/main").
	//
	// Git's internal worktrees directory uses the last path component of the branch
	// name as the directory name (i.e. "feat/foo" → worktrees/foo), matching the
	// behaviour of `git worktree add`. This is required: git worktree prune treats
	// any entry with a slash in its name as stale and removes it.
	//
	// This format has been validated against git 2.39, 2.43, and 2.47.
	progress("  registering worktree...")
	// Use the last path component as the worktrees entry name, matching git's own
	// naming convention for `git worktree add` with slash-containing branch names.
	worktreeEntryName := filepath.Base(defaultBranch)
	worktreesDir := filepath.Join(barePath, "worktrees", worktreeEntryName)
	if convertToBareStepHook != nil {
		if hookErr := convertToBareStepHook("mkdir-worktrees-dir"); hookErr != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", hookErr
		}
	}
	if err := os.MkdirAll(worktreesDir, 0o755); err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("mkdir worktrees dir: %w", err)
	}

	worktreeGitFile := filepath.Join(worktreePath, ".git")
	gitdirFile := filepath.Join(worktreesDir, "gitdir")

	// Write a relative gitdir pointer so the worktree remains functional if the
	// repo root is moved or accessed through a different path.
	relWorktreesDir, err := filepath.Rel(worktreePath, worktreesDir)
	if err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("compute worktree gitdir rel path: %w", err)
	}
	if convertToBareStepHook != nil {
		if hookErr := convertToBareStepHook("write-worktree-git"); hookErr != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", hookErr
		}
	}
	if err := os.WriteFile(worktreeGitFile,
		[]byte("gitdir: "+relWorktreesDir+"\n"), 0o644); err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("write worktree .git: %w", err)
	}
	// Write a relative back-pointer from worktreesDir to the worktree .git file,
	// keeping the registration relocatable.
	relWorktreeGitFile, err := filepath.Rel(worktreesDir, worktreeGitFile)
	if err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("compute gitdir rel path: %w", err)
	}
	if convertToBareStepHook != nil {
		if hookErr := convertToBareStepHook("write-gitdir"); hookErr != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", hookErr
		}
	}
	if err := os.WriteFile(gitdirFile,
		[]byte(relWorktreeGitFile+"\n"), 0o644); err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("write gitdir: %w", err)
	}
	// commondir must be a relative path from worktreesDir back to barePath.
	// Since worktreesDir is always exactly one level under barePath/worktrees/,
	// this is always "../.." regardless of slashes in the branch name.
	commondirRel, err := filepath.Rel(worktreesDir, barePath)
	if err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("compute commondir rel path: %w", err)
	}
	if convertToBareStepHook != nil {
		if hookErr := convertToBareStepHook("write-commondir"); hookErr != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", hookErr
		}
	}
	if err := os.WriteFile(filepath.Join(worktreesDir, "commondir"),
		[]byte(commondirRel+"\n"), 0o644); err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("write commondir: %w", err)
	}
	if convertToBareStepHook != nil {
		if hookErr := convertToBareStepHook("write-head"); hookErr != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", hookErr
		}
	}
	if err := os.WriteFile(filepath.Join(worktreesDir, "HEAD"),
		[]byte("ref: refs/heads/"+defaultBranch+"\n"), 0o644); err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("write HEAD: %w", err)
	}

	// Prune stale entries.
	_ = bare.Run("worktree", "prune")

	// Populate the index from the branch HEAD so the worktree is not treated
	// as fully untracked. Manual worktree registration skips this step that
	// `git worktree add` normally performs.
	// Must use the worktree-specific gitdir (worktreesDir) so that read-tree
	// writes to .bare/worktrees/<branch>/index, not the bare repo's own index.
	progress("  populating index...")
	if convertToBareStepHook != nil {
		if hookErr := convertToBareStepHook("read-tree"); hookErr != nil {
			rollback(worktreePath)
			if rollbackErr != nil {
				progress("  WARNING: " + rollbackErr.Error())
			}
			return "", hookErr
		}
	}
	wt, err := OpenWorktree(dir, worktreePath)
	if err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("read-tree: %w", err)
	}
	if out, err := wt.CombinedOutput("read-tree", "HEAD"); err != nil {
		rollback(worktreePath)
		if rollbackErr != nil {
			progress("  WARNING: " + rollbackErr.Error())
		}
		return "", fmt.Errorf("read-tree: %w: %s", err, out)
	}

	// Remove backed-up .git.orig only after all steps have succeeded, so that
	// rollback can restore it if read-tree (or a prior step) fails.
	for _, candidate := range []string{origGit, filepath.Join(worktreePath, ".git.orig")} {
		_ = os.RemoveAll(candidate)
	}

	progress("  done — worktree at " + worktreePath)
	return worktreePath, nil
}

var (
	reSep     = regexp.MustCompile(`[\s/_]+`)
	reInvalid = regexp.MustCompile(`[^a-z0-9\-.]`)
	reMulti   = regexp.MustCompile(`-{2,}`)
)

// SanitiseBranch converts free-form text to a valid git branch name,
// e.g. "Fix login Bug" → "fix-login-bug".
func SanitiseBranch(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = reSep.ReplaceAllString(s, "-")
	s = reInvalid.ReplaceAllString(s, "")
	s = reMulti.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	return s
}

// BranchExists returns true if branch exists in the bare-layout repo at projectPath.
func BranchExists(projectPath, branch string) bool {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return false
	}
	return bare.Run("rev-parse", "--verify", "refs/heads/"+branch) == nil
}

// BranchMerged returns true if branch is fully merged into defaultBranch.
func BranchMerged(projectPath, branch, defaultBranch string) bool {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return false
	}
	out, err := bare.Output("branch", "--merged", defaultBranch)
	if err != nil {
		return false
	}
	for _, b := range strings.Split(out, "\n") {
		if strings.TrimLeft(strings.TrimSpace(b), "* ") == branch {
			return true
		}
	}
	return false
}

// DeleteBranch deletes the branch in the bare-layout repo (safe delete).
// Returns an error if the branch is not merged; caller should use ForceDeleteBranch if needed.
func DeleteBranch(projectPath, branch string) error {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return err
	}
	out, err := bare.CombinedOutput("branch", "-d", branch)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ForceDeleteBranch force-deletes the branch.
func ForceDeleteBranch(projectPath, branch string) error {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return err
	}
	out, err := bare.CombinedOutput("branch", "-D", branch)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// RemoveWorktree removes a worktree from the bare-layout repo (force).
func RemoveWorktree(projectPath, worktreePath string) error {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return err
	}
	// git runs in the bare dir, so give it an absolute path.
	worktreeArg, err := filepath.Abs(worktreePath)
	if err != nil {
		return err
	}
	out, err := bare.CombinedOutput("worktree", "remove", "--force", worktreeArg)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// FetchRemote runs git fetch origin for a bare-layout repo.
func FetchRemote(projectPath string) error {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return err
	}
	out, err := bare.CombinedOutput("fetch", "origin")
	if err != nil {
		return fmt.Errorf("fetch origin: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PRBranch uses the gh CLI to return the head branch name for a given PR number
// in the repo at projectPath.
func PRBranch(projectPath, prNumber string) (string, error) {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return "", err
	}
	// Resolve the remote URL so gh knows which repo to query.
	remoteURL, err := bare.Output("remote", "get-url", "origin")
	if err != nil || remoteURL == "" {
		return "", fmt.Errorf("could not determine remote URL")
	}
	gh := exec.Command("gh", "pr", "view", prNumber,
		"--repo", remoteURL, "--json", "headRefName", "--jq", ".headRefName")
	gh.Env = bare.Env(os.Environ())
	out, err := gh.Output()
	if err != nil {
		return "", fmt.Errorf("gh pr view: %w", err)
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" {
		return "", fmt.Errorf("could not determine branch for PR %s", prNumber)
	}
	return branch, nil
}

// OriginRemoteURL returns the `origin` remote URL for the bare-layout repo at
// projectPath. Returns "" (and a nil error is not guaranteed) when the remote
// cannot be read; callers that only need forge classification can ignore the
// error and treat "" as "assume GitHub".
func OriginRemoteURL(projectPath string) (string, error) {
	bare, err := OpenBare(projectPath)
	if err != nil {
		return "", err
	}
	return bare.Output("remote", "get-url", "origin")
}

// FetchGitLabMRBranch fetches the source branch of gitlab.com merge request
// <iid> into the bare-layout repo at projectPath and returns its local branch
// name, ready to hand to CreateWorktree.
//
// It mirrors the GitHub `prism pr` flow (FetchRemote + PRBranch) for GitLab:
//   - resolve the MR source branch name from glab (the target of the fetch);
//   - fetch the MR head ref `merge-requests/<iid>/head` into a local branch of
//     that name, force-updating it so a re-run stays idempotent.
//
// The `merge-requests/<iid>/head` ref is fetched (rather than the source
// branch by name) so the flow works for fork-sourced MRs too, where the
// source branch does not exist on origin. resolveSourceBranch is the glab
// seam; production passes the real glab lookup.
func FetchGitLabMRBranch(projectPath, iid string, resolveSourceBranch func(iid string) (string, error)) (string, error) {
	sourceBranch, err := resolveSourceBranch(iid)
	if err != nil {
		return "", fmt.Errorf("resolve MR source branch: %w", err)
	}
	sourceBranch = strings.TrimSpace(sourceBranch)
	if sourceBranch == "" {
		return "", fmt.Errorf("could not determine source branch for MR %s", iid)
	}
	bare, err := OpenBare(projectPath)
	if err != nil {
		return "", err
	}
	refspec := fmt.Sprintf("+refs/merge-requests/%s/head:refs/heads/%s", iid, sourceBranch)
	if out, fErr := bare.CombinedOutput("fetch", "origin", refspec); fErr != nil {
		return "", fmt.Errorf("fetch MR %s head ref: %w: %s", iid, fErr, strings.TrimSpace(string(out)))
	}
	return sourceBranch, nil
}

// ResolveWorktreeGitDir returns the absolute path to worktreePath's private
// git-state directory (the entry under <bareRoot>/.bare/worktrees/<name>),
// by reading the authoritative pointer recorded in worktreePath's own .git
// file rather than deriving the name from filepath.Base(worktreePath).
//
// Git does not always name a worktree's registry entry after the worktree's
// basename — when two worktrees have colliding basenames (e.g. "feat/login"
// and "bugfix/login" both basename to "login"), git deduplicates with a
// numeric suffix ("login", "login1", ...). Deriving the name by basename
// therefore silently resolves to the WRONG worktree's git-state directory
// for every colliding worktree after the first.
//
// The worktree's .git file is always the single authoritative source: it
// contains a line "gitdir: <path>", where <path> may be absolute or relative
// to worktreePath. This function reads that line and resolves it to an
// absolute path.
//
// Returns an error if worktreePath's .git file is missing, unreadable, or
// malformed (no "gitdir: " line) — callers must treat that as a real error,
// not silently skip the resolution. Skipping on error (for example behind an
// os.Stat guard) masks this class of bug when combined with a derived-and-wrong
// path.
//
// If worktreePath is not a git worktree at all — i.e. its .git entry is a
// directory, as in a normal (non-bare+worktree) clone — this returns
// ErrNotAWorktree, a distinguishable sentinel that callers can check with
// errors.Is. That case is not an error condition for the caller: it means
// "there is no private git-state dir to resolve", not "resolution failed".
// A .git pointer FILE that is missing, unreadable, or malformed (no
// "gitdir: " line) is still a hard error — see the doc comment above.
func ResolveWorktreeGitDir(worktreePath string) (string, error) {
	gitFile := filepath.Join(worktreePath, ".git")

	if info, statErr := os.Lstat(gitFile); statErr == nil && info.IsDir() {
		return "", ErrNotAWorktree
	}

	data, err := os.ReadFile(gitFile)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", gitFile, err)
	}

	const prefix = "gitdir: "
	var pointer string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, prefix) {
			pointer = strings.TrimSpace(strings.TrimPrefix(line, prefix))
			break
		}
	}
	if pointer == "" {
		return "", fmt.Errorf("%s: no %q line found", gitFile, prefix)
	}

	if filepath.IsAbs(pointer) {
		return filepath.Clean(pointer), nil
	}
	return filepath.Clean(filepath.Join(worktreePath, pointer)), nil
}

// BareRoot walks up from worktreePath to find the nearest ancestor with a
// .bare subdirectory (the prism bare repo root). Returns empty string if not
// found. Starts at the parent of worktreePath because the path itself is a
// worktree directory, not the bare root.
func BareRoot(worktreePath string) string {
	p := filepath.Dir(worktreePath)
	for {
		if IsBareRepo(p) {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return ""
}

// DefaultBranchFromBareRoot is like DefaultBranch but the arg is the bare root
// (dir containing .bare), not the project path passed to DefaultBranch.
// Actually DefaultBranch already expects the project dir (parent of .bare),
// so this is an alias kept for clarity at call sites.
func DefaultBranchFromBareRoot(bareRoot string) string {
	return DefaultBranch(bareRoot)
}

// SymbolicRef returns the symbolic ref HEAD points to in worktree (e.g.
// "refs/heads/feat/my-thing"). Returns an error if HEAD is detached or the
// directory is not a git repo.
func SymbolicRef(worktree string) (string, error) {
	repo, err := OpenDir(worktree)
	if err != nil {
		return "", err
	}
	return repo.Output("symbolic-ref", "HEAD")
}

// ShortHash returns the abbreviated commit hash for HEAD in worktree.
// Returns an error if the directory is not a git repo.
func ShortHash(worktree string) (string, error) {
	repo, err := OpenDir(worktree)
	if err != nil {
		return "", err
	}
	return repo.Output("rev-parse", "--short", "HEAD")
}

// mkdirAllMade runs os.MkdirAll for dir and returns the dirs that it made,
// the innermost first.
func mkdirAllMade(dir string) ([]string, error) {
	var missing []string
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			break
		}
		missing = append(missing, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		removeEmptyDirs(missing)
		return nil, err
	}
	return missing, nil
}

// removeEmptyDirs removes each dir in dirs, in order, if it is empty.
func removeEmptyDirs(dirs []string) {
	for _, d := range dirs {
		_ = os.Remove(d)
	}
}

// ErrCloneTargetNotEmpty is returned when the target of CloneWorktree exists
// and is not empty.
var ErrCloneTargetNotEmpty = errors.New("target directory exists and is not empty")

// CloneTargetLock takes the lock on dir, the target of a clone. While the
// lock is held, no session can start in dir. It returns an error when it
// cannot take the lock, or when a session is in dir. When it holds the
// lock, it returns the release, also with an error. A nil release means
// that it holds no lock.
type CloneTargetLock func(dir string) (release func(), err error)

var cloneTargetLockSource atomic.Pointer[CloneTargetLock]

// SetCloneTargetLockSource sets the CloneTargetLock of CloneWorktree.
// internal/session sets it in its init, because internal/git cannot import
// internal/session.
func SetCloneTargetLockSource(lock CloneTargetLock) {
	cloneTargetLockSource.Store(&lock)
}

// SetCloneTargetLockForTest makes lock the CloneTargetLock of CloneWorktree
// until restore, for a test control that clones with no real lock. lock
// must not be nil.
func SetCloneTargetLockForTest(lock CloneTargetLock) (restore func()) {
	prev := cloneTargetLockSource.Swap(&lock)
	return func() { cloneTargetLockSource.Store(prev) }
}

// CloneWorktree clones repoURL into targetDir using the prism bare+worktree layout.
// progress receives human-readable step messages.
//
// targetDir must be missing or empty. On failure CloneWorktree removes only
// the paths that it made, so a file that is in targetDir is never removed.
//
// A session that starts in targetDir during the clone can write the .bare
// that the clone makes (#3388). So CloneWorktree holds the lock of
// SetCloneTargetLockSource on targetDir from before its checks to its end.
// After it asks for the lock, it removes a path that it made only while it
// holds the lock: without the lock, another clone can use targetDir.
func CloneWorktree(repoURL, targetDir string, progress func(string)) error {
	// The git commands below run in the bare dir, so the paths must be
	// absolute.
	targetDir, err := filepath.Abs(targetDir)
	if err != nil {
		return err
	}
	bareDir := filepath.Join(targetDir, ".bare")
	gitFile := filepath.Join(targetDir, ".git")

	// A sandbox cannot record the .bare, so the host would refuse it.
	if inSandbox() {
		return fmt.Errorf("clone into %s: %w", targetDir, ErrBareInSandbox)
	}

	made, err := mkdirAllMade(targetDir)
	if err != nil {
		return fmt.Errorf("mkdir %s: %w", targetDir, err)
	}
	// OpenBare refuses the new root later, so refuse it before the clone. A
	// project_specific root must exist for the check, so check after the
	// mkdir.
	if err := requireProjectRoot(targetDir); err != nil {
		removeEmptyDirs(made)
		return err
	}
	lockTarget := cloneTargetLockSource.Load()
	if lockTarget == nil {
		removeEmptyDirs(made)
		return fmt.Errorf("clone into %s: no lock of the clone target is set", targetDir)
	}
	release, err := (*lockTarget)(targetDir)
	if release != nil {
		defer release()
	}
	if err != nil {
		if release != nil {
			removeEmptyDirs(made)
		}
		return err
	}
	if entries, err := os.ReadDir(targetDir); err != nil {
		removeEmptyDirs(made)
		return fmt.Errorf("clone into %s: %w", targetDir, err)
	} else if len(entries) > 0 {
		return fmt.Errorf("clone into %s: %w", targetDir, ErrCloneTargetNotEmpty)
	}
	// A session in an empty target, or above it, can write the .bare that
	// this makes (#3381).
	if err := refuseSessionsAtOrAboveDir("clone into "+targetDir, targetDir); err != nil {
		removeEmptyDirs(made)
		return err
	}

	// created holds each path in targetDir that the clone made. A failed git
	// clone or git worktree add removes the paths that it made itself.
	var created []string
	recorded := false
	fail := func() {
		if recorded {
			_ = forgetBare(bareDir)
		}
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.RemoveAll(created[i])
		}
		removeEmptyDirs(made)
	}

	// Clone bare.
	progress("cloning " + repoURL + "...")
	if out, err := CloneCommand("", "--bare", repoURL, bareDir).
		CombinedOutput(); err != nil {
		fail()
		return fmt.Errorf("git clone --bare: %w: %s", err, out)
	}
	created = append(created, bareDir)
	if err := recordBare(bareDir); err != nil {
		fail()
		return err
	}
	recorded = true

	bare, err := OpenBare(targetDir)
	if err != nil {
		fail()
		return err
	}

	// Configure fetch refspec.
	if out, err := bare.CombinedOutput("config",
		"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		fail()
		return fmt.Errorf("config fetch refspec: %w: %s", err, out)
	}

	if out, err := bare.CombinedOutput("fetch", "origin"); err != nil {
		fail()
		return fmt.Errorf("fetch origin: %w: %s", err, out)
	}

	// Write .git pointer.
	if err := writeNewFile(gitFile, []byte("gitdir: ./.bare\n"), &created); err != nil {
		fail()
		return fmt.Errorf("write .git: %w", err)
	}

	// Determine default branch from HEAD file.
	headContent, err := os.ReadFile(filepath.Join(bareDir, "HEAD"))
	if err != nil {
		fail()
		return fmt.Errorf("read HEAD: %w", err)
	}
	headStr := strings.TrimSpace(string(headContent))
	const prefix = "ref: refs/heads/"
	if !strings.HasPrefix(headStr, prefix) {
		fail()
		return fmt.Errorf("unexpected HEAD format: %s", headStr)
	}
	defaultBranch := strings.TrimPrefix(headStr, prefix)

	worktreeDir := filepath.Join(targetDir, defaultBranch)

	// Check whether the remote repo is truly empty (no commits on any branch).
	// We inspect all refs under refs/heads/ rather than just the default branch:
	// if the remote has commits on some branch (e.g. master) but HEAD was
	// renamed to main without yet pushing a commit, for-each-ref returns a
	// non-empty result and we correctly keep the non-empty path, which will
	// fail loudly if the specific default branch ref is missing.
	refsOut, err := bare.Output("for-each-ref", "--count=1", "refs/heads")
	if err != nil {
		fail()
		return fmt.Errorf("for-each-ref: %w", err)
	}
	isEmpty := refsOut == ""

	if isEmpty {
		// Empty repo — skip upstream tracking (no branch exists to track) and
		// create an orphan worktree so the user can make the first commit.
		progress("remote repository is empty — creating orphan worktree for '" + defaultBranch + "'...")
		if out, err := bare.CombinedOutput("worktree",
			"add", "--orphan", "-b", defaultBranch, worktreeDir); err != nil {
			fail()
			return fmt.Errorf("worktree add --orphan: %w: %s", err, out)
		}
		progress("done — orphan worktree at " + worktreeDir)
		progress("  hint: make a first commit and run: git push -u origin " + defaultBranch)
		return nil
	}

	// Set upstream tracking.
	progress("setting up tracking for branch '" + defaultBranch + "'...")
	if out, err := bare.CombinedOutput("branch",
		"--set-upstream-to", "origin/"+defaultBranch, defaultBranch); err != nil {
		fail()
		return fmt.Errorf("set upstream: %w: %s", err, out)
	}

	// Create default branch worktree.
	progress("creating worktree for branch '" + defaultBranch + "'...")
	if out, err := bare.CombinedOutput("worktree",
		"add", worktreeDir, defaultBranch); err != nil {
		fail()
		return fmt.Errorf("worktree add: %w: %s", err, out)
	}

	progress("done — " + targetDir + "/" + defaultBranch)
	return nil
}

// writeNewFile writes data to a new file at path, and adds path to created
// when it makes the file. It does not open a file that is there.
func writeNewFile(path string, data []byte, created *[]string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	*created = append(*created, path)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
