package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/daltoniam/fbloop/internal/decide"
	"github.com/daltoniam/fbloop/internal/discovery"
)

// ShadowEntry records what fbloop would have done in shadow mode.
type ShadowEntry struct {
	Time      time.Time         `json:"time"`
	Source    string            `json:"source,omitempty"`
	Watch     string            `json:"watch,omitempty"`
	Worktree  string            `json:"worktree,omitempty"`
	Session   string            `json:"session,omitempty"`
	Repo      string            `json:"repo,omitempty"`
	Channel   string            `json:"channel,omitempty"`
	ThreadTS  string            `json:"thread_ts,omitempty"`
	Link      string            `json:"link"`
	Replies   []decide.Message  `json:"replies"`
	Result    decide.Result     `json:"result"`
	Prompt    string            `json:"prompt,omitempty"`
	Discovery *discovery.Result `json:"discovery,omitempty"`
	Reply     string            `json:"reply,omitempty"`
}

// ShadowPath is the shadow journal (JSON lines) inside the fbloop directory.
func ShadowPath(dir string) string { return filepath.Join(dir, "shadow.jsonl") }

func (l *Loop) journal(e ShadowEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.ShadowFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // path under the fbloop config dir
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	return err
}
