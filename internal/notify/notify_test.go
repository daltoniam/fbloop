package notify

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNativeArgs(t *testing.T) {
	args := NativeArgs(Alert{Title: "Feedback needs you", Message: "m", Link: "https://x/archives/C1/p1", Resume: "crush --session s"})
	for _, want := range []string{"--url", "https://x/archives/C1/p1", "--resume", "crush --session s", "--subtitle", "Feedback needs you"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	if slices.Contains(NativeArgs(Alert{Title: "t", Message: "m"}), "--url") {
		t.Fatal("no --url without a link")
	}
}

func TestNativeAppUsedWhenInstalled(t *testing.T) {
	app := t.TempDir()
	bin := filepath.Join(app, "Contents", "MacOS", "fbloop-notifier")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\necho \"$@\" > " + out + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // test helper must be executable
		t.Fatal(err)
	}
	n := &Notifier{Mac: true, App: app, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := n.SendErr(context.Background(), Alert{Title: "t", Message: "hello", Link: "https://l"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out) //nolint:gosec // test temp file
	if err != nil {
		t.Skip("helper did not run (not macOS?)")
	}
	if !strings.Contains(string(got), "--message hello") || !strings.Contains(string(got), "--url https://l") {
		t.Fatalf("args: %s", got)
	}
}

func TestReminderText(t *testing.T) {
	got := ReminderText(Alert{Title: "Agent needs you", Message: "pick a color.", Link: "https://l", Resume: "crush --session s"})
	if !strings.Contains(got, "https://l") || !strings.Contains(got, "`crush --session s`") {
		t.Fatalf("got %s", got)
	}
}
