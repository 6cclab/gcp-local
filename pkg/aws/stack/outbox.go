package stack

import (
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// Outboxes returns the enabled services that record outbound messages.
func (s *Stack) Outboxes() []awslocal.Outbox {
	var out []awslocal.Outbox
	for _, name := range Services() {
		if box, ok := s.services[name].(awslocal.Outbox); ok && !slices.Contains(s.cfg.Disabled, name) {
			out = append(out, box)
		}
	}
	return out
}
