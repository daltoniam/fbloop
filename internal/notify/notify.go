// Package notify alerts the owner through a Slack reminder (Slackbot
// notifies even though fbloop posts as the owner) and a macOS notification.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/daltoniam/fbloop/internal/slack"
)

type Alert struct {
	Title    string
	Message  string
	Link     string
	Resume   string
	Reminder bool
}

type Notifier struct {
	Slack         slack.API
	TeamID        string
	ReminderTime  string
	Mac           bool
	SlackReminder bool
	App           string
	Log           *slog.Logger
}

// Send delivers an alert on every enabled channel and returns any failures.
func (n *Notifier) Send(ctx context.Context, a Alert) {
	_ = n.SendErr(ctx, a)
}

// SendErr is Send, but also returns the combined delivery errors.
func (n *Notifier) SendErr(ctx context.Context, a Alert) error {
	var errs []error
	if n.Mac {
		if err := n.mac(ctx, a); err != nil {
			n.Log.Warn("macOS notification failed", "err", err)
			errs = append(errs, fmt.Errorf("macOS notification: %w", err))
		}
	}
	if n.SlackReminder && a.Reminder && n.Slack != nil {
		if err := n.Slack.Remind(ctx, n.TeamID, ReminderText(a), n.ReminderTime); err != nil {
			n.Log.Warn("slack reminder failed", "err", err)
			errs = append(errs, fmt.Errorf("slack reminder: %w", err))
		}
	}
	return errors.Join(errs...)
}

// ReminderText formats the Slack reminder body.
func ReminderText(a Alert) string {
	var b strings.Builder
	fmt.Fprintf(&b, "fbloop: %s. %s", a.Title, a.Message)
	if a.Link != "" {
		fmt.Fprintf(&b, " Thread: %s", a.Link)
	}
	if a.Resume != "" {
		fmt.Fprintf(&b, " Resume: `%s`", a.Resume)
	}
	return b.String()
}

// DefaultApp is where notifier/build.sh installs the native helper.
func DefaultApp() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Applications", "fbloop.app")
}

func (n *Notifier) appBinary() string {
	app := n.App
	if app == "" {
		app = DefaultApp()
	}
	bin := filepath.Join(app, "Contents", "MacOS", "fbloop-notifier")
	if _, err := os.Stat(bin); err != nil {
		return ""
	}
	return bin
}

// NativeArgs builds the helper app's command line for an alert.
func NativeArgs(a Alert) []string {
	args := []string{"--title", "fbloop", "--subtitle", a.Title, "--message", a.Message}
	if a.Link != "" {
		args = append(args, "--url", a.Link, "--group", a.Link)
	}
	if a.Resume != "" {
		args = append(args, "--resume", a.Resume)
	}
	return args
}

// mac posts through the native helper app when installed (clickable, shown
// as "fbloop"), falling back to osascript (shown as Script Editor, no click
// action).
func (n *Notifier) mac(ctx context.Context, a Alert) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	if bin := n.appBinary(); bin != "" {
		out, err := exec.CommandContext(ctx, bin, NativeArgs(a)...).CombinedOutput() //nolint:gosec // helper path from config, args are data
		if err == nil {
			return nil
		}
		n.Log.Warn("native notification failed, falling back to osascript", "err", err, "output", strings.TrimSpace(string(out)))
	}
	script := fmt.Sprintf("display notification %s with title %q subtitle %s",
		appleString(a.Message), "fbloop", appleString(a.Title))
	return exec.CommandContext(ctx, "osascript", "-e", script).Run()
}

func appleString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
