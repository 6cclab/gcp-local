package pubsub

// Backlog is what's waiting in a subscription.
type Backlog struct {
	Messages    int // not yet acknowledged
	Leased      int // of those, out for delivery now
	MaxAttempts int // the most delivery attempts any of them has had
}

// Backlogs returns each of a project's subscriptions' backlogs, by name.
// Subscriptions with nothing waiting are left out.
func (s *Service) Backlogs(project string) (map[string]Backlog, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT subscription, COUNT(*), SUM(lease_id != ''), MAX(attempts)
		FROM pubsub_deliveries WHERE acked_at = 0 GROUP BY subscription`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Backlog{}
	for rows.Next() {
		var name string
		var b Backlog
		if err := rows.Scan(&name, &b.Messages, &b.Leased, &b.MaxAttempts); err != nil {
			return nil, err
		}
		out[name] = b
	}
	return out, rows.Err()
}
