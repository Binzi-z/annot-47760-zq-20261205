package venue

import (
	"fmt"
	"sort"
	"sync"
)

// Store is the in-memory, mutex-guarded system state. All mutating requests
// run under Lock(); solving runs under RLock() and never mutates state.
type Store struct {
	mu sync.RWMutex

	halls       map[string]*Hall
	hallOrder   map[string]int
	venues      map[string]*Venue
	venueOrder  map[string]int
	workers     map[string]*Worker
	workerOrder map[string]int
	specs       map[string]TransferSpec
	travel      map[string]int // directed hall-pair minutes; same hall is always 0

	events      map[string]*Event
	changeovers map[string]*Changeover

	hallEvents map[string][]string // event ids per hall, sorted by start
	hallCOs    map[string][]string // changeover ids per hall, sorted by start

	version int
	now     int // current minute; changeovers started at/before now are locked
	horizon int // exclusive upper bound for earliest-slot enumeration
	idSeq   int

	pendingRequests []PendingRequest
}

func NewStore(now, horizon int) *Store {
	return &Store{
		halls:       map[string]*Hall{},
		hallOrder:   map[string]int{},
		venues:      map[string]*Venue{},
		venueOrder:  map[string]int{},
		workers:     map[string]*Worker{},
		workerOrder: map[string]int{},
		specs:       map[string]TransferSpec{},
		travel:      map[string]int{},
		events:      map[string]*Event{},
		changeovers: map[string]*Changeover{},
		hallEvents:  map[string][]string{},
		hallCOs:     map[string][]string{},
		now:         now,
		horizon:     horizon,
	}
}

func (s *Store) Version() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.version
}

func (s *Store) Now() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.now
}

func (s *Store) Horizon() int { return s.horizon }

// SetNow moves the test clock; it does not bump the optimistic version.
func (s *Store) SetNow(minute int) {
	s.mu.Lock()
	s.now = minute
	s.mu.Unlock()
}

func (s *Store) nextID(prefix string) string {
	s.idSeq++
	return fmt.Sprintf("%s%d", prefix, s.idSeq)
}

// Travel returns the worker travel minutes between two anchor halls. The
// directed pair must be explicitly configured; same-hall travel is zero.
func (s *Store) Travel(from, to string) (int, bool) {
	if from == to {
		return 0, true
	}
	d, ok := s.travel[travelKey(from, to)]
	return d, ok
}

func travelKey(from, to string) string { return from + "\x00" + to }

// ---- static catalog mutation (used by loaders, under write lock) ----

func (s *Store) EnsureHall(id string) {
	if _, ok := s.halls[id]; ok {
		return
	}
	s.hallOrder[id] = len(s.hallOrder)
	s.halls[id] = &Hall{ID: id}
	s.hallEvents[id] = nil
	s.hallCOs[id] = nil
}

// EnsureVenue registers a layout. The venue id may be a composite layout name
// such as "a+b"; halls are created on demand and kept in listed order.
func (s *Store) EnsureVenue(id string, halls []string) error {
	if len(halls) == 0 {
		return fmt.Errorf("venue %q has no halls", id)
	}
	for _, h := range halls {
		s.EnsureHall(h)
	}
	if v, ok := s.venues[id]; ok {
		if !sameStrings(v.Halls, halls) {
			return fmt.Errorf("venue %q redefined with different halls", id)
		}
		return nil
	}
	s.venueOrder[id] = len(s.venueOrder)
	cp := append([]string(nil), halls...)
	s.venues[id] = &Venue{ID: id, Halls: cp}
	return nil
}

func (s *Store) EnsureWorker(id string, qualifs []string) {
	if w, ok := s.workers[id]; ok {
		for _, q := range qualifs {
			w.Qualifs[q] = true
		}
		return
	}
	s.workerOrder[id] = len(s.workerOrder)
	q := map[string]bool{}
	for _, x := range qualifs {
		q[x] = true
	}
	s.workers[id] = &Worker{ID: id, Qualifs: q}
}

func (s *Store) AddSpec(sp TransferSpec) error {
	if _, ok := s.venues[sp.FromLayout]; !ok {
		return fmt.Errorf("transfer spec references unknown layout %q", sp.FromLayout)
	}
	if _, ok := s.venues[sp.ToLayout]; !ok {
		return fmt.Errorf("transfer spec references unknown layout %q", sp.ToLayout)
	}
	if sp.Duration < 0 {
		return fmt.Errorf("transfer spec %s->%s has negative duration", sp.FromLayout, sp.ToLayout)
	}
	s.specs[specKey(sp.FromLayout, sp.ToLayout)] = sp
	return nil
}

func (s *Store) SetTravel(from, to string, minutes int) error {
	if _, ok := s.halls[from]; !ok {
		return fmt.Errorf("travel references unknown hall %q", from)
	}
	if _, ok := s.halls[to]; !ok {
		return fmt.Errorf("travel references unknown hall %q", to)
	}
	if minutes < 0 {
		return fmt.Errorf("travel %s->%s negative", from, to)
	}
	s.travel[travelKey(from, to)] = minutes
	return nil
}

// ---- events / changeovers ----

func (s *Store) Event(id string) (*Event, bool) {
	e, ok := s.events[id]
	return e, ok
}

func (s *Store) Changeover(id string) (*Changeover, bool) {
	c, ok := s.changeovers[id]
	return c, ok
}

// insertEvent registers an event and returns its id.
func (s *Store) insertEvent(venueID string, start, end int, status string) (*Event, error) {
	v, ok := s.venues[venueID]
	if !ok {
		return nil, fmt.Errorf("unknown venue %q", venueID)
	}
	if end <= start {
		return nil, fmt.Errorf("event %s: end %d must exceed start %d", venueID, end, start)
	}
	id := s.nextID("e")
	e := &Event{ID: id, Venue: v.ID, Start: start, End: end, Status: status}
	s.events[id] = e
	for _, h := range v.Halls {
		s.hallEvents[h] = insertEventIDOrdered(s, s.hallEvents[h], id)
	}
	return e, nil
}

// insertEventIDOrdered keeps each per-hall event index sorted by (start, id),
// the same order rebuildAllIndexes establishes, so binary search stays valid
// regardless of insertion order.
func insertEventIDOrdered(s *Store, ids []string, id string) []string {
	e := s.events[id]
	pos := sort.Search(len(ids), func(i int) bool {
		cur := s.events[ids[i]]
		if cur.Start != e.Start {
			return cur.Start > e.Start
		}
		return cur.ID > e.ID
	})
	ids = append(ids, "")
	copy(ids[pos+1:], ids[pos:])
	ids[pos] = id
	return ids
}

func (s *Store) insertChangeover(co *Changeover) {
	s.changeovers[co.ID] = co
	for _, h := range co.Rooms(s) {
		s.hallCOs[h] = insertCOIDOrdered(s, s.hallCOs[h], co.ID)
	}
}

// insertCOIDOrdered keeps each per-hall changeover index sorted by (start, id).
func insertCOIDOrdered(s *Store, ids []string, id string) []string {
	co := s.changeovers[id]
	pos := sort.Search(len(ids), func(i int) bool {
		cur := s.changeovers[ids[i]]
		if cur.Start != co.Start {
			return cur.Start > co.Start
		}
		return cur.ID > co.ID
	})
	ids = append(ids, "")
	copy(ids[pos+1:], ids[pos:])
	ids[pos] = id
	return ids
}

func (s *Store) deleteChangeover(id string) {
	co, ok := s.changeovers[id]
	if !ok {
		return
	}
	for _, h := range co.Rooms(s) {
		ids := s.hallCOs[h]
		for i, x := range ids {
			if x == id {
				s.hallCOs[h] = append(ids[:i], ids[i+1:]...)
				break
			}
		}
	}
	delete(s.changeovers, id)
}

func (s *Store) deleteEvent(id string) {
	e, ok := s.events[id]
	if !ok {
		return
	}
	for _, h := range e.Rooms(s) {
		ids := s.hallEvents[h]
		for i, x := range ids {
			if x == id {
				s.hallEvents[h] = append(ids[:i], ids[i+1:]...)
				break
			}
		}
	}
	delete(s.events, id)
}

// rebuildAllIndexes re-sorts every per-hall index; used after bulk loads.
func (s *Store) rebuildAllIndexes() {
	for h := range s.halls {
		sort.Slice(s.hallEvents[h], func(i, j int) bool {
			a, b := s.events[s.hallEvents[h][i]], s.events[s.hallEvents[h][j]]
			if a.Start != b.Start {
				return a.Start < b.Start
			}
			return a.ID < b.ID
		})
		sort.Slice(s.hallCOs[h], func(i, j int) bool {
			a, b := s.changeovers[s.hallCOs[h][i]], s.changeovers[s.hallCOs[h][j]]
			if a.Start != b.Start {
				return a.Start < b.Start
			}
			return a.ID < b.ID
		})
	}
}

// hallNeighbors returns the immediate predecessor (largest start below start)
// and successor (smallest start above end) events on a hall. Callers must
// first establish that [start,end) does not itself collide with an event.
func (s *Store) hallNeighbors(hall string, start, end int) (pred, succ *Event) {
	ids := s.hallEvents[hall]
	i := sort.Search(len(ids), func(i int) bool {
		return s.events[ids[i]].Start >= start
	})
	if i > 0 {
		pred = s.events[ids[i-1]]
	}
	j := sort.Search(len(ids), func(i int) bool {
		return s.events[ids[i]].Start > end
	})
	if j < len(ids) {
		succ = s.events[ids[j]]
	}
	return
}

// eventCollides scans the hall indexes (binary search, no full-table scan) for
// any event overlapping [lo,hi) on the given halls. extra are provisional
// events (the candidate booking); excludeID is an event that is about to be
// removed (a cancellation in progress) and must be ignored.
func (s *Store) eventCollides(halls []string, lo, hi int, extra map[string]*Event, excludeID string) (string, bool) {
	for _, h := range halls {
		ids := s.hallEvents[h]
		i := sort.Search(len(ids), func(i int) bool {
			return s.events[ids[i]].Start >= hi
		})
		for k := 0; k < i; k++ {
			e := s.events[ids[k]]
			if e.ID == excludeID {
				continue
			}
			if overlap(lo, hi, e.Start, e.End) {
				return h, true
			}
		}
		for _, e := range extra {
			if e.ID == excludeID {
				continue
			}
			for _, rh := range e.Rooms(s) {
				if rh == h && overlap(lo, hi, e.Start, e.End) {
					return h, true
				}
			}
		}
	}
	return "", false
}

// fixedCOCollides checks locked changeovers (already started under the clock)
// overlapping [lo,hi) on the halls.
func (s *Store) fixedCOCollides(halls []string, lo, hi int) (*Changeover, bool) {
	for _, h := range halls {
		ids := s.hallCOs[h]
		i := sort.Search(len(ids), func(i int) bool {
			return s.changeovers[ids[i]].Start >= hi
		})
		for k := 0; k < i; k++ {
			co := s.changeovers[ids[k]]
			if co.Start <= s.now && overlap(lo, hi, co.Start, co.End) {
				return co, true
			}
		}
	}
	return nil, false
}

// allMovableCOs returns every not-yet-started changeover in id order. Workers
// are a global resource, so scheduling needs the complete movable set.
func (s *Store) allMovableCOs() []*Changeover {
	ids := make([]string, 0, len(s.changeovers))
	for id, co := range s.changeovers {
		if co.Start > s.now {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]*Changeover, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.changeovers[id])
	}
	return out
}

// allFixedCOs returns every locked (already-started) changeover in id order.
func (s *Store) allFixedCOs() []*Changeover {
	ids := make([]string, 0, len(s.changeovers))
	for id, co := range s.changeovers {
		if co.Start <= s.now {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]*Changeover, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.changeovers[id])
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
