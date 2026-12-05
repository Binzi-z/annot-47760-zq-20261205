package venue

import (
	"encoding/json"
	"fmt"
	"strings"
)

// FixtureRequest matches task/setup-shared-staff.json:
//
//	rooms                 physical sub-room ids
//	staff                 [worker id, qualification] pairs
//	sessions              [layout, start, end] confirmed events
//	transfers             [fromLayout, toLayout, duration]
//	travel                [fromHall, toHall, minutes]
//	bookings              [layout, start] pending requests seeded directly
type FixtureRequest struct {
	Rooms     []string            `json:"rooms"`
	Staff     [][]string          `json:"staff"`
	Sessions  []FixtureLine       `json:"sessions"`
	Transfers [][]json.RawMessage `json:"transfers"`
	Travel    [][]json.RawMessage `json:"travel"`
	Bookings  [][]json.RawMessage `json:"bookings"`
}

// FixtureLine is one [layout, start, end] triple.
type FixtureLine struct {
	Layout string
	Start  int
	End    int
}

func (f *FixtureLine) UnmarshalJSON(b []byte) error {
	var line []json.RawMessage
	if err := json.Unmarshal(b, &line); err != nil {
		return err
	}
	if len(line) != 3 {
		return fmt.Errorf("session line must have 3 elements, got %d", len(line))
	}
	if err := json.Unmarshal(line[0], &f.Layout); err != nil {
		return err
	}
	if err := json.Unmarshal(line[1], &f.Start); err != nil {
		return err
	}
	if err := json.Unmarshal(line[2], &f.End); err != nil {
		return err
	}
	return nil
}

// LoadFixture resets the store and installs the fixture world. Sessions become
// confirmed (immovable) events with the changeovers implied by the fixture's
// transfer list pre-scheduled at their earliest feasible minutes.
func (s *Store) LoadFixture(req FixtureRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.resetLocked()
	for _, r := range req.Rooms {
		s.EnsureHall(r)
	}
	seenVenues := map[string]bool{}
	register := func(layout string) error {
		if seenVenues[layout] {
			return nil
		}
		seenVenues[layout] = true
		halls := strings.Split(layout, "+")
		return s.EnsureVenue(layout, halls)
	}
	for _, st := range req.Staff {
		if len(st) != 2 {
			return fmt.Errorf("staff entry must be [id, qualification]")
		}
		s.EnsureWorker(st[0], []string{st[1]})
	}
	for _, sess := range req.Sessions {
		if err := register(sess.Layout); err != nil {
			return err
		}
		if _, err := s.insertEvent(sess.Layout, sess.Start, sess.End, "confirmed"); err != nil {
			return err
		}
	}
	for _, line := range req.Transfers {
		var from, to string
		var dur int
		if err := decodeTriple(line, &from, &to, &dur); err != nil {
			return fmt.Errorf("transfer: %w", err)
		}
		if err := register(from); err != nil {
			return err
		}
		if err := register(to); err != nil {
			return err
		}
		if err := s.AddSpec(TransferSpec{FromLayout: from, ToLayout: to, Qualification: "partition", Duration: dur}); err != nil {
			return err
		}
	}
	for _, line := range req.Travel {
		var from, to string
		var minutes int
		if err := decodeTriple(line, &from, &to, &minutes); err != nil {
			return fmt.Errorf("travel: %w", err)
		}
		if err := s.SetTravel(from, to, minutes); err != nil {
			return err
		}
	}
	s.rebuildAllIndexes()

	// Fixture bookings are pending requests, not stored events: remember them
	// for inspection; tests drive explicit previews with a duration.
	s.pendingRequests = nil
	for _, line := range req.Bookings {
		var layout string
		var start int
		if err := decodePair(line, &layout, &start); err != nil {
			return fmt.Errorf("booking: %w", err)
		}
		if _, ok := s.venues[layout]; !ok {
			return fmt.Errorf("booking references unknown layout %q", layout)
		}
		s.pendingRequests = append(s.pendingRequests, PendingRequest{Venue: layout, Start: start})
	}
	s.version = 1
	return nil
}

// PendingRequest is a fixture booking awaiting an explicit preview/commit.
type PendingRequest struct {
	Venue string `json:"venue"`
	Start int    `json:"start"`
}

// BulkLine adds an unrelated session on a dedicated hall range; used by the
// 100k-row performance scenario.
type BulkLine struct {
	Layout string `json:"layout"`
	Start  int    `json:"start"`
	End    int    `json:"end"`
}

// BulkRequest appends a large number of events without touching the working
// halls, exercising the per-hall indexes instead of a full-table scan.
type BulkRequest struct {
	Count      int    `json:"count"`
	HallPrefix string `json:"hallPrefix"`
	StartAt    int    `json:"startAt"`
	Step       int    `json:"step"`
	Duration   int    `json:"duration"`
}

// BulkLoad appends count confirmed events on synthetic halls z0..zN.
func (s *Store) BulkLoad(req BulkRequest) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if req.Count <= 0 || req.Step <= 0 || req.Duration <= 0 {
		return 0, &ServiceError{Code: "VALIDATION", Message: "count, step and duration must be positive"}
	}
	prefix := req.HallPrefix
	if prefix == "" {
		prefix = "z"
	}
	loaded := 0
	for i := 0; i < req.Count; i++ {
		hall := fmt.Sprintf("%s%d", prefix, i)
		layout := hall
		s.EnsureHall(hall)
		if err := s.EnsureVenue(layout, []string{hall}); err != nil {
			return loaded, err
		}
		start := req.StartAt + i*req.Step
		if _, err := s.insertEvent(layout, start, start+req.Duration, "confirmed"); err != nil {
			return loaded, err
		}
		loaded++
	}
	s.rebuildAllIndexes()
	s.version++
	return loaded, nil
}

// SeedEvent installs one event directly (tests use it for controlled worlds)
// and schedules the changeovers for its adjacencies.
func (s *Store) SeedEvent(layout string, start, end int, status string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.venues[layout]
	if !ok {
		return "", &ServiceError{Code: "VALIDATION", Message: "unknown venue: " + layout}
	}
	if h, bad := s.eventCollides(v.Halls, start, end, nil, ""); bad {
		return "", &ServiceError{Code: "VALIDATION", Message: "hall busy: " + h}
	}
	ev, err := s.insertEvent(layout, start, end, status)
	if err != nil {
		return "", err
	}
	if err := s.scheduleAdjacenciesFor(ev); err != nil {
		return "", err
	}
	s.rebuildAllIndexes()
	s.version++
	return ev.ID, nil
}

// scheduleAdjacenciesFor computes and persists changeovers around a freshly
// inserted event using the same exhaustive batch logic as a preview, with the
// stored event acting as the candidate.
func (s *Store) scheduleAdjacenciesFor(ev *Event) error {
	v := s.venues[ev.Venue]
	tasks, dissolvedIDs, err := s.buildInsertionBatch(v, ev)
	if err != nil {
		return err
	}
	for _, id := range dissolvedIDs {
		s.deleteChangeover(id)
	}
	if len(tasks) == 0 {
		return nil
	}
	res, constraints := s.Solve(SolveInput{Tasks: tasks, Fixed: s.allFixedCOs()})
	if res == nil {
		return &ServiceError{Code: "UNSATISFIABLE", Message: summarizeConstraints(constraints)}
	}
	for i, plan := range res.Plans {
		t := res.Tasks[i]
		if t.ExistingID != "" {
			if !plan.Moved {
				continue
			}
			s.deleteChangeover(t.ExistingID)
		}
		co := &Changeover{
			ID: s.nextID("co"), FromVenue: plan.FromVenue, ToVenue: plan.ToVenue,
			Worker: plan.Worker, Start: plan.Start, End: plan.End,
			PredEvent: t.PredEvent, SuccEvent: t.SuccEvent,
		}
		s.insertChangeover(co)
	}
	return nil
}

func (s *Store) resetLocked() {
	s.halls = map[string]*Hall{}
	s.hallOrder = map[string]int{}
	s.venues = map[string]*Venue{}
	s.venueOrder = map[string]int{}
	s.workers = map[string]*Worker{}
	s.workerOrder = map[string]int{}
	s.specs = map[string]TransferSpec{}
	s.travel = map[string]int{}
	s.events = map[string]*Event{}
	s.changeovers = map[string]*Changeover{}
	s.hallEvents = map[string][]string{}
	s.hallCOs = map[string][]string{}
	s.idSeq = 0
	s.version = 0
}

func decodeTriple(line []json.RawMessage, a, b *string, c *int) error {
	if len(line) != 3 {
		return fmt.Errorf("expected 3 elements, got %d", len(line))
	}
	if err := json.Unmarshal(line[0], a); err != nil {
		return err
	}
	if err := json.Unmarshal(line[1], b); err != nil {
		return err
	}
	return json.Unmarshal(line[2], c)
}

func decodePair(line []json.RawMessage, a *string, b *int) error {
	if len(line) != 2 {
		return fmt.Errorf("expected 2 elements, got %d", len(line))
	}
	if err := json.Unmarshal(line[0], a); err != nil {
		return err
	}
	return json.Unmarshal(line[1], b)
}
