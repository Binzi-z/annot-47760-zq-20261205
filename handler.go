package venue

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
)

// Handler wires the store to net/http. Tests call ServeHTTP directly with
// httptest.NewRecorder, so no network listener is required.
type Handler struct {
	Store *Store
}

func NewHandler(s *Store) *Handler { return &Handler{Store: s} }

func (h *Handler) Mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/load", h.handleLoad)
	mux.HandleFunc("/admin/seed", h.handleSeed)
	mux.HandleFunc("/admin/bulk", h.handleBulk)
	mux.HandleFunc("/state", h.handleState)
	mux.HandleFunc("/bookings/preview", h.handlePreview)
	mux.HandleFunc("/bookings", h.handleBookings)
	mux.HandleFunc("/events/", h.handleEvent)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeErr(w http.ResponseWriter, err error) {
	var se *ServiceError
	code := http.StatusInternalServerError
	kind := "INTERNAL"
	if errors.As(err, &se) {
		kind = se.Code
		switch se.Code {
		case "VALIDATION", "NOT_FOUND":
			code = http.StatusBadRequest
		case "VERSION_CONFLICT":
			code = http.StatusConflict
		case "LOCKED":
			code = http.StatusConflict
		case "UNSATISFIABLE":
			code = http.StatusConflict
		}
	}
	writeJSON(w, code, map[string]string{"error": kind, "message": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "VALIDATION", "message": "missing request body"})
		return false
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "VALIDATION", "message": "invalid JSON: " + err.Error()})
		return false
	}
	return true
}

func (h *Handler) handleLoad(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "VALIDATION", "message": "POST only"})
		return
	}
	var req FixtureRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.Store.LoadFixture(req); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": h.Store.Version()})
}

type seedRequest struct {
	Venue  string `json:"venue"`
	Start  int    `json:"start"`
	End    int    `json:"end"`
	Status string `json:"status"` // confirmed | pending (default pending)
}

func (h *Handler) handleSeed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "VALIDATION", "message": "POST only"})
		return
	}
	var req seedRequest
	if !decode(w, r, &req) {
		return
	}
	status := req.Status
	if status == "" {
		status = "pending"
	}
	id, err := h.Store.SeedEvent(req.Venue, req.Start, req.End, status)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"eventId": id, "version": h.Store.Version()})
}

func (h *Handler) handleBulk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "VALIDATION", "message": "POST only"})
		return
	}
	var req BulkRequest
	if !decode(w, r, &req) {
		return
	}
	loaded, err := h.Store.BulkLoad(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"loaded": loaded, "version": h.Store.Version()})
}

func (h *Handler) handlePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "VALIDATION", "message": "POST only"})
		return
	}
	var req PreviewRequest
	if !decode(w, r, &req) {
		return
	}
	resp, err := h.Store.PreviewBooking(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	status := http.StatusOK
	if !resp.Feasible {
		status = http.StatusConflict
	}
	writeJSON(w, status, resp)
}

func (h *Handler) handleBookings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "VALIDATION", "message": "POST only"})
		return
	}
	var req CommitRequest
	if !decode(w, r, &req) {
		return
	}
	resp, err := h.Store.CommitBooking(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (h *Handler) handleEvent(w http.ResponseWriter, r *http.Request) {
	// /events/{id}/cancel
	id, ok := strings.CutPrefix(r.URL.Path, "/events/")
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "NOT_FOUND", "message": "unknown route"})
		return
	}
	parts := strings.Split(strings.Trim(id, "/"), "/")
	if len(parts) != 2 || parts[1] != "cancel" || r.Method != http.MethodPost {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "NOT_FOUND", "message": "unknown route"})
		return
	}
	var req struct {
		ExpectedVersion int `json:"expectedVersion"`
	}
	if !decode(w, r, &req) {
		return
	}
	resp, err := h.Store.CancelEvent(parts[0], req.ExpectedVersion)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// Snapshot is the full state exposed at /state for assertions and debugging.
type Snapshot struct {
	Version         int              `json:"version"`
	Now             int              `json:"now"`
	Rooms           []string         `json:"rooms"`
	Venues          []Venue          `json:"venues"`
	Workers         []Worker         `json:"workers"`
	Specs           []TransferSpec   `json:"specs"`
	Travel          []TravelEdge     `json:"travel"`
	Events          []Event          `json:"events"`
	Changeovers     []Changeover     `json:"changeovers"`
	PendingRequests []PendingRequest `json:"pendingRequests,omitempty"`
}

// TravelEdge is one configured directed travel minute pair.
type TravelEdge struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Minutes int    `json:"minutes"`
}

func (h *Handler) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "VALIDATION", "message": "GET only"})
		return
	}
	s := h.Store
	s.mu.RLock()
	defer s.mu.RUnlock()

	snap := Snapshot{
		Version:     s.version,
		Now:         s.now,
		Rooms:       []string{},
		Venues:      []Venue{},
		Workers:     []Worker{},
		Specs:       []TransferSpec{},
		Travel:      []TravelEdge{},
		Events:      []Event{},
		Changeovers: []Changeover{},
	}
	for id := range s.halls {
		snap.Rooms = append(snap.Rooms, id)
	}
	sort.Slice(snap.Rooms, func(i, j int) bool { return s.hallOrder[snap.Rooms[i]] < s.hallOrder[snap.Rooms[j]] })
	for _, v := range s.venues {
		snap.Venues = append(snap.Venues, *v)
	}
	sort.Slice(snap.Venues, func(i, j int) bool { return s.venueOrder[snap.Venues[i].ID] < s.venueOrder[snap.Venues[j].ID] })
	for _, w := range s.workers {
		snap.Workers = append(snap.Workers, *w)
	}
	sort.Slice(snap.Workers, func(i, j int) bool { return s.workerOrder[snap.Workers[i].ID] < s.workerOrder[snap.Workers[j].ID] })
	for _, sp := range s.specs {
		snap.Specs = append(snap.Specs, sp)
	}
	sort.Slice(snap.Specs, func(i, j int) bool {
		if snap.Specs[i].FromLayout != snap.Specs[j].FromLayout {
			return snap.Specs[i].FromLayout < snap.Specs[j].FromLayout
		}
		return snap.Specs[i].ToLayout < snap.Specs[j].ToLayout
	})
	for k, mins := range s.travel {
		parts := strings.SplitN(k, "\x00", 2)
		snap.Travel = append(snap.Travel, TravelEdge{From: parts[0], To: parts[1], Minutes: mins})
	}
	sort.Slice(snap.Travel, func(i, j int) bool {
		if snap.Travel[i].From != snap.Travel[j].From {
			return snap.Travel[i].From < snap.Travel[j].From
		}
		return snap.Travel[i].To < snap.Travel[j].To
	})
	for _, e := range s.events {
		snap.Events = append(snap.Events, *e)
	}
	sort.Slice(snap.Events, func(i, j int) bool {
		if snap.Events[i].Start != snap.Events[j].Start {
			return snap.Events[i].Start < snap.Events[j].Start
		}
		return snap.Events[i].ID < snap.Events[j].ID
	})
	for _, co := range s.changeovers {
		snap.Changeovers = append(snap.Changeovers, *co)
	}
	sort.Slice(snap.Changeovers, func(i, j int) bool {
		if snap.Changeovers[i].Start != snap.Changeovers[j].Start {
			return snap.Changeovers[i].Start < snap.Changeovers[j].Start
		}
		return snap.Changeovers[i].ID < snap.Changeovers[j].ID
	})
	snap.PendingRequests = append(snap.PendingRequests, s.pendingRequests...)
	writeJSON(w, http.StatusOK, snap)
}
