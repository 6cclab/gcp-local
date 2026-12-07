package actions

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// RunnerHandler answers the runner's calls. Each runner authenticates with
// the token in its JIT config, and each job's calls with the job's access
// token; both name the one job they're for.
func (s *Service) RunnerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+brokerPath+"session", s.createSession)
	mux.HandleFunc("DELETE "+brokerPath+"session", ok)
	mux.HandleFunc("GET "+brokerPath+"message", s.message)
	mux.HandleFunc("POST "+brokerPath+"acknowledge", ok)
	mux.HandleFunc("POST "+runServicePath+"acquirejob", s.acquireJob)
	mux.HandleFunc("POST "+runServicePath+"renewjob", s.renewJob)
	mux.HandleFunc("POST "+runServicePath+"completejob", s.completeJob)
	mux.HandleFunc("POST "+resultsPath+"twirp/github.actions.results.api.v1.WorkflowStepUpdateService/WorkflowStepsUpdate", s.stepsUpdate)
	mux.HandleFunc("POST "+resultsPath+"twirp/results.services.receiver.Receiver/{method}", s.receiver)
	mux.HandleFunc("PUT "+blobPath+"{kind}/{job}/{step}", s.putBlob)
	mux.HandleFunc("GET "+feedPath, s.feed)
	mux.HandleFunc("POST /actions/build/{plan}/jobs/{job}/runnerresolve/actions", s.launch)
	mux.HandleFunc("GET "+actionsPath+"{owner}/{repo}/{file}", s.actionTarball)
	mux.HandleFunc("GET /{owner}/{repo}/info/refs", s.gitRepo)
	mux.HandleFunc("POST /{owner}/{repo}/git-upload-pack", s.gitRepo)
	return mux
}

func ok(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

// bearer finds the job a request's bearer token belongs to.
func (s *Service) bearer(r *http.Request, tokens map[string]*Job) *Job {
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return tokens[token]
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// createSession answers the broker's session call. The runner reads only
// sessionId, which has to be a non-empty GUID
// (Runner.Listener/BrokerMessageListener.cs).
func (s *Service) createSession(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byRunnerToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": newGUID(), "ownerName": "github-local", "brokerSession": true, "useFipsEncryption": false,
		"agent": map[string]any{"id": j.requestID, "name": j.Runner},
	})
}

// message is the broker's long poll. A runner gets its one job, once; until
// then, and afterwards, the poll waits and answers 202 with no body, which
// the runner reads as "no message".
func (s *Service) message(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byRunnerToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	timer := time.NewTimer(s.pollWait)
	defer timer.Stop()
	for {
		s.mu.Lock()
		if !j.assigned && j.Status == StatusQueued {
			j.assigned = true
			body, _ := json.Marshal(map[string]any{
				"id": newGUID(), "runner_request_id": j.guid, "should_acknowledge": false,
				"run_service_url": s.baseURL + runServicePath, "billing_owner_id": "",
			})
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"messageId": j.requestID, "messageType": RunnerJobRequest, "body": string(body)})
			return
		}
		if msg, ok := s.cancelMessage(j); ok {
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, msg)
			return
		}
		wait := s.changed
		s.mu.Unlock()
		select {
		case <-wait:
		case <-timer.C:
			w.WriteHeader(http.StatusAccepted)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// acquireJob answers with the job message.
func (s *Service) acquireJob(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byRunnerToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	s.mu.Lock()
	if j.Status == StatusCompleted {
		// Cancelled before its runner got to it: the runner skips a job
		// the run service doesn't have (404).
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"source": "actions-run-service", "statusCode": 404, "errorMessage": "the job was cancelled"})
		return
	}
	needs, _ := s.needs(j.run, j)
	spec := JobSpec{
		Run: j.run.info, Job: j.spec, Needs: needs, PlanID: j.run.planID, JobID: j.guid, Timeline: j.timeline,
		RequestID: j.requestID, StepIDs: j.stepIDs, BaseURL: s.baseURL, AccessToken: j.jobToken,
		GitHubToken: j.githubToken, LockedUntil: s.now().Add(10 * time.Minute),
		DisplayName: j.Name, Matrix: j.Matrix, Strategy: j.strategy,
	}
	msg, err := Message(spec)
	if err != nil {
		s.event(j.run, Event{Type: "line", Job: j.ID, Text: err.Error()})
		s.finishJob(j, ConclusionFailure)
		s.schedule(j.run)
		s.notify()
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"source": "actions-run-service", "statusCode": 404, "errorMessage": err.Error()})
		return
	}
	now := s.now().UTC()
	j.Status, j.StartedAt = StatusInProgress, &now
	j.run.Status = StatusInProgress
	s.event(j.run, Event{Type: "job", Job: j.ID, Status: StatusInProgress})
	s.notify()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, msg)
}

func (s *Service) renewJob(w http.ResponseWriter, r *http.Request) {
	if s.bearer(r, s.byJobToken) == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lockedUntil": s.now().Add(10 * time.Minute).UTC().Format(time.RFC3339)})
}

// completeJob takes the job's result: the only place the runner reports
// it (Runner.Worker/JobRunner.cs). The listener may send a second one when
// the worker crashed; the first one counts.
func (s *Service) completeJob(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byJobToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	var req struct {
		Conclusion string `json:"conclusion"`
		Outputs    map[string]struct {
			Value string `json:"value"`
		} `json:"outputs"`
		StepResults []struct {
			ExternalID string `json:"external_id"`
			Number     int    `json:"number"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"stepResults"`
		Annotations []struct {
			Message string `json:"message"`
		} `json:"annotations"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.Status == StatusCompleted {
		w.WriteHeader(http.StatusOK)
		return
	}
	for _, sr := range req.StepResults {
		st := j.step(sr.ExternalID)
		st.Number, st.Name, st.Status, st.Conclusion = sr.Number, sr.Name, StatusCompleted, taskResult(sr.Conclusion)
	}
	if len(req.Outputs) > 0 {
		j.Outputs = map[string]string{}
		for k, v := range req.Outputs {
			j.Outputs[k] = v.Value
		}
	}
	for _, a := range req.Annotations {
		if a.Message != "" {
			s.event(j.run, Event{Type: "line", Job: j.ID, Text: a.Message})
		}
	}
	s.finishJob(j, taskResult(req.Conclusion))
	s.schedule(j.run)
	s.notify()
	w.WriteHeader(http.StatusOK)
}

// taskResult maps the runner's TaskResult to GitHub's conclusion.
func taskResult(r string) string {
	switch strings.ToLower(r) {
	case "succeeded", "succeededwithissues":
		return ConclusionSuccess
	case "canceled", "cancelled":
		return ConclusionCancelled
	case "skipped":
		return ConclusionSkipped
	}
	return ConclusionFailure
}

// step returns the job's step with this Results ID, adding it if it's new.
// s.mu is held.
func (j *Job) step(id string) *Step {
	for _, st := range j.Steps {
		if st.ID == id {
			return st
		}
	}
	st := &Step{ID: id, Status: StatusQueued}
	j.Steps = append(j.Steps, st)
	return st
}

// Results step status codes (actions/runner Runner.Common Contracts.cs).
var (
	resultsStatus     = map[int]string{3: StatusInProgress, 5: StatusQueued, 6: StatusCompleted}
	resultsConclusion = map[int]string{2: ConclusionSuccess, 3: ConclusionFailure, 4: ConclusionCancelled, 7: ConclusionSkipped}
)

// stepsUpdate takes the steps' status as they change. The runner treats
// any answer but {"ok": true} as a failure.
func (s *Service) stepsUpdate(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byJobToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	var req struct {
		Steps []struct {
			ExternalID string `json:"external_id"`
			Number     int    `json:"number"`
			Name       string `json:"name"`
			Status     int    `json:"status"`
			Conclusion int    `json:"conclusion"`
		} `json:"steps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	for _, u := range req.Steps {
		st := j.step(u.ExternalID)
		status := resultsStatus[u.Status]
		if status == "" {
			status = st.Status
		}
		changed := status != st.Status
		st.Number, st.Name, st.Status = u.Number, u.Name, status
		if c := resultsConclusion[u.Conclusion]; c != "" {
			st.Conclusion = c
		}
		if changed && status != StatusQueued {
			s.event(j.run, Event{Type: "step", Job: j.ID, Step: st.Name, StepID: st.ID, Status: st.Status, Conclusion: st.Conclusion})
		}
	}
	s.notify()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// receiver answers the Results receiver's twirp calls: signed URLs for the
// log blobs (which github-local serves itself) and metadata it only
// acknowledges.
func (s *Service) receiver(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byJobToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	var req struct {
		StepBackendID string `json:"step_backend_id"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	blob := func(kind, step string) {
		if step == "" {
			step = "-"
		}
		// The runner appends &comp=appendblock to this URL, so it already
		// has a query (Runner.Common ResultsHttpClient.cs).
		writeJSON(w, http.StatusOK, map[string]any{
			"logs_url":          s.baseURL + blobPath + kind + "/" + j.guid + "/" + step + "?sig=local",
			"blob_storage_type": "BLOB_STORAGE_TYPE_UNSPECIFIED",
		})
	}
	switch r.PathValue("method") {
	case "GetStepLogsSignedBlobURL":
		blob("step", req.StepBackendID)
	case "GetJobLogsSignedBlobURL":
		blob("job", "")
	case "GetStepSummarySignedBlobURL":
		blob("summary", req.StepBackendID)
	case "GetJobDiagLogsSignedBlobURL":
		blob("diag", "")
	default: // Create*Metadata
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// putBlob stores a log the runner uploads: the whole log in one PUT, or an
// empty PUT that creates it followed by appended blocks.
func (s *Service) putBlob(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j := s.jobs[r.PathValue("job")]
	s.mu.Unlock()
	if j == nil {
		http.NotFound(w, r)
		return
	}
	body, err := readAll(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	appending := r.URL.Query().Get("comp") == "appendblock"
	s.mu.Lock()
	defer s.mu.Unlock()
	var dst *[]byte
	switch r.PathValue("kind") {
	case "step":
		dst = &j.step(r.PathValue("step")).log
	case "job":
		dst = &j.jobLog
	default:
		w.WriteHeader(http.StatusCreated) // summaries and diagnostics aren't kept yet
		return
	}
	if appending {
		*dst = append(*dst, body...)
	} else {
		*dst = body
	}
	w.WriteHeader(http.StatusCreated)
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// feed takes the live log lines the runner streams while a job runs: one
// JSON message per batch, {count, value: [lines], stepId, startLine}.
func (s *Service) feed(w http.ResponseWriter, r *http.Request) {
	j := s.bearer(r, s.byJobToken)
	if j == nil {
		http.Error(w, errNoJob.Error(), http.StatusForbidden)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var batch struct {
			Value  []string `json:"value"`
			StepID string   `json:"stepId"`
		}
		if json.Unmarshal(data, &batch) != nil {
			continue
		}
		s.mu.Lock()
		step := j.step(batch.StepID).Name
		for _, line := range batch.Value {
			s.event(j.run, Event{Type: "line", Job: j.ID, Step: step, StepID: batch.StepID, Text: line})
		}
		s.notify()
		s.mu.Unlock()
	}
}
