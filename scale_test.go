package venue

import (
	"net/http"
	"testing"
	"time"
)

// TestHundredThousandUnrelatedSessions proves that adding 100k unrelated
// sessions does not widen the set of resource edges touched by a booking on the
// working halls, and that solving stays fast thanks to per-hall binary-search
// indexes rather than full-table scans.
func TestHundredThousandUnrelatedSessions(t *testing.T) {
	h := NewHandler(NewStore(0, 1_000_000))
	loadSharedStaff(t, h)

	// Baseline: preview against the small fixture world.
	code, base := doJSON(t, h, http.MethodPost, "/bookings/preview", map[string]any{
		"venue": "a", "duration": 20, "earliest": 50,
	})
	if code != http.StatusOK || base["feasible"] != true {
		t.Fatalf("baseline preview failed: %d %v", code, base)
	}
	baseCOs := asMapSlice(t, base, "changeovers")

	// Append 100,000 unrelated confirmed sessions on synthetic halls z0..z99999.
	code, bulk := doJSON(t, h, http.MethodPost, "/admin/bulk", map[string]any{
		"count": 100000, "hallPrefix": "z", "startAt": 0, "step": 10, "duration": 5,
	})
	if code != http.StatusOK {
		t.Fatalf("bulk load failed: %d %v", code, bulk)
	}
	if got := mustInt(t, bulk, "loaded"); got != 100000 {
		t.Fatalf("loaded=%d, want 100000", got)
	}

	// Confirm the store really holds 100k extra events.
	code, stateRaw := doJSON(t, h, http.MethodGet, "/state", nil)
	if code != http.StatusOK {
		t.Fatalf("state: %d", code)
	}
	allEvents := asMapSlice(t, stateRaw, "events")
	if len(allEvents) < 100000 {
		t.Fatalf("expected >=100k events, got %d", len(allEvents))
	}

	// The same preview must produce the identical changeover solution and only
	// reference the original working halls a/b/c — never any synthetic z hall.
	start := time.Now()
	code, after := doJSON(t, h, http.MethodPost, "/bookings/preview", map[string]any{
		"venue": "a", "duration": 20, "earliest": 50,
	})
	elapsed := time.Since(start)
	if code != http.StatusOK || after["feasible"] != true {
		t.Fatalf("post-bulk preview failed: %d %v", code, after)
	}
	afterCOs := asMapSlice(t, after, "changeovers")
	if len(afterCOs) != len(baseCOs) {
		t.Fatalf("changeover count changed after bulk: %d -> %d", len(baseCOs), len(afterCOs))
	}
	for i := range baseCOs {
		if baseCOs[i]["fromVenue"] != afterCOs[i]["fromVenue"] ||
			baseCOs[i]["toVenue"] != afterCOs[i]["toVenue"] ||
			baseCOs[i]["start"] != afterCOs[i]["start"] ||
			baseCOs[i]["worker"] != afterCOs[i]["worker"] {
			t.Fatalf("plan changed under unrelated load:\nbase=%v\nafter=%v", baseCOs[i], afterCOs[i])
		}
	}

	// Every physical resource referenced by the plan must be one of a/b/c.
	allowed := map[string]bool{"a": true, "b": true, "c": true}
	s := h.Store
	s.mu.RLock()
	for _, co := range s.changeovers {
		for _, room := range co.Rooms(s) {
			if !allowed[room] {
				t.Fatalf("changeover touches unrelated hall %q: %+v", room, co)
			}
		}
	}
	// Indexes for synthetic halls hold the bulk data but are never consulted
	// for the a/b/c booking; assert the working-hall indexes stay tiny.
	if n := len(s.hallEvents["a"]); n > 5 {
		t.Fatalf("hall 'a' event index grew to %d; unrelated data leaked in", n)
	}
	s.mu.RUnlock()

	// Indexed solving must remain well under a second even at 100k rows.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("preview took %v with 100k unrelated rows; expected indexed sub-500ms", elapsed)
	}
	t.Logf("preview over 100k-row store solved in %v, %d changeovers, all on a/b/c", elapsed, len(afterCOs))
}
