package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestEventMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, event string
		want           bool
	}{
		{"*", "sales.invoice.posted", true},
		{"sales.*", "sales.invoice.posted", true},
		{"sales.invoice.*", "sales.invoice.posted", true},
		{"sales.*", "salesx.invoice.posted", false},
		{"sales.invoice.posted", "sales.invoice.posted", true},
		{"sales.invoice.posted", "sales.invoice.cancelled", false},
		{"sales", "sales.invoice.posted", false},
	} {
		if got := EventMatches(c.pattern, c.event); got != c.want {
			t.Errorf("EventMatches(%q, %q) = %v", c.pattern, c.event, got)
		}
	}
}

func TestStripSensitive(t *testing.T) {
	in := `{"total":"100","unit_cost":"60","cogs":"60","margin":"40","lines":[{"qty":"1","cost":"60","gross_profit":"40"}]}`
	strip := func(cost, profit bool) map[string]any {
		var v any
		if err := json.Unmarshal([]byte(in), &v); err != nil {
			t.Fatal(err)
		}
		return stripSensitive(v, cost, profit).(map[string]any)
	}
	none := strip(false, false)
	b, _ := json.Marshal(none)
	if string(b) != `{"lines":[{"qty":"1"}],"total":"100"}` {
		t.Fatalf("no cost, no profit: %s", b)
	}
	costOnly := strip(true, false)
	if costOnly["unit_cost"] == nil || costOnly["cogs"] == nil || costOnly["margin"] != nil {
		t.Fatalf("cost only: %v", costOnly)
	}
	if all := strip(true, true); len(all) != 5 {
		t.Fatalf("everything: %v", all)
	}
}

func TestWebhookRetryDelay(t *testing.T) {
	want := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 24 * time.Hour}
	var total time.Duration
	for i, w := range want {
		for range 20 {
			d := WebhookRetryDelay(i + 1)
			if d < w*9/10 || d > w*11/10 {
				t.Fatalf("attempt %d: %s, want %s ±10%%", i+1, d, w)
			}
		}
		if i < WebhookMaxAttempts-1 {
			total += w
		}
	}
	if total > WebhookDisableAfter {
		t.Fatalf("the retries (%s) outlast the switch-off (%s)", total, WebhookDisableAfter)
	}
}
