package ssm

import (
	"context"
	"errors"
	"log"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type scopeKey struct{ account, region string }

func (s *Service) restore() error {
	accounts, err := awslocal.ListAccounts(s.stateDir)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		scopes, err := s.storedScopes(account)
		if err != nil {
			return err
		}
		for _, sc := range scopes {
			ctx := protocol.WithCaller(context.Background(), protocol.Caller{Account: sc.account, Region: sc.region})
			if err := s.restoreScope(ctx, sc); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) storedScopes(account string) ([]scopeKey, error) {
	db, err := s.dbs.For(account)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT DISTINCT region FROM ssm_resources WHERE kind IN ('association','automation','command','session')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []scopeKey
	for rows.Next() {
		var region string
		if err := rows.Scan(&region); err != nil {
			return nil, err
		}
		result = append(result, scopeKey{account, region})
	}
	return result, rows.Err()
}

func (s *Service) restoreScope(ctx context.Context, sc scopeKey) error {
	cmds, err := listResources[commandRecord](s, ctx, commands)
	if err != nil {
		return err
	}
	for _, r := range cmds {
		if terminalCommand(r.Status) {
			continue
		}
		for i := range r.Invocations {
			inv := &r.Invocations[i]
			if !terminalCommand(inv.Status) {
				inv.Status = "Cancelled"
				r.CompletedCount++
			}
			for j := range inv.Plugins {
				p := &inv.Plugins[j]
				if !terminalCommand(p.Status) {
					finishPlugin(p, "Cancelled", "Cancelled", -1, s.now())
				}
			}
		}
		r.Status, r.StatusDetails = "Cancelled", "Cancelled"
		if err := s.save(ctx, commands, r.CommandId, r); err != nil {
			return err
		}
	}
	records, err := listResources[automationRecord](s, ctx, automations)
	if err != nil {
		return err
	}
	for _, r := range records {
		if terminalAutomation(r.AutomationExecutionStatus) {
			continue
		}
		if !r.Deadline.IsZero() && r.Wake.IsZero() && r.CommandID == "" && r.AutomationExecutionStatus != "Waiting" {
			s.endAutomationStep(&r, "Failed", "", errors.New("aws-local restarted during an Automation step"), nil, nil)
		}
		job := &automationJob{record: r}
		s.automation[r.AutomationExecutionId] = job
		s.storeAutomation(job)
	}
	sessionRecords, err := listResources[Session](s, ctx, sessions)
	if err != nil {
		return err
	}
	for _, r := range sessionRecords {
		if r.Status == "Terminated" {
			continue
		}
		r.Status, r.EndDate = "Terminated", stamp(s.now())
		if err := s.save(ctx, sessions, r.SessionId, r); err != nil {
			return err
		}
	}
	s.associationScopes[sc] = true
	return nil
}

func (s *Service) tickSystemsManager(ctx context.Context) {
	for _, job := range s.automation {
		s.advanceAutomation(job)
	}
	for sc := range s.associationScopes {
		s.advanceAssociations(protocol.WithCaller(ctx, protocol.Caller{Account: sc.account, Region: sc.region}))
	}
	for _, l := range s.sessions {
		l.mu.Lock()
		expired := l.client == "" && l.socket == nil && !s.now().Before(l.validUntil)
		l.mu.Unlock()
		if expired {
			s.setSessionStatus(l, "Terminated")
			s.endLiveSession(l, "")
		}
	}
}

func (s *Service) closeAutomation() {
	for _, job := range s.automation {
		if job.cancel != nil {
			job.cancel()
		}
	}
}

func (s *Service) closeCommands() {
	for id, job := range s.jobs {
		for i := range job.record.Invocations {
			inv := &job.record.Invocations[i]
			if terminalCommand(inv.Status) {
				continue
			}
			inv.Status = "Cancelled"
			for j := range inv.Plugins {
				p := &inv.Plugins[j]
				if !terminalCommand(p.Status) {
					finishPlugin(p, "Cancelled", "Cancelled", -1, s.now())
				}
			}
		}
		for _, p := range job.active {
			p.cancel()
		}
		s.countCommand(job)
		job.record.Status, job.record.StatusDetails = "Cancelled", "Cancelled"
		if err := s.save(job.ctx, commands, id, job.record); err != nil {
			log.Printf("SSM close command %s: %v", id, err)
		}
	}
}
