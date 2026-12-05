package venue

import "testing"

// newTwoHallWorld builds: halls a,c; worker r with "partition"; specs x->y
// (10 min) and y->y (0 min); directed travel a->c = 10 minutes.
func newTwoHallWorld() *Store {
	s := NewStore(0, 1000)
	s.EnsureHall("a")
	s.EnsureHall("c")
	_ = s.EnsureVenue("x", []string{"a"})
	_ = s.EnsureVenue("y", []string{"c"})
	s.EnsureWorker("r", []string{"partition"})
	_ = s.AddSpec(TransferSpec{FromLayout: "x", ToLayout: "y", Qualification: "partition", Duration: 10})
	_ = s.AddSpec(TransferSpec{FromLayout: "y", ToLayout: "y", Qualification: "partition", Duration: 0})
	_ = s.SetTravel("a", "c", 10)
	return s
}

// TestTravelTimeForcesGap is the original bug regression: one worker must run
// two changeovers in different halls, and the 10-minute travel time is a hard
// edge — back-to-back placement is rejected and the feasible plan leaves room.
func TestTravelTimeForcesGap(t *testing.T) {
	s := newTwoHallWorld()
	// Task 1: x->y style work ending near task 2. Both tasks use worker r.
	t1 := Task{
		FromVenue: "x", ToVenue: "y",
		WindowLo: 100, WindowHi: 100, // forced start 100, ends 110, anchor c
		Spec:      TransferSpec{FromLayout: "x", ToLayout: "y", Qualification: "partition", Duration: 10},
		OrigStart: -1, Rooms: []string{"a", "c"}, Anchor: "c",
	}
	// Task 2 is anchored at "a"; travel c->a is unconfigured, so first prove
	// the unknown-pair blocker, then configure it and prove the gap rule.
	t2 := Task{
		FromVenue: "y", ToVenue: "x",
		WindowLo: 110, WindowHi: 112,
		Spec:      TransferSpec{FromLayout: "y", ToLayout: "x", Qualification: "partition", Duration: 10},
		OrigStart: -1, Rooms: []string{"a", "c"}, Anchor: "a",
	}
	_ = s.AddSpec(TransferSpec{FromLayout: "y", ToLayout: "x", Qualification: "partition", Duration: 10})

	// No c->a travel configured: every minute must fail with TRAVEL_TOO_TIGHT.
	res, constraints := s.Solve(SolveInput{Tasks: []Task{t1, t2}})
	if res != nil {
		t.Fatalf("expected infeasible with unknown travel, got %+v", res)
	}
	kindSeen := map[string]bool{}
	for _, c := range constraints {
		kindSeen[c.Kind] = true
	}
	if !kindSeen["TRAVEL_TOO_TIGHT"] {
		t.Fatalf("missing TRAVEL_TOO_TIGHT constraint: %+v", constraints)
	}

	// Configure c->a = 10. t1 ends at 110; t2 starting at 110/111/112 leaves
	// 0/1/2 minutes < 10, so the batch is still infeasible and names the edge.
	_ = s.SetTravel("c", "a", 10)
	res, constraints = s.Solve(SolveInput{Tasks: []Task{t1, t2}})
	if res != nil {
		t.Fatalf("tight window should still be infeasible, got %+v", res)
	}
	found := false
	for _, c := range constraints {
		if c.Kind == "TRAVEL_TOO_TIGHT" && c.Resource == "c->a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected c->a TRAVEL_TOO_TIGHT edge, got %+v", constraints)
	}

	// Widen t2's window so a start with a >=10 gap exists; now it must solve,
	// and the two work intervals for r must respect the travel time.
	t2.WindowHi = 130
	res, constraints = s.Solve(SolveInput{Tasks: []Task{t1, t2}})
	if res == nil {
		t.Fatalf("expected feasible after widening, constraints=%+v", constraints)
	}
	if len(res.Plans) != 2 {
		t.Fatalf("expected 2 planned changeovers, got %d", len(res.Plans))
	}
	var firstEnd, secondStart int
	for _, p := range res.Plans {
		if p.ToVenue == "y" {
			firstEnd = p.End
		}
		if p.ToVenue == "x" {
			secondStart = p.Start
		}
	}
	if secondStart-firstEnd < 10 {
		t.Fatalf("travel violated: gap %d < 10", secondStart-firstEnd)
	}
}

// TestHallUnionOccupancy proves a changeover locks BOTH layouts' physical
// halls: two tasks sharing a hall cannot overlap even with separate workers.
func TestHallUnionOccupancy(t *testing.T) {
	s := newTwoHallWorld()
	s.EnsureWorker("q", []string{"partition"})
	_ = s.AddSpec(TransferSpec{FromLayout: "y", ToLayout: "x", Qualification: "partition", Duration: 10})
	t1 := Task{
		FromVenue: "x", ToVenue: "y", WindowLo: 100, WindowHi: 100,
		Spec:      TransferSpec{FromLayout: "x", ToLayout: "y", Qualification: "partition", Duration: 10},
		OrigStart: -1, Rooms: []string{"a", "c"}, Anchor: "c",
	}
	t2 := Task{
		FromVenue: "y", ToVenue: "x", WindowLo: 100, WindowHi: 115,
		Spec:      TransferSpec{FromLayout: "y", ToLayout: "x", Qualification: "partition", Duration: 10},
		OrigStart: -1, Rooms: []string{"a", "c"}, Anchor: "a",
	}
	res, constraints := s.Solve(SolveInput{Tasks: []Task{t1, t2}})
	if res == nil {
		// Infeasible is acceptable only when every alternative truly overlaps;
		// here t2 can move to 110, so a solution must exist.
		t.Fatalf("expected a non-overlapping solution, constraints=%+v", constraints)
	}
	for i := range res.Plans {
		for j := i + 1; j < len(res.Plans); j++ {
			a, b := res.Plans[i], res.Plans[j]
			if overlap(a.Start, a.End, b.Start, b.End) {
				t.Fatalf("changeovers overlap on shared physical halls: %+v %+v", a, b)
			}
		}
	}
}

// TestReschedulePrefersOriginalStart verifies the tie-break: keeping an
// existing changeover at its original minute (zero reschedules) beats moving it.
func TestReschedulePrefersOriginalStart(t *testing.T) {
	s := newTwoHallWorld()
	co := &Changeover{
		ID: "co9", FromVenue: "x", ToVenue: "y", Worker: "r",
		Start: 105, End: 115, PredEvent: "e1", SuccEvent: "e2",
	}
	task := Task{
		FromVenue: "x", ToVenue: "y", WindowLo: 100, WindowHi: 110,
		Spec:      TransferSpec{FromLayout: "x", ToLayout: "y", Qualification: "partition", Duration: 10},
		OrigStart: 105, Rooms: []string{"a", "c"}, Anchor: "c", ExistingID: "co9",
	}
	res, constraints := s.Solve(SolveInput{Tasks: []Task{task}})
	if res == nil {
		t.Fatalf("unexpected infeasible: %+v", constraints)
	}
	if res.Rescheduled != 0 {
		t.Fatalf("rescheduled=%d, want 0 (original start preferred)", res.Rescheduled)
	}
	if res.Plans[0].Start != 105 || res.Plans[0].Moved {
		t.Fatalf("plan did not keep original start: %+v", res.Plans[0])
	}
	_ = co
}

// TestMissingQualification reports the exact resource when no worker qualifies.
func TestMissingQualification(t *testing.T) {
	s := NewStore(0, 1000)
	s.EnsureHall("a")
	_ = s.EnsureVenue("x", []string{"a"})
	_ = s.EnsureVenue("y", []string{"a"})
	s.EnsureWorker("r", []string{"partition"})
	_ = s.AddSpec(TransferSpec{FromLayout: "x", ToLayout: "y", Qualification: "rigging", Duration: 5})
	task := Task{
		FromVenue: "x", ToVenue: "y", WindowLo: 0, WindowHi: 10,
		Spec:      TransferSpec{FromLayout: "x", ToLayout: "y", Qualification: "rigging", Duration: 5},
		OrigStart: -1, Rooms: []string{"a"}, Anchor: "a",
	}
	res, constraints := s.Solve(SolveInput{Tasks: []Task{task}})
	if res != nil {
		t.Fatalf("expected infeasible, got %+v", res)
	}
	for _, c := range constraints {
		if c.Kind == "WORKER_QUALIFICATION" && c.Resource == "rigging" {
			return
		}
	}
	t.Fatalf("missing qualification constraint: %+v", constraints)
}
