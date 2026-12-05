package venue

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Hall is a physical sub-room that can be partitioned or combined.
type Hall struct {
	ID string `json:"id"`
}

// Venue is a named layout over a non-empty set of physical halls.
// Venues sharing at least one hall are physically mutually exclusive in time.
type Venue struct {
	ID    string   `json:"id"`
	Halls []string `json:"halls"` // ordered, canonical order as defined
}

// Worker holds the qualifications (e.g. "partition") required by a
// directed changeover specification.
type Worker struct {
	ID      string          `json:"id"`
	Qualifs map[string]bool `json:"qualifications"`
}

// TransferSpec is the directed changeover between two layouts. Executing it
// occupies every physical hall touched by either layout, requires one worker
// holding Qualification, and takes Duration minutes of work at the destination.
type TransferSpec struct {
	FromLayout    string `json:"fromLayout"`
	ToLayout      string `json:"toLayout"`
	Qualification string `json:"qualification"`
	Duration      int    `json:"duration"`
}

func specKey(from, to string) string { return from + "\x00" + to }

// Event is a confirmed (seeded) or booked session occupying a venue interval.
// Pending events (start > clock) may be cancelled; confirmed events stay put.
type Event struct {
	ID     string `json:"id"`
	Venue  string `json:"venue"`
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Status string `json:"status"` // "confirmed" | "pending"
}

func (e Event) Rooms(s *Store) []string { return s.venues[e.Venue].Halls }

// Changeover is a scheduled directed transfer. It occupies the union of the
// physical halls of both layouts on [Start, End]. Status is derived from the
// clock: a changeover that has not started can still be moved.
type Changeover struct {
	ID        string `json:"id"`
	FromVenue string `json:"fromVenue"` // venue whose event ends (layout source)
	ToVenue   string `json:"toVenue"`   // venue whose event starts (layout target)
	Worker    string `json:"worker"`
	Start     int    `json:"start"`
	End       int    `json:"end"`
	// Adjacency endpoints: stored event ids, or "__candidate__" for the
	// provisional booking inside a preview. Empty means bounded by the clock.
	PredEvent string `json:"predEvent"`
	SuccEvent string `json:"succEvent"`
}

func (co Changeover) Spec(s *Store) (TransferSpec, bool) {
	sp, ok := s.specs[specKey(s.venues[co.FromVenue].ID, s.venues[co.ToVenue].ID)]
	return sp, ok
}

// Rooms returns every physical hall occupied during the changeover: the union
// of the source layout and destination layout halls.
func (co Changeover) Rooms(s *Store) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range s.venues[co.FromVenue].Halls {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, h := range s.venues[co.ToVenue].Halls {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

// Anchor is the destination hall a worker travels to; the smallest hall id of
// the destination layout keeps travel decisions deterministic for tie-breaks.
func (co Changeover) Anchor(s *Store) string {
	return minHall(s.venues[co.ToVenue].Halls, s.hallOrder)
}

func minHall(halls []string, order map[string]int) string {
	best := halls[0]
	for _, h := range halls[1:] {
		if order[h] < order[best] {
			best = h
		}
	}
	return best
}

// overlap reports whether half-open minute intervals [aStart,aEnd) overlap.
func overlap(aStart, aEnd, bStart, bEnd int) bool {
	return aStart < bEnd && bStart < aEnd
}

// PlanCO is one entry of a computed changeover plan as exposed over HTTP.
type PlanCO struct {
	FromVenue string `json:"fromVenue"`
	ToVenue   string `json:"toVenue"`
	Worker    string `json:"worker"`
	Start     int    `json:"start"`
	End       int    `json:"end"`
	Moved     bool   `json:"moved"` // true if this reschedules a not-yet-started CO
}

// Canonical digest of the concrete changeover solution; the client must echo
// it back on commit so a stale preview cannot commit a different solution.
func planDigest(venueID string, start, end int, cos []PlanCO) string {
	cp := append([]PlanCO(nil), cos...)
	canon := struct {
		Venue string   `json:"venue"`
		Start int      `json:"start"`
		End   int      `json:"end"`
		COs   []PlanCO `json:"changeovers"`
	}{venueID, start, end, cp}
	b, _ := json.Marshal(canon)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Constraint is a specific, unsatisfiable resource edge reported when the
// whole batch admits no solution.
type Constraint struct {
	Kind      string `json:"kind"`     // HALL_BUSY | WORKER_BUSY | WORKER_QUALIFICATION | TRAVEL_TOO_TIGHT | SPEC_MISSING
	Resource  string `json:"resource"` // hall id / worker id / hall pair
	FromVenue string `json:"fromVenue,omitempty"`
	ToVenue   string `json:"toVenue,omitempty"`
	WindowLo  int    `json:"windowLo,omitempty"`
	WindowHi  int    `json:"windowHi,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

func constraintKey(c Constraint) string {
	b, _ := json.Marshal(c)
	return string(b)
}
