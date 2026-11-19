package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/daltoniam/fbloop/internal/config"
)

const launchdLabel = "com.daltoniam.fbloop"

var plistTmpl = template.Must(template.New("plist").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>{{.Label}}</string>
  <key>ProgramArguments</key>
  <array>
    <string>{{.Binary}}</string>
    <string>run</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key><string>{{.Path}}</string>
    <key>HOME</key><string>{{.Home}}</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>30</integer>
  <key>StandardOutPath</key><string>{{.Log}}</string>
  <key>StandardErrorPath</key><string>{{.Log}}</string>
</dict>
</plist>
`))

func cmdInstallAgent() error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("install-agent only supports macOS launchd")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		return err
	}
	if strings.Contains(bin, "go-build") {
		return fmt.Errorf("install a real binary first (go install ./...), not go run")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil { //nolint:gosec // standard LaunchAgents permissions
		return err
	}
	f, err := os.OpenFile(plistPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644) //nolint:gosec // launchd requires a readable plist
	if err != nil {
		return err
	}
	data := map[string]string{
		"Label":  launchdLabel,
		"Binary": bin,
		"Path":   os.Getenv("PATH"),
		"Home":   home,
		"Log":    filepath.Join(dir, "fbloop.log"),
	}
	if err := plistTmpl.Execute(f, data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	target := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", target+"/"+launchdLabel).Run()                                 //nolint:gosec // fixed args
	if out, err := exec.Command("launchctl", "bootstrap", target, plistPath).CombinedOutput(); err != nil { //nolint:gosec // fixed args
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("Installed %s and started it.\nLogs: %s\nStop: launchctl bootout %s/%s\n", plistPath, data["Log"], target, launchdLabel)
	return nil
}
