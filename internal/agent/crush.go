// Package agent drives Crush sessions: it looks up session metadata and
// resumes a session non-interactively with new feedback.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Crush struct {
	Path  string
	Model string
}

type SessionMeta struct {
	ID       string    `json:"id"`
	UUID     string    `json:"uuid"`
	Title    string    `json:"title"`
	Created  time.Time `json:"created"`
	Modified time.Time `json:"modified"`
}

func (c Crush) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Path, args...) //nolint:gosec // crush path comes from the user's own config
	cmd.Env = append(os.Environ(), "FBLOOP=1")
	return cmd
}

// Session returns metadata for a session ID.
func (c Crush) Session(ctx context.Context, id, cwd string) (SessionMeta, error) {
	return c.sessionJSON(ctx, cwd, "session", "show", id, "--json")
}

// LastSession returns the most recently used session for a directory.
func (c Crush) LastSession(ctx context.Context, cwd string) (SessionMeta, error) {
	return c.sessionJSON(ctx, cwd, "session", "last", "--json")
}

func (c Crush) sessionJSON(ctx context.Context, cwd string, args ...string) (SessionMeta, error) {
	args = append(args, "--cwd", cwd)
	cmd := c.command(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return SessionMeta{}, fmt.Errorf("crush %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	var wrapper struct {
		Meta SessionMeta `json:"meta"`
	}
	if err := json.Unmarshal(out, &wrapper); err != nil {
		return SessionMeta{}, fmt.Errorf("decode crush session output: %w", err)
	}
	if wrapper.Meta.ID == "" {
		return SessionMeta{}, errors.New("crush returned no session id")
	}
	return wrapper.Meta, nil
}

type RunResult struct {
	SessionID  string
	Output     string
	LogPath    string
	NeedsOwner string
	Done       string
	Started    time.Time
	Finished   time.Time
	ExitErr    error
	TimedOut   bool
}

const (
	markerNeedsOwner = "FBLOOP_NEEDS_OWNER:"
	markerDone       = "FBLOOP_DONE:"
)

// Resume continues a session with a prompt via `crush run --session`,
// skipping permission prompts. The full transcript is written to logPath.
func (c Crush) Resume(ctx context.Context, sessionID, cwd, prompt, logPath string, timeout time.Duration) RunResult {
	return c.run(ctx, sessionID, cwd, prompt, logPath, timeout)
}

// Start runs a prompt in a new Crush session in cwd and reports the new
// session's ID in RunResult.SessionID.
func (c Crush) Start(ctx context.Context, cwd, prompt, logPath string, timeout time.Duration) RunResult {
	res := c.run(ctx, "", cwd, prompt, logPath, timeout)
	if meta, err := c.LastSession(context.WithoutCancel(ctx), cwd); err == nil && !meta.Modified.Before(res.Started.Add(-time.Minute)) {
		res.SessionID = meta.ID
	}
	return res
}

func (c Crush) run(ctx context.Context, sessionID, cwd, prompt, logPath string, timeout time.Duration) RunResult {
	res := RunResult{Started: time.Now(), LogPath: logPath, SessionID: sessionID}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"run", "--cwd", cwd, "--quiet", "--yolo"}
	if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	cmd := c.command(ctx, args...)
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader(prompt)

	var buf bytes.Buffer
	var sink io.Writer = &buf
	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err == nil {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil { //nolint:gosec // log path built by fbloop
				defer f.Close()
				session := sessionID
				if session == "" {
					session = "(new)"
				}
				fmt.Fprintf(f, "# fbloop run %s\n# session %s in %s\n\n## prompt\n%s\n\n## output\n", res.Started.Format(time.RFC3339), session, cwd, prompt)
				sink = io.MultiWriter(&buf, f)
			}
		}
	}
	cmd.Stdout = sink
	cmd.Stderr = sink
	res.ExitErr = cmd.Run()
	res.Finished = time.Now()
	res.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	res.Output = buf.String()
	res.NeedsOwner, res.Done = ParseMarkers(res.Output)
	return res
}

// ParseMarkers extracts the last FBLOOP_NEEDS_OWNER / FBLOOP_DONE lines.
func ParseMarkers(output string) (needsOwner, done string) {
	sc := bufio.NewScanner(strings.NewReader(output))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(strings.Trim(sc.Text(), "`*_ "))
		if i := strings.Index(line, markerNeedsOwner); i >= 0 {
			needsOwner = strings.TrimSpace(line[i+len(markerNeedsOwner):])
			if needsOwner == "" {
				needsOwner = "the agent asked for you"
			}
		}
		if i := strings.Index(line, markerDone); i >= 0 {
			done = strings.TrimSpace(line[i+len(markerDone):])
		}
	}
	return needsOwner, done
}
