package stack_test

import (
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/stack/authorization"
)

func TestIAMOperationCoverage(t *testing.T) {
	stack, _, _ := open(t)
	for service, table := range stack.Tables {
		for _, operation := range table.Names() {
			if _, ok := authorization.Action(service, operation); !ok {
				t.Errorf("%s.%s has no IAM action", service, operation)
			}
		}
	}
}
