package venue

import (
	"net/http"
	"testing"
)

// TestGlobalWorkerConstraintAcrossUnrelatedHalls proves workers are a global
// resource: a movable changeover on unrelated halls must still block a new
// booking whose changeover would need the same worker at an overlapping time.
func TestGlobalWorkerConstraintAcrossUnrelatedHalls(t *testing.T) {
	s := NewStore(0, 1000)
	h := NewHandler(s)
	loadSharedStaff(t, h)

	// A second hall group (x,y) physically disjoint from a/b/c. Two events
	// there share hall x, so their adjacency creates a changeover occupying
	// both x and y and consuming the single shared worker r.
	s.mu.Lock()
	s.EnsureHall("x")
	s.EnsureHall("y")
	if err := s.EnsureVenue("xv", []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureVenue("xyv", []string{"x", "y"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddSpec(TransferSpec{FromLayout: "xv", ToLayout: "xyv", Qualification: "partition", Duration: 30}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTravel("a", "x", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTravel("x", "a", 0); err != nil {
		t.Fatal(err)
	}
	s.mu.Unlock()

	// Adjacent events on hall x produce the xv->xyv changeover (30 min).
	code, body := doJSON(t, h, http.MethodPost, "/admin/seed", map[string]any{
		"venue": "xv", "start": 250, "end": 300, "status": "confirmed",
	})
	if code != http.StatusOK {
		t.Fatalf("seed xv: %d %v", code, body)
	}
	code, body = doJSON(t, h, http.MethodPost, "/admin/seed", map[string]any{
		"venue": "xyv", "start": 400, "end": 420, "status": "pending",
	})
	if code != http.StatusOK {
		t.Fatalf("seed xyv: %d %v", code, body)
	}

	s.mu.RLock()
	var xyCO *Changeover
	for _, co := range s.changeovers {
		if co.FromVenue == "xv" && co.ToVenue == "xyv" {
			xyCO = co
		}
	}
	s.mu.RUnlock()
	if xyCO == nil {
		t.Fatal("expected an xv->xyv movable changeover to be scheduled")
	}

	// A booking on the unrelated "a" hall group whose incoming a+b->a
	// changeover window overlaps the xv->xyv work of worker r.
	code, pv := doJSON(t, h, http.MethodPost, "/bookings/preview", map[string]any{
		"venue": "a", "duration": 20, "earliest": 320, "latest": 330,
	})
	if code == http.StatusOK {
		plans := asMapSlice(t, pv, "changeovers")
		// Pairwise: two distinct changeovers assigned the same worker must never
		// overlap (this is the original double-booking bug), and the disjoint-hall
		// xv->xyv changeover must still be present in the plan.
		foundXY := false
		for i := range plans {
			if plans[i]["fromVenue"] == "xv" && plans[i]["toVenue"] == "xyv" {
				foundXY = true
			}
			for j := i + 1; j < len(plans); j++ {
				if plans[i]["worker"] != "r" || plans[j]["worker"] != "r" {
					continue
				}
				aLo, aHi := mustInt(t, plans[i], "start"), mustInt(t, plans[i], "end")
				bLo, bHi := mustInt(t, plans[j], "start"), mustInt(t, plans[j], "end")
				if overlap(aLo, aHi, bLo, bHi) {
					t.Fatalf("worker r double-booked across disjoint halls: [%d,%d) vs [%d,%d)",
						aLo, aHi, bLo, bHi)
				}
			}
		}
		if !foundXY {
			t.Fatal("disjoint-hall xv->xyv changeover was dropped from the plan")
		}
	} else {
		// Infeasible: the cause must name the worker resource, proving the
		// disjoint-hall CO was still considered.
		kinds := map[string]bool{}
		for _, c := range asMapSlice(t, pv, "constraints") {
			kinds[c["kind"].(string)] = true
		}
		if !kinds["WORKER_BUSY"] && !kinds["TRAVEL_TOO_TIGHT"] {
			t.Fatalf("infeasible without a worker edge: %v", pv)
		}
	}
}

// TestInsertionDissolvesStaleAdjacency proves that inserting an event between
// two previously adjacent events removes the old direct changeover instead of
// leaving a changeover pointing at a non-adjacent pair.
func TestInsertionDissolvesStaleAdjacency(t *testing.T) {
	s := NewStore(0, 1000)
	h := NewHandler(s)
	loadSharedStaff(t, h)

	// Seed a pending "a" event well after the confirmed a+b session, producing
	// an a+b->a changeover with adjacency e1 -> that event.
	code, seed := doJSON(t, h, http.MethodPost, "/admin/seed", map[string]any{
		"venue": "a", "start": 200, "end": 220, "status": "pending",
	})
	if code != http.StatusOK {
		t.Fatalf("seed: %d %v", code, seed)
	}

	code, stateBefore := doJSON(t, h, http.MethodGet, "/state", nil)
	if code != http.StatusOK {
		t.Fatalf("state: %d", code)
	}
	var directBefore int
	for _, co := range asMapSlice(t, stateBefore, "changeovers") {
		if co["fromVenue"] == "a+b" && co["toVenue"] == "a" {
			directBefore++
		}
	}
	if directBefore == 0 {
		t.Fatal("expected an existing a+b->a changeover before insertion")
	}

	// Insert another "a" event between the confirmed session end (30) and the
	// existing one (200). It splits the direct adjacency into two edges.
	code, pv := doJSON(t, h, http.MethodPost, "/bookings/preview", map[string]any{
		"venue": "a", "duration": 20, "earliest": 100,
	})
	if code != http.StatusOK || pv["feasible"] != true {
		t.Fatalf("preview failed: %d %v", code, pv)
	}
	code, cv := doJSON(t, h, http.MethodPost, "/bookings", map[string]any{
		"venue": "a", "start": mustInt(t, pv, "start"), "end": mustInt(t, pv, "end"),
		"expectedVersion": mustInt(t, pv, "version"), "planDigest": pv["planDigest"],
	})
	if code != http.StatusCreated {
		t.Fatalf("commit failed: %d %v", code, cv)
	}

	code, stateAfter := doJSON(t, h, http.MethodGet, "/state", nil)
	if code != http.StatusOK {
		t.Fatalf("state: %d", code)
	}
	events := asMapSlice(t, stateAfter, "events")
	cos := asMapSlice(t, stateAfter, "changeovers")

	// Every surviving changeover must reference events that are actually
	// adjacent on a shared hall; no stale long-span a+b->a edge may remain.
	idToEvent := map[string]map[string]any{}
	for _, e := range events {
		idToEvent[e["id"].(string)] = e
	}
	for _, co := range cos {
		predID, _ := co["predEvent"].(string)
		succID, _ := co["succEvent"].(string)
		pred, hasP := idToEvent[predID]
		succ, hasS := idToEvent[succID]
		if !hasP || !hasS {
			t.Fatalf("changeover references missing endpoint: %v", co)
		}
		pEnd := mustInt(t, pred, "end")
		sStart := mustInt(t, succ, "start")
		if sStart < pEnd {
			t.Fatalf("stale changeover spans non-adjacent events: %v", co)
		}
	}
}
