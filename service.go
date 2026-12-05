package venue

import (
	"fmt"
	"sort"
)

// ServiceError carries a stable machine-readable code alongside the message.
type ServiceError struct {
	Code    string // VALIDATION | NOT_FOUND | VERSION_CONFLICT | LOCKED
	Message string
}

func (e *ServiceError) Error() string { return e.Message }

// PreviewRequest asks for the earliest feasible opening for one venue.
type PreviewRequest struct {
	Venue    string `json:"venue"`
	Duration int    `json:"duration"`
	Earliest int    `json:"earliest"` // do not propose starts before this minute
	Latest   int    `json:"latest"`   // optional inclusive upper bound; 0 => horizon
}

// PreviewResponse is returned by both preview and a successful commit.
type PreviewResponse struct {
	Feasible    bool         `json:"feasible"`
	Version     int          `json:"version"`
	EventID     string       `json:"eventId,omitempty"`
	Venue       string       `json:"venue"`
	Start       int          `json:"start"`
	End         int          `json:"end"`
	Changeovers []PlanCO     `json:"changeovers"`
	Rescheduled int          `json:"rescheduled"`
	PlanDigest  string       `json:"planDigest"`
	Constraints []Constraint `json:"constraints,omitempty"`
}

// CommitRequest finalizes a previewed plan. The client must echo both the
// version it read and the digest of the concrete changeover solution.
type CommitRequest struct {
	Venue           string `json:"venue"`
	Start           int    `json:"start"`
	End             int    `json:"end"`
	ExpectedVersion int    `json:"expectedVersion"`
	PlanDigest      string `json:"planDigest"`
}

// gapPair is one adjacency (predecessor -> successor) that needs a directed
// changeover. Exactly one endpoint may be the provisional candidate event.
type gapPair struct {
	pred, succ         *Event
	predCand, succCand bool // endpoint is the candidate rather than a stored event
}

// PreviewBooking enumerates start minutes from the requested earliest time and
// returns the first feasible opening, tie-broken by reschedule count and hall
// number as encoded in the solver.
func (s *Store) PreviewBooking(req PreviewRequest) (*PreviewResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	v, err := s.requireVenue(req.Venue)
	if err != nil {
		return nil, err
	}
	if req.Duration <= 0 {
		return nil, &ServiceError{Code: "VALIDATION", Message: "duration must be positive"}
	}
	latest := req.Latest
	if latest == 0 {
		latest = s.horizon - req.Duration
	}
	if req.Earliest < s.now {
		return nil, &ServiceError{Code: "VALIDATION", Message: "earliest is in the past"}
	}
	if latest < req.Earliest {
		return nil, &ServiceError{Code: "VALIDATION", Message: "latest precedes earliest"}
	}

	// Earliest opening first; the first feasible minute wins.
	for start := req.Earliest; start <= latest; start++ {
		er, _, err := s.evaluateCandidate(v, start, start+req.Duration)
		if err != nil {
			return nil, err
		}
		if er != nil {
			return er.resp, nil
		}
	}

	// Exhausted the whole range: report the concrete blocking edges seen at
	// the earliest requested minute as the unsatisfiability explanation.
	_, constraints, err := s.evaluateCandidate(v, req.Earliest, req.Earliest+req.Duration)
	if err != nil {
		return nil, err
	}
	return &PreviewResponse{
		Feasible:    false,
		Version:     s.version,
		Venue:       v.ID,
		Constraints: dedupConstraints(constraints),
	}, nil
}

// evalResult bundles a feasible candidate evaluation with the exact task
// identities (existing changeover ids, adjacency endpoints) behind each plan.
type evalResult struct {
	resp          *PreviewResponse
	resolvedTasks []Task   // aligned index-for-index with resp.Changeovers
	dissolvedIDs  []string // stale-adjacency COs the candidate splits; delete on commit
}

// evaluateCandidate tests one concrete (venue, start, end) opening.
func (s *Store) evaluateCandidate(v *Venue, start, end int) (*evalResult, []Constraint, error) {
	candidate := &Event{ID: "__candidate__", Venue: v.ID, Start: start, End: end, Status: "pending"}

	// 1. The venue's physical halls must be free of events.
	if h, bad := s.eventCollides(v.Halls, start, end, nil, ""); bad {
		return nil, []Constraint{{
			Kind: "HALL_BUSY", Resource: h,
			FromVenue: v.ID, ToVenue: v.ID,
			WindowLo: start, WindowHi: end,
			Detail: "physical sub-room occupied by an existing session",
		}}, nil
	}
	if co, bad := s.fixedCOCollides(v.Halls, start, end); bad {
		return nil, []Constraint{{
			Kind: "HALL_BUSY", Resource: co.Anchor(s),
			WindowLo: start, WindowHi: end,
			Detail: "changeover already in progress occupies the sub-room",
		}}, nil
	}

	// 2. Build the full changeover batch: pair tasks plus every global movable
	//    CO, with stale-adjacency COs the insertion splits marked dissolved.
	tasks, dissolvedIDs, err := s.buildInsertionBatch(v, candidate)
	if err != nil {
		return nil, nil, err
	}

	// Locked COs are global hard constraints (their workers stay occupied).
	res, constraints := s.Solve(SolveInput{Tasks: tasks, Fixed: s.allFixedCOs(), ExtraEvent: candidate})
	if res == nil {
		return nil, constraints, nil
	}

	digest := planDigest(v.ID, start, end, res.Plans)
	return &evalResult{
		resp: &PreviewResponse{
			Feasible:    true,
			Version:     s.version,
			Venue:       v.ID,
			Start:       start,
			End:         end,
			Changeovers: res.Plans,
			Rescheduled: res.Rescheduled,
			PlanDigest:  digest,
		},
		resolvedTasks: res.Tasks,
		dissolvedIDs:  dissolvedIDs,
	}, nil, nil
}

func coTouchesHalls(s *Store, co *Changeover, halls map[string]bool) bool {
	for _, h := range co.Rooms(s) {
		if halls[h] {
			return true
		}
	}
	return false
}

// buildInsertionBatch assembles the changeover batch for inserting candidate
// into venue v: the adjacency pair tasks plus every global movable CO (workers
// are global). Movable COs whose adjacency the insertion splits are returned in
// dissolvedIDs to be deleted rather than rescheduled onto a stale pair.
func (s *Store) buildInsertionBatch(v *Venue, candidate *Event) ([]Task, []string, error) {
	pairs := s.gapPairs(v, candidate.Start, candidate.End, candidate)

	var tasks []Task
	pairAdj := map[string]bool{}
	for _, p := range pairs {
		t, ok, err := s.buildTask(p, candidate)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue // adjacent layouts need no changeover work
		}
		tasks = append(tasks, t)
		pairAdj[t.PredEvent+"->"+t.SuccEvent] = true
	}

	candidateHalls := map[string]bool{}
	for _, h := range v.Halls {
		candidateHalls[h] = true
	}
	var dissolvedIDs []string
	represented := map[string]bool{}
	for _, t := range tasks {
		if t.ExistingID != "" {
			represented[t.ExistingID] = true
		}
	}
	for _, co := range s.allMovableCOs() {
		if represented[co.ID] {
			continue // already rebuilt as a pair task
		}
		if pairAdj[co.PredEvent+"->"+co.SuccEvent] {
			continue
		}
		if coTouchesHalls(s, co, candidateHalls) {
			dissolvedIDs = append(dissolvedIDs, co.ID)
			continue
		}
		t, ok := s.taskFromChangeover(co, candidate)
		if !ok {
			continue
		}
		tasks = append(tasks, t)
	}
	sort.Strings(dissolvedIDs)
	return tasks, dissolvedIDs, nil
}

// CommitBooking re-solves the exact requested opening under the write lock and
// only persists when the read version and changeover digest both still match.
func (s *Store) CommitBooking(req CommitRequest) (*PreviewResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if req.ExpectedVersion != s.version {
		return nil, &ServiceError{
			Code:    "VERSION_CONFLICT",
			Message: fmt.Sprintf("read version %d no longer matches current version %d", req.ExpectedVersion, s.version),
		}
	}
	v, err := s.requireVenue(req.Venue)
	if err != nil {
		return nil, err
	}
	if req.End <= req.Start {
		return nil, &ServiceError{Code: "VALIDATION", Message: "end must exceed start"}
	}

	er, constraints, err := s.evaluateCandidate(v, req.Start, req.End)
	if err != nil {
		return nil, err
	}
	if er == nil {
		return &PreviewResponse{
			Feasible: false, Version: s.version, Venue: v.ID,
			Start: req.Start, End: req.End, Constraints: dedupConstraints(constraints),
		}, &ServiceError{Code: "UNSATISFIABLE", Message: "the requested opening is no longer satisfiable"}
	}
	resp := er.resp
	if resp.PlanDigest != req.PlanDigest {
		return nil, &ServiceError{
			Code:    "VERSION_CONFLICT",
			Message: "the concrete changeover plan changed after the preview; re-fetch the preview",
		}
	}

	// Persist: insert the event, drop stale-adjacency COs, then apply each plan
	// entry by either leaving an unchanged CO in place or replacing/creating it.
	ev, err := s.insertEvent(v.ID, req.Start, req.End, "pending")
	if err != nil {
		return nil, err
	}
	resp.EventID = ev.ID

	for _, id := range er.dissolvedIDs {
		s.deleteChangeover(id)
	}
	for i, plan := range resp.Changeovers {
		t := er.resolvedTasks[i]
		if t.ExistingID != "" {
			if !plan.Moved {
				continue // unchanged existing CO stays exactly as scheduled
			}
			s.deleteChangeover(t.ExistingID)
		}
		co := &Changeover{
			ID: s.nextID("co"), FromVenue: plan.FromVenue, ToVenue: plan.ToVenue,
			Worker: plan.Worker, Start: plan.Start, End: plan.End,
			PredEvent: resolveEndpoint(t.PredEvent, ev.ID),
			SuccEvent: resolveEndpoint(t.SuccEvent, ev.ID),
		}
		s.insertChangeover(co)
	}
	s.version++
	resp.Version = s.version
	return resp, nil
}

// resolveEndpoint swaps the provisional candidate marker for the real event id.
func resolveEndpoint(endpoint, newEventID string) string {
	if endpoint == "__candidate__" {
		return newEventID
	}
	return endpoint
}

// CancelEvent removes a pending, not-yet-started event and rebuilds the
// changeovers created by the new adjacency between its former neighbors.
func (s *Store) CancelEvent(eventID string, expectedVersion int) (*CancelResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if expectedVersion != s.version {
		return nil, &ServiceError{
			Code:    "VERSION_CONFLICT",
			Message: fmt.Sprintf("read version %d no longer matches current version %d", expectedVersion, s.version),
		}
	}
	ev, ok := s.events[eventID]
	if !ok {
		return nil, &ServiceError{Code: "NOT_FOUND", Message: "event not found: " + eventID}
	}
	if ev.Status == "confirmed" {
		return nil, &ServiceError{Code: "LOCKED", Message: "confirmed events stay at their original time"}
	}
	if ev.Start <= s.now {
		return nil, &ServiceError{Code: "LOCKED", Message: "the event has already started and cannot be cancelled"}
	}

	// Snapshot the adjacencies created when the event is removed.
	pairs := s.gapPairsAfterRemoval(ev)

	// Build the replacement tasks while the event and old COs still exist, so
	// adjacency identity can be preserved for the reschedule counter.
	var tasks []Task
	represented := map[string]bool{}
	for _, p := range pairs {
		t, ok, err := s.buildTask(p, nil)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if t.ExistingID != "" {
			represented[t.ExistingID] = true
		}
		tasks = append(tasks, t)
	}

	// Every other movable CO stays in the batch (workers are global); only the
	// COs that actually link the removed event have a dissolved adjacency.
	var dissolvedIDs []string
	for _, co := range s.allMovableCOs() {
		if represented[co.ID] {
			continue
		}
		if co.PredEvent == eventID || co.SuccEvent == eventID {
			dissolvedIDs = append(dissolvedIDs, co.ID)
			continue
		}
		t, ok := s.taskFromChangeover(co, nil)
		if !ok {
			continue
		}
		tasks = append(tasks, t)
	}

	// Solve before mutating so an unsatisfiable result leaves state untouched.
	// The removed event is excluded from hall checks since it will be deleted.
	res, constraints := s.Solve(SolveInput{
		Tasks: tasks, Fixed: s.allFixedCOs(), ExcludeEventID: eventID,
	})
	if res == nil {
		return nil, &ServiceError{
			Code:    "UNSATISFIABLE",
			Message: "cancellation cannot be scheduled: " + summarizeConstraints(constraints),
		}
	}

	// Commit: remove the event and its dissolved COs, then apply the plan.
	s.deleteEvent(eventID)
	for _, id := range dissolvedIDs {
		s.deleteChangeover(id)
	}
	for i, plan := range res.Plans {
		t := res.Tasks[i]
		if t.ExistingID != "" {
			if !plan.Moved {
				continue // unchanged CO keeps its id and adjacency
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
	s.version++
	return &CancelResponse{
		Feasible: true, Version: s.version, CancelledEvent: eventID,
		Changeovers: res.Plans, Rescheduled: res.Rescheduled,
	}, nil
}

// CancelResponse summarizes the post-cancellation changeover solution.
type CancelResponse struct {
	Feasible       bool         `json:"feasible"`
	Version        int          `json:"version"`
	CancelledEvent string       `json:"cancelledEvent"`
	Changeovers    []PlanCO     `json:"changeovers"`
	Rescheduled    int          `json:"rescheduled"`
	Constraints    []Constraint `json:"constraints,omitempty"`
}

// ---- adjacency / task construction ----

// gapPairs returns the distinct (predecessor -> candidate) and
// (candidate -> successor) adjacencies observed across the venue's halls.
func (s *Store) gapPairs(v *Venue, start, end int, candidate *Event) []gapPair {
	type edge struct {
		predID, succID     string
		pred, succ         *Event
		predCand, succCand bool
	}
	edges := map[string]edge{}
	for _, h := range v.Halls {
		pred, succ := s.hallNeighbors(h, start, end)
		if pred != nil {
			edges["p:"+pred.ID] = edge{predID: pred.ID, succID: candidate.ID, pred: pred, succCand: true}
		} else {
			edges["s:clock"] = edge{succID: candidate.ID, succCand: true}
		}
		if succ != nil {
			edges["s:"+succ.ID] = edge{predID: candidate.ID, succID: succ.ID, succ: succ, predCand: true}
		}
	}
	var pairs []gapPair
	for _, e := range edges {
		pairs = append(pairs, gapPair{
			pred: e.pred, succ: e.succ,
			predCand: e.predCand, succCand: e.succCand,
		})
	}
	sort.Slice(pairs, func(i, j int) bool {
		key := func(p gapPair) string {
			if p.succCand {
				if p.pred == nil {
					return "p:clock"
				}
				return "p:" + p.pred.ID
			}
			if p.succ == nil {
				return "s:clock"
			}
			return "s:" + p.succ.ID
		}
		return key(pairs[i]) < key(pairs[j])
	})
	return pairs
}

// gapPairsAfterRemoval finds, per hall, the events immediately before and after
// the removed event and pairs them across the vacated gap.
func (s *Store) gapPairsAfterRemoval(removed *Event) []gapPair {
	type edge struct {
		predID, succID string
		pred, succ     *Event
	}
	edges := map[string]edge{}
	for _, h := range removed.Rooms(s) {
		pred, succ := s.hallNeighbors(h, removed.Start, removed.End)
		if pred != nil && pred.ID == removed.ID {
			pred = nil
		}
		if succ != nil && succ.ID == removed.ID {
			succ = nil
		}
		var pid, sid string
		if pred != nil {
			pid = pred.ID
		}
		if succ != nil {
			sid = succ.ID
		}
		edges[pid+"->"+sid] = edge{predID: pid, succID: sid, pred: pred, succ: succ}
	}
	var pairs []gapPair
	for _, e := range edges {
		if e.pred == nil && e.succ == nil {
			continue
		}
		pairs = append(pairs, gapPair{pred: e.pred, succ: e.succ})
	}
	sort.Slice(pairs, func(i, j int) bool {
		key := func(p gapPair) string {
			pid, sid := "_", "_"
			if p.pred != nil {
				pid = p.pred.ID
			}
			if p.succ != nil {
				sid = p.succ.ID
			}
			return pid + "->" + sid
		}
		return key(pairs[i]) < key(pairs[j])
	})
	return pairs
}

// buildTask turns one adjacency into a solver Task with its window jointly
// bounded by the predecessor end and successor start.
func (s *Store) buildTask(p gapPair, candidate *Event) (Task, bool, error) {
	fromVenue, toVenue := "", ""
	var predID, succID string
	lo, hi := s.now, s.horizon

	switch {
	case p.succCand:
		// stored predecessor -> candidate booking
		if p.pred == nil {
			return Task{}, false, nil // clock boundary, no incoming changeover
		}
		fromVenue, toVenue = p.pred.Venue, candidate.Venue
		predID, succID = p.pred.ID, candidate.ID
		lo, hi = p.pred.End, candidate.Start
	case p.predCand:
		// candidate booking -> stored successor
		if p.succ == nil {
			return Task{}, false, nil
		}
		fromVenue, toVenue = candidate.Venue, p.succ.Venue
		predID, succID = candidate.ID, p.succ.ID
		lo, hi = candidate.End, p.succ.Start
	default:
		// post-cancellation adjacency of two stored events
		if p.pred != nil {
			fromVenue, predID = p.pred.Venue, p.pred.ID
			lo = p.pred.End
		}
		if p.succ != nil {
			toVenue, succID = p.succ.Venue, p.succ.ID
			hi = p.succ.Start
		}
	}

	if fromVenue == "" || toVenue == "" {
		return Task{}, false, nil
	}
	sp, ok := s.specs[specKey(fromVenue, toVenue)]
	if !ok {
		// No directed transfer spec for this adjacency: no changeover work.
		return Task{}, false, nil
	}
	t := Task{
		FromVenue: fromVenue, ToVenue: toVenue,
		PredEvent: predID, SuccEvent: succID,
		WindowLo: lo, WindowHi: hi - sp.Duration, Spec: sp,
		OrigStart: -1,
		Rooms:     unionRooms(s.venues[fromVenue].Halls, s.venues[toVenue].Halls),
		Anchor:    minHall(s.venues[toVenue].Halls, s.hallOrder),
	}

	// Reuse an existing not-yet-started CO scheduled for this exact adjacency.
	if id := s.findCOByAdjacency(predID, succID); id != "" {
		co := s.changeovers[id]
		if co.Start > s.now {
			t.ExistingID = id
			t.OrigStart = co.Start
		}
	}
	return t, true, nil
}

// taskFromChangeover rebuilds a Task for an existing movable CO whose
// adjacency is unchanged by the current insertion.
func (s *Store) taskFromChangeover(co *Changeover, candidate *Event) (Task, bool) {
	sp, ok := co.Spec(s)
	if !ok {
		return Task{}, false
	}
	lo, hi := s.now, s.horizon
	if co.PredEvent != "" {
		if e, ok := s.events[co.PredEvent]; ok {
			lo = e.End
		} else if candidate != nil && co.PredEvent == candidate.ID {
			lo = candidate.End
		}
	}
	if co.SuccEvent != "" {
		if e, ok := s.events[co.SuccEvent]; ok {
			hi = e.Start
		} else if candidate != nil && co.SuccEvent == candidate.ID {
			hi = candidate.Start
		}
	}
	return Task{
		FromVenue: co.FromVenue, ToVenue: co.ToVenue,
		PredEvent: co.PredEvent, SuccEvent: co.SuccEvent,
		WindowLo: lo, WindowHi: hi - sp.Duration, Spec: sp,
		OrigStart: co.Start, Rooms: co.Rooms(s), Anchor: co.Anchor(s),
		ExistingID: co.ID,
	}, true
}

func (s *Store) findCOByAdjacency(predID, succID string) string {
	for id, co := range s.changeovers {
		if co.PredEvent == predID && co.SuccEvent == succID {
			return id
		}
	}
	return ""
}

func (s *Store) requireVenue(id string) (*Venue, error) {
	v, ok := s.venues[id]
	if !ok {
		return nil, &ServiceError{Code: "VALIDATION", Message: "unknown venue: " + id}
	}
	return v, nil
}

func unionRooms(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range a {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, h := range b {
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	return out
}

func dedupConstraints(cs []Constraint) []Constraint {
	seen := map[string]bool{}
	var out []Constraint
	for _, c := range cs {
		k := constraintKey(c)
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return constraintKey(out[i]) < constraintKey(out[j]) })
	return out
}

func summarizeConstraints(cs []Constraint) string {
	if len(cs) == 0 {
		return "no feasible changeover placement"
	}
	return cs[0].Kind + " on " + cs[0].Resource
}
