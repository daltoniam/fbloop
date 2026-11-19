package slack

import (
	"fmt"
	"math/big"
	"net/url"
	"strings"
)

// Thread identifies a Slack thread by channel and parent timestamp.
type Thread struct {
	ChannelID string
	ThreadTS  string
	Domain    string
}

// ParsePermalink accepts a Slack message permalink such as
// https://acme.slack.com/archives/C123/p1700000000123456 (optionally with
// ?thread_ts=...) and returns the thread it belongs to. A link to a reply
// resolves to its parent thread via the thread_ts query parameter.
func ParsePermalink(raw string) (Thread, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Thread{}, fmt.Errorf("parse permalink: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "archives" {
		return Thread{}, fmt.Errorf("not a Slack message permalink: %q", raw)
	}
	t := Thread{ChannelID: parts[1], Domain: u.Host}
	if ts := u.Query().Get("thread_ts"); ts != "" {
		t.ThreadTS = ts
		return t, nil
	}
	p := parts[2]
	if !strings.HasPrefix(p, "p") || len(p) < 8 {
		return Thread{}, fmt.Errorf("permalink has no message id: %q", raw)
	}
	digits := p[1:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return Thread{}, fmt.Errorf("permalink message id is not numeric: %q", raw)
		}
	}
	t.ThreadTS = digits[:len(digits)-6] + "." + digits[len(digits)-6:]
	return t, nil
}

// Permalink builds a web permalink for a message in a thread.
func Permalink(domain, channelID, ts, threadTS string) string {
	if domain == "" {
		domain = "app.slack.com"
	}
	link := fmt.Sprintf("https://%s/archives/%s/p%s", domain, channelID, strings.ReplaceAll(ts, ".", ""))
	if threadTS != "" && threadTS != ts {
		link += "?thread_ts=" + threadTS + "&cid=" + channelID
	}
	return link
}

// CompareTS orders Slack timestamps numerically ("1700000000.000100").
func CompareTS(a, b string) int {
	ra, okA := new(big.Rat).SetString(a)
	rb, okB := new(big.Rat).SetString(b)
	if !okA || !okB {
		return strings.Compare(a, b)
	}
	return ra.Cmp(rb)
}

// TSUnix returns the whole-second part of a Slack timestamp.
func TSUnix(ts string) int64 {
	var sec int64
	for _, r := range ts {
		if r == '.' {
			break
		}
		if r < '0' || r > '9' {
			return 0
		}
		sec = sec*10 + int64(r-'0')
	}
	return sec
}
