// Package worktree creates git worktrees for new work picked up from Slack.
package worktree

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/daltoniam/fbloop/internal/config"
)

// Created describes a new worktree.
type Created struct {
	Dir    string
	Branch string
	Base   string
}

// Git creates worktrees with the git CLI.
type Git struct{}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // args built by fbloop
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// Branch returns the current branch of a worktree, or "" if unknown.
func Branch(ctx context.Context, dir string) string {
	b, err := git(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil || b == "HEAD" {
		return ""
	}
	return b
}

// Create makes a new branch and worktree for name, starting from the repo's
// base branch (fetched from origin when possible).
func (Git) Create(ctx context.Context, repo config.Repo, name string) (Created, error) {
	path := config.ExpandHome(repo.Path)
	if _, err := git(ctx, path, "rev-parse", "--git-dir"); err != nil {
		return Created{}, fmt.Errorf("repo %s: %w", repo.Name, err)
	}
	base := repo.Base
	if base == "" {
		if head, err := git(ctx, path, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
			base = strings.TrimPrefix(head, "origin/")
		} else if cur := Branch(ctx, path); cur != "" {
			base = cur
		} else {
			return Created{}, errors.New("cannot tell the base branch; set base in the repo config")
		}
	}
	start := base
	if _, err := git(ctx, path, "fetch", "--quiet", "origin", base); err == nil {
		start = "origin/" + base
	}

	slug := Slug(name)
	branch := "fbloop/" + slug
	root := repo.WorktreeDir
	if root == "" {
		root = filepath.Clean(path) + "-worktrees"
	}
	root = config.ExpandHome(root)
	dir := filepath.Join(root, slug)
	for i := 2; ; i++ {
		_, branchErr := git(ctx, path, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		_, dirErr := os.Stat(dir)
		if branchErr != nil && errors.Is(dirErr, os.ErrNotExist) {
			break
		}
		if i > 50 {
			return Created{}, fmt.Errorf("no free branch name for %s", slug)
		}
		branch = fmt.Sprintf("fbloop/%s-%d", slug, i)
		dir = filepath.Join(root, fmt.Sprintf("%s-%d", slug, i))
	}
	if err := os.MkdirAll(root, 0o755); err != nil { //nolint:gosec // worktrees are normal source directories
		return Created{}, err
	}
	if _, err := git(ctx, path, "worktree", "add", "-b", branch, dir, start); err != nil {
		return Created{}, err
	}
	return Created{Dir: dir, Branch: branch, Base: base}, nil
}

var (
	mentionRe = regexp.MustCompile(`<[@#!][^>]*>`)
	nonWordRe = regexp.MustCompile(`[^a-z0-9]+`)
)

// Slug turns message text into a short branch-safe name with a random
// suffix.
func Slug(text string) string {
	words := strings.Fields(nonWordRe.ReplaceAllString(strings.ToLower(mentionRe.ReplaceAllString(text, " ")), " "))
	var parts []string
	n := 0
	for _, w := range words {
		if len(parts) == 5 || n+len(w) > 32 {
			break
		}
		parts = append(parts, w)
		n += len(w) + 1
	}
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	suffix := hex.EncodeToString(b)
	if len(parts) == 0 {
		return "task-" + suffix
	}
	return strings.Join(parts, "-") + "-" + suffix
}
