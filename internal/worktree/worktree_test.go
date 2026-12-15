package worktree

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/daltoniam/fbloop/internal/config"
)

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func TestCreate(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "app")
	run(t, root, "init", "-q", "-b", "main", repo)
	run(t, repo, "commit", "-q", "--allow-empty", "-m", "init")

	ctx := context.Background()
	cfg := config.Repo{Name: "app", Path: repo}
	a, err := Git{}.Create(ctx, cfg, "<@U1> Fix the signup page!")
	if err != nil {
		t.Fatal(err)
	}
	if a.Base != "main" || !strings.HasPrefix(a.Branch, "fbloop/fix-the-signup-page-") || filepath.Dir(a.Dir) != repo+"-worktrees" {
		t.Fatalf("created %+v", a)
	}
	if got := Branch(ctx, a.Dir); got != a.Branch {
		t.Fatalf("worktree on %q, want %q", got, a.Branch)
	}

	cfg.WorktreeDir = filepath.Join(root, "wts")
	b, err := Git{}.Create(ctx, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(b.Dir) != cfg.WorktreeDir || !strings.HasPrefix(b.Branch, "fbloop/task-") {
		t.Fatalf("created %+v", b)
	}

	if _, err := (Git{}).Create(ctx, config.Repo{Name: "x", Path: filepath.Join(root, "missing")}, "x"); err == nil {
		t.Fatal("expected an error for a missing repo")
	}
}

func TestSlug(t *testing.T) {
	s := Slug("<@U123> can you make the CSV export include <#C1|general> timezones and dates please")
	if !strings.HasPrefix(s, "can-you-make-the-csv-") || len(s) > 40 {
		t.Fatalf("slug %q", s)
	}
}
