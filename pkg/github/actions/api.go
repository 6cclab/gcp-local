package actions

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// maxBody bounds a request body: a run request, or one log block (the
// runner rolls blocks at 2 MB).
const maxBody = 8 << 20

func readAll(r *http.Request) ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
}

// APIHandler serves github-local's own API, for its CLI and console:
//
//	POST runs               start the workflows an event triggers (RunRequest)
//	GET  runs               list runs, newest first
//	GET  runs/{id}          one run, with its jobs and steps
//	GET  runs/{id}/events   the run's events as JSON lines, following the
//	                        run until it finishes; ?from=N skips the first N
//	POST runs/{id}/cancel   cancel a run (Cancel)
//	GET  repositories       the repositories that have runs (Repository)
//	GET  workflows?dir=D    the workflows of the repository at D (Workflows)
func (s *Service) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repositories", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"repositories": s.Repositories()})
	})
	mux.HandleFunc("GET /workflows", func(w http.ResponseWriter, r *http.Request) {
		wfs, err := ListWorkflows(r.URL.Query().Get("dir"))
		if err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, wfs)
	})
	mux.HandleFunc("POST /runs", s.apiStart)
	mux.HandleFunc("GET /runs", s.apiList)
	mux.HandleFunc("GET /runs/{id}", s.apiGet)
	mux.HandleFunc("GET /runs/{id}/events", s.apiEvents)
	mux.HandleFunc("POST /runs/{id}/cancel", s.apiCancel)
	return mux
}

func apiError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *Service) apiStart(w http.ResponseWriter, r *http.Request) {
	var req RunRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	runs, err := s.Start(req)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}
	out := make([]Run, len(runs))
	for i, run := range runs {
		out[i] = s.snapshot(run)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"runs": out})
}

func (s *Service) apiList(w http.ResponseWriter, _ *http.Request) {
	runs := s.Runs()
	out := make([]Run, len(runs))
	for i, run := range runs {
		out[i] = s.snapshot(run)
	}
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(out), "workflow_runs": out})
}

func (s *Service) runFrom(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || s.Get(id) == nil {
		apiError(w, http.StatusNotFound, fmt.Errorf("there's no run %s: github-local keeps the newest 100 runs", r.PathValue("id")))
		return 0, false
	}
	return id, true
}

func (s *Service) apiGet(w http.ResponseWriter, r *http.Request) {
	id, found := s.runFrom(w, r)
	if !found {
		return
	}
	writeJSON(w, http.StatusOK, s.snapshot(s.Get(id)))
}

func (s *Service) apiCancel(w http.ResponseWriter, r *http.Request) {
	id, found := s.runFrom(w, r)
	if !found {
		return
	}
	run, err := s.Cancel(id)
	switch {
	case errors.Is(err, errFinished):
		apiError(w, http.StatusConflict, fmt.Errorf("run %d has already finished", id))
	case err != nil:
		apiError(w, http.StatusNotFound, err)
	default:
		writeJSON(w, http.StatusAccepted, run)
	}
}

func (s *Service) apiEvents(w http.ResponseWriter, r *http.Request) {
	id, found := s.runFrom(w, r)
	if !found {
		return
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	for {
		events, done, err := s.Events(r.Context(), id, from)
		if err != nil {
			return
		}
		for _, e := range events {
			if enc.Encode(e) != nil {
				return
			}
		}
		from += len(events)
		if flusher != nil {
			flusher.Flush()
		}
		if done {
			return
		}
	}
}
