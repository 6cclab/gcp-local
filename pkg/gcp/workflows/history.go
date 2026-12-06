package workflows

// Execution history is the sequence of steps that ran and their parents.

import (
	"strconv"
	"time"
)

const maxStepEntries = 10_000 // entries kept per execution

// StepEntry is a step that ran (or is running).
type StepEntry struct {
	ID         int64             `json:"id"`
	Routine    string            `json:"routine"`
	Step       string            `json:"step"`
	Type       string            `json:"type"`  // STEP_ASSIGN, STEP_STD_LIB_CALL, ...
	State      string            `json:"state"` // STATE_IN_PROGRESS, STATE_SUCCEEDED, STATE_FAILED, STATE_CANCELLED
	Navigation navigationInfo    `json:"navigation"`
	Updated    time.Time         `json:"updated"`
	Variables  string            `json:"variables,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Created    time.Time         `json:"created"`
	Exception  string            `json:"exception,omitempty"` // the error as JSON
}

func stepType(st *Step) string {
	switch st.kind {
	case "assign":
		return "STEP_ASSIGN"
	case "call":
		return "STEP_CALL"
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
	case "next":
		return "STEP_GOTO"
	}
	return "STEP_TYPE_UNSPECIFIED"
}

type navigationInfo struct {
	Children []string `json:"children,omitempty"`
	Parent   string   `json:"parent,omitempty"`
	Next     string   `json:"next,omitempty"`
	Previous string   `json:"previous,omitempty"`
}

func (m *Machine) beginEntry(f *frame, name, kind string, metadata map[string]string) *StepEntry {
	m.hmu.Lock()
	defer m.hmu.Unlock()
	if len(m.hist) >= maxStepEntries {
		return nil
	}
	now := m.env.Now()
	e := &StepEntry{ID: int64(len(m.hist)) + 1, Routine: f.routine, Step: name, Type: kind, Metadata: metadata,
		State: "STATE_IN_PROGRESS", Created: now, Updated: now}
	if f.entry != nil {
		e.Navigation.Parent = entryID(f.entry.ID)
	}
	m.hist = append(m.hist, e)
	return e
}

func (m *Machine) endEntry(f *frame, e *StepEntry, err error) {
	if e == nil {
		return
	}
	variables := ""
	if m.env.DetailedHistory {
		m.mu.Lock()
		data, err := encodeJSON(f.sc.visible(nil))
		if err == nil {
			variables = string(data)
		}
		m.mu.Unlock()
	}
	m.hmu.Lock()
	defer m.hmu.Unlock()
	e.Variables = variables
	e.Updated = m.env.Now()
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
	linkEntries(out)
	return out
}

func entryID(id int64) string { return strconv.FormatInt(id, 10) }

func linkEntries(entries []StepEntry) {
	byID := make(map[string]*StepEntry, len(entries))
	for i := range entries {
		e := &entries[i]
		e.Navigation.Children = nil
		e.Navigation.Next = ""
		e.Navigation.Previous = ""
		id := entryID(e.ID)
		if i > 0 {
			previous := &entries[i-1]
			e.Navigation.Previous = entryID(previous.ID)
			previous.Navigation.Next = id
		}
		if parent := byID[e.Navigation.Parent]; parent != nil {
			parent.Navigation.Children = append(parent.Navigation.Children, id)
		}
		byID[id] = e
	}
}

func (f *frame) traceEntry(name, kind string, metadata map[string]string, run func() (ctl, error)) (ctl, error) {
	previous := f.entry
	e := f.m.beginEntry(f, name, kind, metadata)
	if e != nil {
		f.entry = e
	}
	c, err := run()
	f.entry = previous
	f.m.endEntry(f, e, err)
	return c, err
}

func generatedStepName(parent, suffix string) string {
	return parent + "." + suffix
}
