package slack

import (
	"encoding/json"
	"testing"
)

func TestParsePermalink(t *testing.T) {
	cases := []struct {
		in, channel, ts string
		wantErr         bool
	}{
		{"https://acme.slack.com/archives/C0123ABCDEF/p1795032648272979", "C0123ABCDEF", "1795032648.272979", false},
		{"https://acme.slack.com/archives/C1/p1700000001000200?thread_ts=1700000000.000100&cid=C1", "C1", "1700000000.000100", false},
		{"https://acme.slack.com/team/U1", "", "", true},
		{"https://acme.slack.com/archives/C1/pabc", "", "", true},
	}
	for _, c := range cases {
		got, err := ParsePermalink(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s: expected error", c.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if got.ChannelID != c.channel || got.ThreadTS != c.ts {
			t.Errorf("%s: got %+v", c.in, got)
		}
	}
}

func TestPermalinkRoundTrip(t *testing.T) {
	link := Permalink("acme.slack.com", "C1", "1700000001.000200", "1700000000.000100")
	got, err := ParsePermalink(link)
	if err != nil {
		t.Fatal(err)
	}
	if got.ThreadTS != "1700000000.000100" || got.Domain != "acme.slack.com" {
		t.Fatalf("got %+v from %s", got, link)
	}
}

func TestCompareTS(t *testing.T) {
	if CompareTS("1700000000.000100", "1700000000.000099") <= 0 {
		t.Error("expected greater")
	}
	if CompareTS("999999999.9", "1000000000.0") >= 0 {
		t.Error("expected numeric, not lexical, ordering")
	}
	if CompareTS("1.0", "") <= 0 {
		t.Error("empty cursor should sort first")
	}
	if TSUnix("1700000000.123456") != 1700000000 {
		t.Error("TSUnix")
	}
}

func TestDecodeColumnar(t *testing.T) {
	text := `{"count":2,"thread_ts":"1.0","messages":{"columns":["ts","text"],"constants":{"user":"U1"},"rows":[["1.0","hi"],["2.0",null]]}}`
	var out struct {
		Messages []Message `json:"messages"`
	}
	if err := decode(text, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 2 || out.Messages[0].User != "U1" || out.Messages[0].Text != "hi" || out.Messages[1].TS != "2.0" {
		b, _ := json.Marshal(out)
		t.Fatalf("got %s", b)
	}
}

func TestDecodePlain(t *testing.T) {
	var out struct {
		Messages []Message `json:"messages"`
	}
	if err := decode(`{"messages":[{"ts":"1.0","user":"U1","text":"x","is_parent":true}]}`, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Messages[0].IsParent {
		t.Fatal("is_parent lost")
	}
	if err := decode("not json", &out); err == nil {
		t.Fatal("expected error for non-JSON")
	}
}
