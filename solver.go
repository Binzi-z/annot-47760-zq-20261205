package venue

import "sort"

// Task is one directed changeover that must be placed inside a window jointly
// bounded by the end of the preceding session and the start of the next one.
type Task struct {
	FromVenue  string
	ToVenue    string
	PredEvent  string // predecessor event id ("" when bounded by the clock)
	SuccEvent  string // successor event id
	WindowLo   int    // earliest permitted start (predecessor end)
	WindowHi   int    // latest permitted start (successor start - work duration)
	Spec       TransferSpec
	OrigStart  int // prior scheduled start when re-solving movable COs; -1 if new
	Fixed      bool
	FixedCO    *Changeover // set when Fixed
	Rooms      []string
	Anchor     string
	ExistingID string // changeover id when this replaces a movable CO; "" if new
}

// SolveInput is a batch of directed changeovers scheduled together against the
// store's current events and locked changeovers.
type SolveInput struct {
	Tasks          []Task        // free tasks (brand new or rebuilt from movable COs)
	Fixed          []*Changeover // locked, already-started COs pre-placed as constraints
	ExtraEvent     *Event        // provisional booking event, considered for hall clashes
	ExcludeEventID string        // event being cancelled; ignored in hall collision checks
}

// SolveResult is one fully-feasible batch solution. Plans and Tasks align by
// index, so callers can read adjacency/existing-CO identity without re-mapping.
type SolveResult struct {
	Plans       []PlanCO
	Tasks       []Task
	Rescheduled int
}

type blockerSet map[string]Constraint

func (b blockerSet) add(c Constraint) { b[constraintKey(c)] = c }

type placed struct {
	task   Task
	worker string
	start  int
	end    int
}

// Solve exhaustively schedules the changeover batch minute by minute. Every
// task occupies the union of both layouts' physical halls and needs one
// qualified worker; a worker moving between anchors must fit the configured
// travel time. It returns the best solution or the collected, deduplicated
// resource constraints proving the batch is unsatisfiable.
func (s *Store) Solve(in SolveInput) (*SolveResult, []Constraint) {
	blockers := blockerSet{}
	extra := map[string]*Event{}
	if in.ExtraEvent != nil {
		extra[in.ExtraEvent.ID] = in.ExtraEvent
	}

	// Locked changeovers (work already started) cannot move. They are
	// pre-placed and only validated for hall/worker consistency.
	state := make([]placed, 0, len(in.Tasks)+len(in.Fixed))
	for _, co := range in.Fixed {
		sp, ok := co.Spec(s)
		if !ok {
			blockers.add(Constraint{
				Kind: "SPEC_MISSING", Resource: specKey(co.FromVenue, co.ToVenue),
				FromVenue: co.FromVenue, ToVenue: co.ToVenue,
			})
			continue
		}
		if h, bad := s.eventCollides(co.Rooms(s), co.Start, co.End, extra, in.ExcludeEventID); bad {
			blockers.add(Constraint{
				Kind: "HALL_BUSY", Resource: h,
				FromVenue: co.FromVenue, ToVenue: co.ToVenue,
				WindowLo: co.Start, WindowHi: co.Start,
			})
			continue
		}
		state = append(state, placed{
			task: Task{
				FromVenue: co.FromVenue, ToVenue: co.ToVenue,
				WindowLo: co.Start, WindowHi: co.Start, Spec: sp,
				OrigStart: co.Start, Rooms: co.Rooms(s), Anchor: co.Anchor(s),
				Fixed: true, FixedCO: co, ExistingID: co.ID,
			},
			worker: co.Worker, start: co.Start, end: co.End,
		})
	}

	workerIDs := make([]string, 0, len(s.workers))
	for id := range s.workers {
		workerIDs = append(workerIDs, id)
	}
	sort.Slice(workerIDs, func(i, j int) bool {
		return s.workerOrder[workerIDs[i]] < s.workerOrder[workerIDs[j]]
	})

	free := make([]Task, 0, len(in.Tasks))
	for _, t := range in.Tasks {
		if t.WindowHi < t.WindowLo {
			blockers.add(Constraint{
				Kind: "HALL_BUSY", Resource: t.Anchor,
				FromVenue: t.FromVenue, ToVenue: t.ToVenue,
				WindowLo: t.WindowLo, WindowHi: t.WindowHi,
				Detail: "adjacent sessions leave no minute long enough for the changeover",
			})
			continue
		}
		// The required physical halls must be free of events across the window.
		if h, bad := s.eventCollides(t.Rooms, t.WindowLo, t.WindowHi+t.Spec.Duration, extra, in.ExcludeEventID); bad {
			blockers.add(Constraint{
				Kind: "HALL_BUSY", Resource: h,
				FromVenue: t.FromVenue, ToVenue: t.ToVenue,
				WindowLo: t.WindowLo, WindowHi: t.WindowHi,
				Detail: "physical sub-room occupied by a confirmed session inside the window",
			})
			continue
		}
		if co, bad := s.fixedCOCollides(t.Rooms, t.WindowLo, t.WindowHi+t.Spec.Duration); bad {
			blockers.add(Constraint{
				Kind: "HALL_BUSY", Resource: co.Anchor(s),
				FromVenue: t.FromVenue, ToVenue: t.ToVenue,
				WindowLo: t.WindowLo, WindowHi: t.WindowHi,
				Detail: "a changeover already in progress occupies the sub-room",
			})
			continue
		}
		free = append(free, t)
	}

	// Tightest window first; ties favor earlier adjacent sessions, then halls.
	sort.SliceStable(free, func(i, j int) bool {
		a, b := free[i], free[j]
		la, lb := a.WindowHi-a.WindowLo, b.WindowHi-b.WindowLo
		if la != lb {
			return la < lb
		}
		if a.WindowLo != b.WindowLo {
			return a.WindowLo < b.WindowLo
		}
		return s.hallOrder[a.Anchor] < s.hallOrder[b.Anchor]
	})

	// An empty free batch is trivially feasible once fixed changeovers passed
	// validation; otherwise the blockers collected above explain the failure.
	if len(free) == 0 {
		if len(blockers) > 0 {
			return nil, sortedConstraints(blockers)
		}
		plans := make([]PlanCO, 0, len(state))
		placedTasks := make([]Task, 0, len(state))
		for _, p := range state {
			plans = append(plans, PlanCO{
				FromVenue: p.task.FromVenue, ToVenue: p.task.ToVenue,
				Worker: p.worker, Start: p.start, End: p.end,
			})
			placedTasks = append(placedTasks, p.task)
		}
		return &SolveResult{Plans: plans, Tasks: placedTasks}, nil
	}

	var best []placed
	bestResched := 0

	var dfs func(idx int, resched int)
	dfs = func(idx int, resched int) {
		if idx == len(free) {
			if best == nil || betterSolution(resched, state, bestResched, best, s) {
				best = append([]placed(nil), state...)
				bestResched = resched
			}
			return
		}
		t := free[idx]
		// Keeping an existing CO at its original start counts as no reschedule,
		// so try that minute first; then exhaust every remaining minute.
		if t.OrigStart >= t.WindowLo && t.OrigStart <= t.WindowHi {
			if next, ok := s.tryPlace(state, t, t.OrigStart, workerIDs, blockers); ok {
				state = next
				dfs(idx+1, resched)
				state = state[:len(state)-1]
			}
		}
		for start := t.WindowLo; start <= t.WindowHi; start++ {
			if start == t.OrigStart {
				continue
			}
			next, ok := s.tryPlace(state, t, start, workerIDs, blockers)
			if !ok {
				continue
			}
			moved := 0
			if t.ExistingID != "" {
				moved = 1 // only a re-placed existing CO counts as a reschedule
			}
			state = next
			dfs(idx+1, resched+moved)
			state = state[:len(state)-1]
		}
	}
	dfs(0, 0)

	if best == nil {
		return nil, sortedConstraints(blockers)
	}

	sort.Slice(best, func(i, j int) bool {
		a, b := best[i], best[j]
		if a.start != b.start {
			return a.start < b.start
		}
		if s.hallOrder[a.task.Anchor] != s.hallOrder[b.task.Anchor] {
			return s.hallOrder[a.task.Anchor] < s.hallOrder[b.task.Anchor]
		}
		return a.task.ToVenue < b.task.ToVenue
	})
	plans := make([]PlanCO, 0, len(best))
	placedTasks := make([]Task, 0, len(best))
	resched := 0
	for _, p := range best {
		moved := p.task.ExistingID != "" && p.start != p.task.OrigStart
		if moved {
			resched++
		}
		plans = append(plans, PlanCO{
			FromVenue: p.task.FromVenue, ToVenue: p.task.ToVenue,
			Worker: p.worker, Start: p.start, End: p.end, Moved: moved,
		})
		placedTasks = append(placedTasks, p.task)
	}
	return &SolveResult{Plans: plans, Tasks: placedTasks, Rescheduled: resched}, nil
} // tryPlace validates hall occupancy, qualification, worker workload and travel
// for one (task, start) minute, returning the extended state on success. Every
// rejected edge is recorded so a fully-unsatisfiable batch names its causes.
func (s *Store) tryPlace(state []placed, t Task, start int, workerIDs []string, blockers blockerSet) ([]placed, bool) {
	end := start + t.Spec.Duration

	// Physical halls must not overlap any already placed changeover.
	for _, p := range state {
		for _, h := range t.Rooms {
			for _, ph := range p.task.Rooms {
				if h == ph && overlap(start, end, p.start, p.end) {
					blockers.add(Constraint{
						Kind: "HALL_BUSY", Resource: h,
						FromVenue: t.FromVenue, ToVenue: t.ToVenue,
						WindowLo: t.WindowLo, WindowHi: t.WindowHi,
						Detail: "sub-room already occupied by another changeover in the batch",
					})
					return nil, false
				}
			}
		}
	}

	anyQualified := false
	for _, wid := range workerIDs {
		w := s.workers[wid]
		if !w.Qualifs[t.Spec.Qualification] {
			continue
		}
		anyQualified = true

		ok := true
		for _, p := range state {
			if p.worker != wid {
				continue
			}
			// The worker cannot run overlapping changeovers.
			if overlap(start, end, p.start, p.end) {
				blockers.add(Constraint{
					Kind: "WORKER_BUSY", Resource: wid,
					FromVenue: t.FromVenue, ToVenue: t.ToVenue,
					WindowLo: t.WindowLo, WindowHi: t.WindowHi,
					Detail: "qualified worker already assigned in an overlapping window",
				})
				ok = false
				break
			}
			// Sequential work must leave room for travel between anchor halls.
			var fromAnchor, toAnchor string
			var workEnd, workStart int
			if p.end <= start {
				fromAnchor, toAnchor = p.task.Anchor, t.Anchor
				workEnd, workStart = p.end, start
			} else {
				fromAnchor, toAnchor = t.Anchor, p.task.Anchor
				workEnd, workStart = end, p.start
			}
			travel, known := s.Travel(fromAnchor, toAnchor)
			if !known {
				blockers.add(Constraint{
					Kind: "TRAVEL_TOO_TIGHT", Resource: fromAnchor + "->" + toAnchor,
					FromVenue: t.FromVenue, ToVenue: t.ToVenue,
					Detail: "no directed travel time configured between anchor halls",
				})
				ok = false
				break
			}
			if workStart-workEnd < travel {
				blockers.add(Constraint{
					Kind: "TRAVEL_TOO_TIGHT", Resource: fromAnchor + "->" + toAnchor,
					FromVenue: t.FromVenue, ToVenue: t.ToVenue,
					WindowLo: t.WindowLo, WindowHi: t.WindowHi,
					Detail: "gap between changeovers is shorter than worker travel time",
				})
				ok = false
				break
			}
		}
		if ok {
			return append(state, placed{task: t, worker: wid, start: start, end: end}), true
		}
	}
	if !anyQualified {
		blockers.add(Constraint{
			Kind: "WORKER_QUALIFICATION", Resource: t.Spec.Qualification,
			FromVenue: t.FromVenue, ToVenue: t.ToVenue,
			WindowLo: t.WindowLo, WindowHi: t.WindowHi,
			Detail: "no worker holds the qualification required by the transfer spec",
		})
	}
	return nil, false
}

// betterSolution implements the ordering: fewer rescheduled changeovers first,
// then lexicographically smaller anchor-hall sequence (the hall-number rule).
func betterSolution(resched int, cand []placed, bestResched int, best []placed, s *Store) bool {
	if resched != bestResched {
		return resched < bestResched
	}
	candSeq, bestSeq := anchorSeq(cand, s), anchorSeq(best, s)
	for i := range candSeq {
		if i >= len(bestSeq) {
			return false
		}
		if candSeq[i] != bestSeq[i] {
			return s.hallOrder[candSeq[i]] < s.hallOrder[bestSeq[i]]
		}
	}
	return len(candSeq) < len(bestSeq)
}

func anchorSeq(ps []placed, s *Store) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.task.Anchor
	}
	sort.Strings(out)
	return out
}

func sortedConstraints(b blockerSet) []Constraint {
	out := make([]Constraint, 0, len(b))
	for _, c := range b {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return constraintKey(out[i]) < constraintKey(out[j]) })
	return out
}
