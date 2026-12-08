package git

// fork_base_3576_test.go — a new branch forks from a freshly fetched
// origin/<default>, never from a stale local default branch (#3576).

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func bareDir(p string) string { return filepath.Join(p, ".bare") }

func gitOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runGit(args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// advanceOrigin adds a commit to origin's main and returns its SHA.
func advanceOrigin(t *testing.T, projectPath string) string {
	t.Helper()
	origin := gitOut(t, "--git-dir", bareDir(projectPath), "config", "remote.origin.url")
	tree := gitOut(t, "--git-dir", origin, "rev-parse", "main^{tree}")
	c := exec.Command("git", "--git-dir", origin,
		"-c", "user.email=t@t", "-c", "user.name=T", "-c", "commit.gpgsign=false",
		"commit-tree", tree, "-p", "main", "-m", "ahead")
	out, err := c.Output()
	if err != nil {
		t.Fatalf("commit-tree: %v", err)
	}
	sha := strings.TrimSpace(string(out))
	gitOut(t, "--git-dir", origin, "update-ref", "refs/heads/main", sha)
	return sha
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		done <- b.String()
	}()
	fn()
	os.Stderr = old
	w.Close()
	return <-done
}

func TestCreateWorktree_NewBranch_ForksFromFetchedOrigin(t *testing.T) {
	p := setupBareLayoutRepo(t)
	localBefore := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/heads/main")
	ahead := advanceOrigin(t, p)

	created, err := CreateWorktree(p, "feat-fresh")
	if err != nil {
		t.Fatal(err)
	}
	tip := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/heads/feat-fresh")
	if tip != ahead || created.ForkPoint != ahead || !created.BranchForked {
		t.Errorf("tip=%s forkpoint=%s forked=%v, want %s", tip, created.ForkPoint, created.BranchForked, ahead)
	}
	if after := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/heads/main"); after != localBefore {
		t.Errorf("local main moved: %s -> %s", localBefore, after)
	}
	cfg, _ := exec.Command("git", "--git-dir", bareDir(p), "config", "--get-all", "branch.feat-fresh.merge").Output()
	if strings.TrimSpace(string(cfg)) != "" {
		t.Errorf("branch.feat-fresh.merge written: %q", cfg)
	}
	// Rollback still deletes the untouched fork.
	if err := RollbackCreatedWorktree(p, created); err != nil {
		t.Fatal(err)
	}
	if branchExists(t, p, "feat-fresh") {
		t.Error("rollback kept the fresh fork")
	}
}

func TestCreateWorktree_FetchFails_FallsBackWithWarning(t *testing.T) {
	p := setupBareLayoutRepo(t)
	local := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/heads/main")
	gitOut(t, "--git-dir", bareDir(p), "config", "remote.origin.url", filepath.Join(t.TempDir(), "missing"))

	var created CreatedWorktree
	var err error
	stderr := captureStderr(t, func() { created, err = CreateWorktree(p, "feat-nofetch") })
	if err != nil {
		t.Fatal(err)
	}
	if created.ForkPoint != local {
		t.Errorf("ForkPoint=%s want local main %s", created.ForkPoint, local)
	}
	if !strings.Contains(stderr, "warning") || !strings.Contains(stderr, "fetch origin") {
		t.Errorf("stderr lacks fetch warning: %q", stderr)
	}
}

func TestCreateWorktree_NoOriginDefault_FallsBackWithWarning(t *testing.T) {
	p := setupBareLayoutRepo(t)
	local := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/heads/main")
	// Fetch cannot recreate the ref when origin has no main: delete both.
	origin := gitOut(t, "--git-dir", bareDir(p), "config", "remote.origin.url")
	gitOut(t, "--git-dir", origin, "branch", "other", "main")
	gitOut(t, "--git-dir", origin, "symbolic-ref", "HEAD", "refs/heads/other")
	gitOut(t, "--git-dir", origin, "branch", "-D", "main")
	gitOut(t, "--git-dir", bareDir(p), "update-ref", "-d", "refs/remotes/origin/main")
	_ = exec.Command("git", "--git-dir", bareDir(p), "symbolic-ref", "--delete", "refs/remotes/origin/HEAD").Run()

	var created CreatedWorktree
	var err error
	stderr := captureStderr(t, func() { created, err = CreateWorktree(p, "feat-noref") })
	if err != nil {
		t.Fatal(err)
	}
	if created.ForkPoint != local {
		t.Errorf("ForkPoint=%s want local main %s", created.ForkPoint, local)
	}
	if !strings.Contains(stderr, "warning") || !strings.Contains(stderr, "origin/main") {
		t.Errorf("stderr lacks warning: %q", stderr)
	}
}

func TestCreateWorktreeFrom_SharedBase_SameCommit(t *testing.T) {
	p := setupBareLayoutRepo(t)
	ahead := advanceOrigin(t, p)
	base := ResolveForkBase(p)
	a, err := CreateWorktreeFrom(p, "leg-a", base)
	if err != nil {
		t.Fatal(err)
	}
	// Origin moves again; the second leg must still use the shared base.
	advanceOrigin(t, p)
	b, err := CreateWorktreeFrom(p, "leg-b", base)
	if err != nil {
		t.Fatal(err)
	}
	if a.ForkPoint != ahead || b.ForkPoint != ahead {
		t.Errorf("legs forked at %s and %s, want %s", a.ForkPoint, b.ForkPoint, ahead)
	}
}

func TestCreateWorktree_ExistingRemoteBranch_Unchanged(t *testing.T) {
	p := setupBareLayoutRepo(t, "feat-remote")
	want := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/remotes/origin/feat-remote")
	advanceOrigin(t, p)
	created, err := CreateWorktree(p, "feat-remote")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, "--git-dir", bareDir(p), "rev-parse", "refs/heads/feat-remote"); got != want || created.BranchForked {
		t.Errorf("got %s forked=%v, want %s not forked", got, created.BranchForked, want)
	}
}
