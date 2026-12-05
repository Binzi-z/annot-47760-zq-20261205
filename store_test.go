package venue

import "testing"

// TestOutOfOrderInsertionKeepsHallIndexSorted seeds events out of chronological
// order and verifies the per-hall index stays sorted so binary-search neighbors
// and collision checks remain correct.
func TestOutOfOrderInsertionKeepsHallIndexSorted(t *testing.T) {
	s := NewStore(0, 1000)
	s.EnsureHall("a")
	if err := s.EnsureVenue("a", []string{"a"}); err != nil {
		t.Fatal(err)
	}

	starts := []int{300, 50, 200, 90, 150} // deliberately unsorted
	var ids []string
	for _, st := range starts {
		e, err := s.insertEvent("a", st, st+10, "confirmed")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.ID)
	}

	idx := s.hallEvents["a"]
	if len(idx) != len(starts) {
		t.Fatalf("index length = %d, want %d", len(idx), len(starts))
	}
	for i := 1; i < len(idx); i++ {
		if s.events[idx[i-1]].Start > s.events[idx[i]].Start {
			t.Fatalf("hall index not sorted at %d: %d then %d",
				i, s.events[idx[i-1]].Start, s.events[idx[i]].Start)
		}
	}

	// Binary-search neighbor logic must find the true predecessor of a gap.
	pred, succ := s.hallNeighbors("a", 100, 110)
	if pred == nil || pred.Start != 90 {
		t.Fatalf("pred = %+v, want start 90", pred)
	}
	if succ == nil || succ.Start != 150 {
		t.Fatalf("succ = %+v, want start 150", succ)
	}

	// A collision inside an occupied minute is still detected.
	if _, bad := s.eventCollides([]string{"a"}, 55, 65, nil, ""); !bad {
		t.Fatal("expected collision with event [50,60), got none")
	}
	if _, bad := s.eventCollides([]string{"a"}, 100, 110, nil, ""); bad {
		t.Fatal("unexpected collision in the empty gap [100,110)")
	}
}
