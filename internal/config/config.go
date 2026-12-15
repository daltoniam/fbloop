// Package config loads fbloop settings from ~/.config/fbloop/config.json with
// environment variable overrides.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Config struct {
	SwitchboardURL     string            `json:"switchboard_url"`
	SwitchboardHeaders map[string]string `json:"switchboard_headers,omitempty"`
	SlackTeamID        string            `json:"slack_team_id,omitempty"`

	OpenAIAPIKey   string `json:"openai_api_key,omitempty"`
	OpenAIBaseURL  string `json:"openai_base_url"`
	DecisionsModel string `json:"decisions_model"`

	CrushPath   string `json:"crush_path"`
	CrushModel  string `json:"crush_model,omitempty"`
	RunTimeout  string `json:"run_timeout"`
	MaxParallel int    `json:"max_parallel"`

	PollInterval string `json:"poll_interval"`
	BusyWindow   string `json:"busy_window"`
	ExpireAfter  string `json:"expire_after"`

	Thresholds Thresholds `json:"thresholds"`

	// Mentions turns fbloop into a hub for every Slack message that tags the
	// owner, not only registered update threads.
	Mentions Mentions `json:"mentions"`
	// Repos are where new work can start when a mention matches no existing
	// session.
	Repos          []Repo          `json:"repos,omitempty"`
	DiscoveryRepos []DiscoveryRepo `json:"discovery_repos,omitempty"`

	NotifyMac         bool   `json:"notify_mac"`
	NotifySlack       bool   `json:"notify_slack_reminder"`
	NotifyOnAgentDone bool   `json:"notify_on_agent_done"`
	ReminderTime      string `json:"reminder_time"`
	NotifierApp       string `json:"notifier_app,omitempty"`
	// DryRun routes messages and logs what would happen without running
	// Crush, sending notifications, or advancing watch cursors.
	DryRun bool `json:"dry_run,omitempty"`
	// Shadow routes new replies, records what it would have done in
	// shadow.jsonl, and advances watch cursors, but never runs Crush or
	// sends reminders. Failures still raise a macOS notification.
	Shadow bool `json:"shadow,omitempty"`
}

// Thresholds decide when the agent may act without the owner.
type Thresholds struct {
	// AutoConfidence is the minimum confidence on the routing choice to let
	// the agent act.
	AutoConfidence float64 `json:"auto_confidence"`
	// MaxRisk is the maximum probability that acting is risky.
	MaxRisk float64 `json:"max_risk"`
	// MinClarity is the minimum probability a change request is specific
	// enough to implement without follow-up questions.
	MinClarity float64 `json:"min_clarity"`
	// IgnoreConfidence is the minimum confidence to silently skip a message.
	IgnoreConfidence float64 `json:"ignore_confidence"`
	// TargetConfidence is the minimum confidence on which session (or repo,
	// for new work) a mention belongs to.
	TargetConfidence float64 `json:"target_confidence"`
}

// Mentions configures the hub that picks up every message tagging the owner.
type Mentions struct {
	Enabled bool `json:"enabled"`
	// IncludeDMs also routes direct messages to the owner.
	IncludeDMs bool `json:"include_dms,omitempty"`
	// IgnoreChannels and IgnoreUsers are Slack IDs whose mentions are never
	// routed (for example alert channels or bots that post as users).
	IgnoreChannels []string `json:"ignore_channels,omitempty"`
	IgnoreUsers    []string `json:"ignore_users,omitempty"`
	// Lookback is how far back to pick up mentions the first time the hub
	// runs. Zero means only mentions from then on.
	Lookback string `json:"lookback"`
}

// Repo is a repository where fbloop may create a worktree for new work.
type Repo struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
	// Base is the branch new work starts from (default: origin's HEAD).
	Base string `json:"base,omitempty"`
	// WorktreeDir holds new worktrees (default: <path>-worktrees next to
	// the repo).
	WorktreeDir string `json:"worktree_dir,omitempty"`
}

type DiscoveryRepo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func Default() Config {
	return Config{
		SwitchboardURL: "http://127.0.0.1:3847/mcp",
		OpenAIBaseURL:  "https://api.openai.com/v1",
		DecisionsModel: "gpt-6-luna",
		CrushPath:      "crush",
		RunTimeout:     "45m",
		MaxParallel:    2,
		PollInterval:   "60s",
		BusyWindow:     "5m",
		ExpireAfter:    "336h",
		Thresholds: Thresholds{
			AutoConfidence:   0.75,
			MaxRisk:          0.35,
			MinClarity:       0.6,
			IgnoreConfidence: 0.6,
			TargetConfidence: 0.7,
		},
		Mentions: Mentions{
			Enabled:  true,
			Lookback: "0s",
		},
		NotifyMac:         true,
		NotifySlack:       true,
		NotifyOnAgentDone: true,
		ReminderTime:      "in 1 minute",
	}
}

// Dir returns the fbloop config directory, honoring $FBLOOP_HOME and
// $XDG_CONFIG_HOME.
func Dir() (string, error) {
	if d := os.Getenv("FBLOOP_HOME"); d != "" {
		return d, nil
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "fbloop"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "fbloop"), nil
}

func Path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// Load reads the config file (missing file means defaults) and applies env
// overrides.
func Load() (Config, error) {
	cfg := Default()
	path, err := Path()
	if err != nil {
		return cfg, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is under the user's config dir
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return cfg, fmt.Errorf("read %s: %w", path, err)
	default:
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	applyEnv(&cfg)
	return cfg, cfg.Validate()
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("OPENAI_API_KEY"); v != "" {
		cfg.OpenAIAPIKey = v
	}
	if v := os.Getenv("FBLOOP_SWITCHBOARD_URL"); v != "" {
		cfg.SwitchboardURL = v
	}
	if v := os.Getenv("FBLOOP_SWITCHBOARD_TOKEN"); v != "" {
		if cfg.SwitchboardHeaders == nil {
			cfg.SwitchboardHeaders = map[string]string{}
		}
		cfg.SwitchboardHeaders["Authorization"] = "Bearer " + v
	}
	if v := os.Getenv("FBLOOP_CRUSH_PATH"); v != "" {
		cfg.CrushPath = v
	}
	if os.Getenv("FBLOOP_DRY_RUN") == "1" {
		cfg.DryRun = true
	}
	if os.Getenv("FBLOOP_SHADOW") == "1" {
		cfg.Shadow = true
	}
}

func (c Config) Validate() error {
	for name, v := range map[string]string{
		"run_timeout":       c.RunTimeout,
		"poll_interval":     c.PollInterval,
		"busy_window":       c.BusyWindow,
		"expire_after":      c.ExpireAfter,
		"mentions.lookback": c.Mentions.Lookback,
	} {
		if _, err := time.ParseDuration(v); err != nil {
			return fmt.Errorf("config %s: %w", name, err)
		}
	}
	if c.MaxParallel < 1 {
		return errors.New("config max_parallel must be at least 1")
	}
	names := map[string]bool{}
	for i, r := range c.Repos {
		if r.Name == "" || r.Path == "" {
			return fmt.Errorf("config repos[%d]: name and path are required", i)
		}
		if names[r.Name] {
			return fmt.Errorf("config repos: duplicate name %q", r.Name)
		}
		names[r.Name] = true
	}
	names = map[string]bool{}
	for i, r := range c.DiscoveryRepos {
		if strings.TrimSpace(r.Name) == "" || !filepath.IsAbs(ExpandHome(r.Path)) {
			return fmt.Errorf("config discovery_repos[%d]: name and an absolute or ~/ path are required", i)
		}
		if names[r.Name] {
			return fmt.Errorf("config discovery_repos: duplicate name %q", r.Name)
		}
		names[r.Name] = true
	}
	return nil
}

func mustDuration(v string) time.Duration {
	d, _ := time.ParseDuration(v)
	return d
}

func (c Config) RunTimeoutDuration() time.Duration   { return mustDuration(c.RunTimeout) }
func (c Config) PollIntervalDuration() time.Duration { return mustDuration(c.PollInterval) }
func (c Config) BusyWindowDuration() time.Duration   { return mustDuration(c.BusyWindow) }
func (c Config) ExpireAfterDuration() time.Duration  { return mustDuration(c.ExpireAfter) }
func (c Config) LookbackDuration() time.Duration     { return mustDuration(c.Mentions.Lookback) }

// Repo returns the configured repo with the given name.
func (c Config) Repo(name string) (Repo, bool) {
	for _, r := range c.Repos {
		if r.Name == name {
			return r, true
		}
	}
	return Repo{}, false
}

// ExpandHome replaces a leading ~ with the user's home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// WriteDefault writes a starter config file if none exists.
func WriteDefault() (string, bool, error) {
	path, err := Path()
	if err != nil {
		return "", false, err
	}
	if _, err := os.Stat(path); err == nil {
		return path, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	data, err := json.MarshalIndent(Default(), "", "  ")
	if err != nil {
		return "", false, err
	}
	return path, true, os.WriteFile(path, append(data, '\n'), 0o600)
}
