package backend

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/y9c/llmtop/internal/metrics"
)

// SlotsURL returns the /slots endpoint next to a llama-server /metrics URL.
func SlotsURL(metricsURL string) (string, bool) {
	base, ok := strings.CutSuffix(metricsURL, "/metrics")
	if !ok {
		return "", false
	}
	return base + "/slots", true
}

type llamaSlot struct {
	ID           int             `json:"id"`
	IDTask       int             `json:"id_task"`
	IsProcessing bool            `json:"is_processing"`
	NextToken    json.RawMessage `json:"next_token"`
}

type llamaNextToken struct {
	NDecoded float64 `json:"n_decoded"`
}

// decoded returns the tokens generated so far by the slot's current request.
// next_token is an array in current llama-server releases and was an object
// in older ones.
func (s llamaSlot) decoded() float64 {
	var list []llamaNextToken
	if json.Unmarshal(s.NextToken, &list) == nil {
		if len(list) > 0 {
			return list[0].NDecoded
		}
		return 0
	}
	var one llamaNextToken
	_ = json.Unmarshal(s.NextToken, &one)
	return one.NDecoded
}

type slotTask struct{ slot, task int }

// SlotTracker turns llama-server's counters into a live token total.
// tokens_predicted_total only advances when a request finishes, so on its own
// it reads as 0 tok/s during a request and as a spike at the end. Adding the
// tokens of the requests still running in /slots makes the total smooth.
type SlotTracker struct {
	inFlight map[slotTask]float64
	finished float64 // tokens of finished requests, for when /metrics is off
	total    float64
	counter  float64
	held     bool
}

// Apply updates snap from a /slots body. hasMetrics tells whether snap was
// already filled from /metrics; without it, the totals and the number of
// running requests come from the slots alone.
func (t *SlotTracker) Apply(snap *metrics.Snapshot, body string, hasMetrics bool) error {
	var slots []llamaSlot
	if err := json.Unmarshal([]byte(body), &slots); err != nil {
		return fmt.Errorf("parse slots: %w", err)
	}

	now := make(map[slotTask]float64, len(slots))
	var running float64
	for _, s := range slots {
		if s.IsProcessing {
			now[slotTask{s.ID, s.IDTask}] = s.decoded()
			running++
		}
	}
	for k, n := range t.inFlight {
		if _, ok := now[k]; !ok {
			t.finished += n
		}
	}
	t.inFlight = now

	counter := t.finished
	if hasMetrics {
		counter = snap.GenTokensTotal
	} else {
		snap.RunningReqs = running
	}
	total := counter
	for _, n := range now {
		total += n
	}

	// A request that finishes between the /metrics and the /slots fetch is in
	// neither. Hold the total for one sample, so the next one does not count
	// the whole request again. A longer dip is real (a cancelled request, which
	// the counter never sees), and a lower counter means the server restarted.
	if total < t.total && counter >= t.counter && !t.held {
		total = t.total
		t.held = true
	} else {
		t.held = false
	}
	t.total = total
	t.counter = counter
	snap.GenTokensTotal = total
	return nil
}
