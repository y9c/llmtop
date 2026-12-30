package backend

import (
	"fmt"
	"testing"

	"github.com/y9c/llmtop/internal/metrics"
)

func slotBody(task int, processing bool, decoded int) string {
	return fmt.Sprintf(`[{"id":0,"id_task":%d,"is_processing":%t,"next_token":[{"n_decoded":%d}]}]`, task, processing, decoded)
}

func TestSlotsURL(t *testing.T) {
	if got, ok := SlotsURL("http://localhost:8080/metrics"); !ok || got != "http://localhost:8080/slots" {
		t.Fatalf("got %q, %v", got, ok)
	}
	if _, ok := SlotsURL("http://localhost:11434/api/ps"); ok {
		t.Fatal("a URL that is not /metrics has no slots endpoint")
	}
}

type slotStep struct {
	name    string
	counter float64
	slots   string
	want    float64
}

func runSteps(t *testing.T, hasMetrics bool, steps []slotStep) {
	t.Helper()
	var tr SlotTracker
	for _, st := range steps {
		s := metrics.Snapshot{GenTokensTotal: st.counter}
		if err := tr.Apply(&s, st.slots, hasMetrics); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if s.GenTokensTotal != st.want {
			t.Fatalf("%s: want %v, got %v", st.name, st.want, s.GenTokensTotal)
		}
	}
}

func TestSlotTrackerWithMetrics(t *testing.T) {
	runSteps(t, true, []slotStep{
		{"start", 100, slotBody(1, true, 0), 100},
		{"running", 100, slotBody(1, true, 70), 170},
		{"running on", 100, slotBody(1, true, 140), 240},
		{"finished", 250, slotBody(1, false, 0), 250},
		{"next request", 250, slotBody(2, true, 60), 310},
		{"finished between the two fetches", 250, slotBody(2, false, 0), 310},
		{"counter caught up", 330, slotBody(2, false, 0), 330},
		{"request to cancel", 330, slotBody(3, true, 50), 380},
		{"cancelled, held once", 330, slotBody(3, false, 0), 380},
		{"cancelled, accepted", 330, slotBody(3, false, 0), 330},
		{"server restarted", 0, slotBody(1, true, 5), 5},
	})
}

func TestSlotTrackerWithoutMetrics(t *testing.T) {
	runSteps(t, false, []slotStep{
		{"running", 0, slotBody(1, true, 40), 40},
		{"finished", 0, slotBody(1, false, 0), 40},
		{"next request", 0, slotBody(2, true, 30), 70},
		{"replaced by another", 0, slotBody(3, true, 10), 80},
	})

	var tr SlotTracker
	var s metrics.Snapshot
	if err := tr.Apply(&s, slotBody(1, true, 1), false); err != nil {
		t.Fatal(err)
	}
	if s.RunningReqs != 1 {
		t.Fatalf("RunningReqs: want 1, got %v", s.RunningReqs)
	}
}

func TestSlotTrackerFormats(t *testing.T) {
	var tr SlotTracker
	var s metrics.Snapshot
	old := `[{"id":0,"id_task":1,"is_processing":true,"next_token":{"n_decoded":12}}]`
	if err := tr.Apply(&s, old, false); err != nil || s.GenTokensTotal != 12 {
		t.Fatalf("object form: got %v, %v", s.GenTokensTotal, err)
	}
	if err := tr.Apply(&s, `{"error":{"code":501}}`, false); err == nil {
		t.Fatal("an error body should be reported")
	}
}
