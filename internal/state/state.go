// Package state persists watched Slack threads in a JSON file guarded by an
// advisory file lock so the CLI and the daemon can update it concurrently.
package state

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

type Watch struct {
	ID        string `json:"id"`
	Permalink string `json:"permalink"`
	ChannelID string `json:"channel_id"`
	ThreadTS  string `json:"thread_ts"`
	TeamID    string `json:"team_id,omitempty"`
	Worktree  string `json:"worktree"`
	SessionID string `json:"session_id"`
	Note      string `json:"note,omitempty"`
	// Topic is a snippet of the thread's parent message, used to describe
	// this work when routing mentions.
	Topic   string    `json:"topic,omitempty"`
	Repo    string    `json:"repo,omitempty"`
	Branch  string    `json:"branch,omitempty"`
	Created time.Time `json:"created"`

	// LastTS is the newest thread message timestamp already handled.
	LastTS string `json:"last_ts"`
	// AgentTS lists messages posted as the owner by fbloop-launched runs, so
	// they are neither re-triaged nor mistaken for the owner taking over.
	AgentTS []string `json:"agent_ts,omitempty"`
	// SessionBaseline is the session's modified time after fbloop last
	// touched it; later modifications mean a human is using the session.
	SessionBaseline time.Time `json:"session_baseline,omitempty"`
	LastActivity    time.Time `json:"last_activity"`
	LastRun         *Run      `json:"last_run,omitempty"`
	Paused          bool      `json:"paused,omitempty"`
}

type Run struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Outcome  string    `json:"outcome"`
	Summary  string    `json:"summary,omitempty"`
	LogPath  string    `json:"log_path,omitempty"`
}

func (w *Watch) IsAgentTS(ts string) bool {
	for _, t := range w.AgentTS {
		if t == ts {
			return true
		}
	}
	return false
}

// AddAgentTS records agent-authored message timestamps, keeping the most
// recent 200.
func (w *Watch) AddAgentTS(ts ...string) {
	for _, t := range ts {
		if !w.IsAgentTS(t) {
			w.AgentTS = append(w.AgentTS, t)
		}
	}
	if n := len(w.AgentTS); n > 200 {
		w.AgentTS = w.AgentTS[n-200:]
	}
}

type State struct {
	Watches  []*Watch `json:"watches"`
	Mentions Mentions `json:"mentions"`
}

// Mentions tracks which Slack mentions of the owner have been handled.
type Mentions struct {
	// Since is the Slack timestamp before which mentions are never routed.
	Since string `json:"since,omitempty"`
	// Seen lists handled mention keys (channel:ts), keeping the most recent
	// 1000.
	Seen []string `json:"seen,omitempty"`
}

func MentionKey(channelID, ts string) string { return channelID + ":" + ts }

func (m *Mentions) IsSeen(key string) bool {
	for _, k := range m.Seen {
		if k == key {
			return true
		}
	}
	return false
}

func (m *Mentions) MarkSeen(keys ...string) {
	for _, k := range keys {
		if !m.IsSeen(k) {
			m.Seen = append(m.Seen, k)
		}
	}
	if n := len(m.Seen); n > 1000 {
		m.Seen = m.Seen[n-1000:]
	}
}

func (s *State) Find(id string) *Watch {
	for _, w := range s.Watches {
		if w.ID == id {
			return w
		}
	}
	return nil
}

// FindThread returns the watch for a channel/thread pair.
func (s *State) FindThread(channelID, threadTS string) *Watch {
	for _, w := range s.Watches {
		if w.ChannelID == channelID && w.ThreadTS == threadTS {
			return w
		}
	}
	return nil
}

func (s *State) Remove(id string) bool {
	for i, w := range s.Watches {
		if w.ID == id {
			s.Watches = append(s.Watches[:i], s.Watches[i+1:]...)
			return true
		}
	}
	return false
}

func NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type Store struct {
	path string
}

func NewStore(dir string) *Store {
	return &Store{path: filepath.Join(dir, "state.json")}
}

func (st *Store) Path() string { return st.path }

func (st *Store) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(st.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock state: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func (st *Store) read() (*State, error) {
	data, err := os.ReadFile(st.path)
	if errors.Is(err, os.ErrNotExist) {
		return &State{}, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", st.path, err)
	}
	return &s, nil
}

func (st *Store) write(s *State) error {
	sort.SliceStable(s.Watches, func(i, j int) bool { return s.Watches[i].Created.Before(s.Watches[j].Created) })
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

// Load returns a snapshot of the state.
func (st *Store) Load() (*State, error) {
	unlock, err := st.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return st.read()
}

// Update applies fn to the state under the lock and saves it when fn returns
// nil.
func (st *Store) Update(fn func(*State) error) error {
	unlock, err := st.lock()
	if err != nil {
		return err
	}
	defer unlock()
	s, err := st.read()
	if err != nil {
		return err
	}
	if err := fn(s); err != nil {
		return err
	}
	return st.write(s)
}

// UpdateWatch applies fn to one watch. It returns ErrWatchGone when the watch
// was removed in the meantime (for example by `fbloop unwatch`).
func (st *Store) UpdateWatch(id string, fn func(*Watch)) error {
	return st.Update(func(s *State) error {
		w := s.Find(id)
		if w == nil {
			return ErrWatchGone
		}
		fn(w)
		return nil
	})
}

var ErrWatchGone = errors.New("watch no longer exists")
