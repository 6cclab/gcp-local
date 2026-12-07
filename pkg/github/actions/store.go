package actions

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// savedRun is a finished run as RunsDir keeps it: the run, and its events,
// which hold its log lines.
type savedRun struct {
	Run    *Run    `json:"run"`
	Events []Event `json:"events"`
}

// save writes a finished run to RunsDir, and drops the oldest runs past
// KeepRuns. s.mu is held.
func (s *Service) save(r *Run) {
	if s.runsDir == "" {
		return
	}
	if err := s.write(r); err != nil {
		log.Printf("github-local: couldn't save run %d: %v", r.ID, err)
	}
	s.prune()
}

func (s *Service) write(r *Run) error {
	data, err := json.Marshal(savedRun{Run: r, Events: r.events})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.runsDir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(s.runsDir, fmt.Sprintf(".%d.json.tmp", r.ID))
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.runFile(r.ID))
}

func (s *Service) runFile(id int64) string {
	return filepath.Join(s.runsDir, strconv.FormatInt(id, 10)+".json")
}

// prune forgets the oldest finished runs past KeepRuns, in memory and on
// disk. s.mu is held.
func (s *Service) prune() {
	for len(s.runs) > s.keep {
		i := slices.IndexFunc(s.runs, func(r *Run) bool { return r.Status == StatusCompleted })
		if i < 0 {
			return
		}
		r := s.runs[i]
		s.runs = slices.Delete(s.runs, i, i+1)
		for _, j := range r.Jobs {
			delete(s.jobs, j.guid)
			delete(s.byRunnerToken, j.runnerToken)
			delete(s.byJobToken, j.jobToken)
			delete(s.byGitHubToken, j.githubToken)
		}
		if err := os.Remove(s.runFile(r.ID)); err != nil && !os.IsNotExist(err) {
			log.Printf("github-local: couldn't remove run %d: %v", r.ID, err)
		}
	}
}

// load reads the runs RunsDir keeps. A run that hadn't finished (github-local
// stopped without finishing it) is cancelled.
func (s *Service) load() {
	if s.runsDir == "" {
		return
	}
	entries, err := os.ReadDir(s.runsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("github-local: couldn't read the runs in %s: %v", s.runsDir, err)
		}
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.runsDir, name))
		var saved savedRun
		if err == nil {
			err = json.Unmarshal(data, &saved)
		}
		if err != nil || saved.Run == nil || saved.Run.ID < 1 {
			log.Printf("github-local: skipped %s, which isn't a saved run: %v", name, err)
			continue
		}
		r := saved.Run
		r.events = saved.Events
		for _, j := range r.Jobs {
			j.run = r
		}
		if r.Status != StatusCompleted {
			for _, j := range r.Jobs {
				if j.Status != StatusCompleted {
					s.event(r, Event{Type: "line", Job: j.ID, Text: "github-local stopped before this job finished."})
					s.finishJob(j, ConclusionCancelled)
				}
			}
			r.Status, r.Conclusion, r.Cancelling = StatusCompleted, ConclusionCancelled, false
			s.event(r, Event{Type: "run", Status: r.Status, Conclusion: r.Conclusion})
			if err := s.write(r); err != nil {
				log.Printf("github-local: couldn't save run %d: %v", r.ID, err)
			}
		}
		s.runs = append(s.runs, r)
		s.lastRun = max(s.lastRun, r.ID)
	}
	slices.SortFunc(s.runs, func(a, b *Run) int { return int(a.ID - b.ID) })
	s.prune()
}
