package workflows

// Execution history: one entry per named step that ran, as the Executions
// API lists them under stepEntries.

import (
	"strings"
	"time"
)

const maxStepEntries = 10_000 // entries kept per execution

// StepEntry is a step that ran (or is running).
type StepEntry struct {
	ID        int64     `json:"id"`
	Routine   string    `json:"routine"`
	Step      string    `json:"step"`
	Type      string    `json:"type"`  // STEP_ASSIGN, STEP_STD_LIB_CALL, ...
	State     string    `json:"state"` // STATE_IN_PROGRESS, STATE_SUCCEEDED, STATE_FAILED, STATE_CANCELLED
	Created   time.Time `json:"created"`
	Exception string    `json:"exception,omitempty"` // the error as JSON
}

func (f *frame) stepType(st *Step) string {
	switch st.kind {
	case "assign":
		return "STEP_ASSIGN"
	case "call":
		switch {
		case f.m.prog.Subs[st.Call] != nil:
			return "STEP_SUBWORKFLOW_CALL"
		case strings.HasPrefix(st.Call, "googleapis."):
			return "STEP_CONNECTOR_CALL"
		}
		return "STEP_STD_LIB_CALL"
	case "switch":
		return "STEP_SWITCH"
	case "for":
		return "STEP_FOR"
	case "parallel":
		if st.Parallel != nil && st.Parallel.For != nil {
			return "STEP_PARALLEL_FOR"
		}
		return "STEP_PARALLEL_BRANCH"
	case "try":
		return "STEP_TRY_RETRY_EXCEPT"
	case "return":
		return "STEP_RETURN"
	case "raise":
		return "STEP_RAISE"
	}
	return "STEP_TYPE_UNSPECIFIED"
}

func (m *Machine) beginEntry(f *frame, st *Step) *StepEntry {
	m.hmu.Lock()
	defer m.hmu.Unlock()
	if len(m.hist) >= maxStepEntries {
		return nil
	}
	e := &StepEntry{ID: int64(len(m.hist)) + 1, Routine: f.routine, Step: st.Name, Type: f.stepType(st),
		State: "STATE_IN_PROGRESS", Created: m.env.Now()}
	m.hist = append(m.hist, e)
	return e
}

func (m *Machine) endEntry(e *StepEntry, err error) {
	if e == nil {
		return
	}
	m.hmu.Lock()
	defer m.hmu.Unlock()
	switch we, ok := err.(*wfError); {
	case err == nil:
		e.State = "STATE_SUCCEEDED"
	case ok:
		e.State, e.Exception = "STATE_FAILED", jsonString(we.val)
	default:
		e.State = "STATE_CANCELLED"
	}
}

// History is the step entries so far, in the order the steps began.
func (m *Machine) History() []StepEntry {
	m.hmu.Lock()
	defer m.hmu.Unlock()
	out := make([]StepEntry, len(m.hist))
	for i, e := range m.hist {
		out[i] = *e
	}
	return out
}
