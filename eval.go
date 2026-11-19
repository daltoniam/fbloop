package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/daltoniam/fbloop/internal/decide"
)

// evalThread is a hand-transcribed thread used to check routing offline.
type evalThread struct {
	Note     string        `json:"note"`
	Parent   evalMessage   `json:"parent"`
	Messages []evalMessage `json:"messages"`
}

type evalMessage struct {
	Time     string `json:"time"`
	Author   string `json:"author"`
	Role     string `json:"role"`
	Text     string `json:"text"`
	Expected string `json:"expected,omitempty"`
	Why      string `json:"why,omitempty"`
}

// cmdEval replays a transcribed thread through the router: every teammate
// reply is routed with the replies before it as context, the way the poller
// would see it if the agent (not the owner) had been answering.
func cmdEval(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print raw results as JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: fbloop eval <thread.json> [--json]")
	}
	data, err := os.ReadFile(pos[0])
	if err != nil {
		return err
	}
	var th evalThread
	if err := json.Unmarshal(data, &th); err != nil {
		return fmt.Errorf("parse %s: %w", pos[0], err)
	}
	e, err := setup()
	if err != nil {
		return err
	}
	client := decide.New(e.cfg.OpenAIBaseURL, e.cfg.OpenAIAPIKey, e.cfg.DecisionsModel)

	type row struct {
		Time     string        `json:"time"`
		Text     string        `json:"text"`
		Expected string        `json:"expected"`
		Result   decide.Result `json:"result"`
		Match    bool          `json:"match"`
	}
	var rows []row
	toMsg := func(i int, m evalMessage) decide.Message {
		return decide.Message{TS: fmt.Sprintf("%d", i+1), Author: m.Author, Role: m.Role, Text: m.Text}
	}
	for i, m := range th.Messages {
		if m.Role != "teammate" {
			continue
		}
		var earlier []decide.Message
		for j := 0; j < i; j++ {
			earlier = append(earlier, toMsg(j, th.Messages[j]))
		}
		if len(earlier) > 20 {
			earlier = earlier[len(earlier)-20:]
		}
		req := decide.Request{Parent: toMsg(-1, th.Parent), Earlier: earlier, New: []decide.Message{toMsg(i, m)}, Note: th.Note}
		res, err := client.Decide(ctx, req, decide.Thresholds(e.cfg.Thresholds))
		if err != nil {
			return fmt.Errorf("route %q: %w", m.Time, err)
		}
		rows = append(rows, row{Time: m.Time, Text: m.Text, Expected: m.Expected, Result: res, Match: m.Expected == "" || m.Expected == string(res.Action)})
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tREPLY\tROUTED\tEXPECTED\tKIND\tCONF\tRISK\tCLEAR\tURGENCY\tOK")
	matched := 0
	for _, r := range rows {
		ok := "yes"
		if !r.Match {
			ok = "NO"
		} else {
			matched++
		}
		text := strings.Join(strings.Fields(r.Text), " ")
		if rs := []rune(text); len(rs) > 48 {
			text = string(rs[:48]) + "..."
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%.2f\t%.2f\t%.2f\t%s\t%s\n", r.Time, text, r.Result.Action, r.Expected,
			r.Result.Kind, r.Result.Confidence, r.Result.Risk, r.Result.Clarity, r.Result.UrgencyLabel(), ok)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\n%d/%d routed as expected\n", matched, len(rows))
	return nil
}
