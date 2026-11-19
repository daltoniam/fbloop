package decide

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var th = Thresholds{AutoConfidence: 0.75, MaxRisk: 0.35, MinClarity: 0.6, IgnoreConfidence: 0.6}

func answers(kind string, conf, risk, clear, urgency float64) []answer {
	return []answer{
		{Type: "choice", Name: "kind", Choice: kind, Confidence: conf},
		{Type: "predicate", Name: "risky", Probability: risk},
		{Type: "predicate", Name: "clear", Probability: clear},
		{Type: "score", Name: "urgency", Score: urgency},
	}
}

func TestRoute(t *testing.T) {
	cases := []struct {
		name string
		in   []answer
		want Action
	}{
		{"confident answer", answers("answer", 0.9, 0.1, 0.2, 1), ActionAgent},
		{"confident clear change", answers("change", 0.9, 0.1, 0.8, 1), ActionAgent},
		{"vague change", answers("change", 0.9, 0.1, 0.3, 1), ActionOwner},
		{"risky change", answers("change", 0.9, 0.6, 0.9, 1), ActionOwner},
		{"low confidence", answers("answer", 0.5, 0.1, 0.9, 1), ActionOwner},
		{"owner", answers("owner", 0.95, 0.1, 0.9, 1), ActionOwner},
		{"ignore", answers("ignore", 0.9, 0, 0, 0), ActionIgnore},
		{"unsure ignore", answers("ignore", 0.4, 0, 0, 0), ActionOwner},
		{"refusal", []answer{{Type: "refusal", Name: "kind"}}, ActionOwner},
		{"missing answers", answers("answer", 0.9, 0.1, 0.9, 1)[:2], ActionOwner},
		{"unknown kind", answers("weird", 0.99, 0, 1, 0), ActionOwner},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Route(c.in, th)
			if got.Action != c.want {
				t.Fatalf("got %s (%s), want %s", got.Action, got.Reason, c.want)
			}
			if got.Reason == "" {
				t.Fatal("empty reason")
			}
		})
	}
}

func TestUrgencyLabel(t *testing.T) {
	for score, want := range map[float64]string{0.1: "low", 1: "normal", 1.8: "blocking"} {
		if got := (Result{Urgency: score}).UrgencyLabel(); got != want {
			t.Errorf("%v: got %s want %s", score, got, want)
		}
	}
}

func TestDecideHTTP(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/decisions" || r.Header.Get("Authorization") != "Bearer sk-test" {
			http.Error(w, "bad request "+r.URL.Path, http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers("change", 0.92, 0.05, 0.9, 1.2)})
	}))
	defer srv.Close()

	c := New(srv.URL+"/v1", "sk-test", "gpt-6-luna")
	res, err := c.Decide(context.Background(), Request{
		Parent: Message{TS: "1.0", Role: "owner", Text: "demo"},
		New:    []Message{{TS: "2.0", Author: "U2", Role: "teammate", Text: "make the button blue"}},
	}, th)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionAgent || res.Kind != KindChange {
		t.Fatalf("got %+v", res)
	}
	if gotBody["model"] != "gpt-6-luna" {
		t.Fatalf("model not sent: %v", gotBody["model"])
	}
	qs, _ := gotBody["questions"].([]any)
	if len(qs) != 4 {
		t.Fatalf("expected 4 questions, got %d", len(qs))
	}
	raw, _ := json.Marshal(gotBody["input"])
	if !strings.Contains(string(raw), "make the button blue") || !strings.Contains(string(raw), "input_json") {
		t.Fatalf("input missing evidence: %s", raw)
	}
}

func TestDecideErrors(t *testing.T) {
	if _, err := New("http://x", "", "m").Decide(context.Background(), Request{}, th); err == nil {
		t.Fatal("expected missing key error")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"code":"credit_balance_exhausted"}}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "k", "m").Decide(context.Background(), Request{}, th)
	if err == nil || !strings.Contains(err.Error(), "credit_balance_exhausted") {
		t.Fatalf("expected API error surfaced, got %v", err)
	}
}
