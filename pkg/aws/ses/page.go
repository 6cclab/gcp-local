package ses

import (
	"strconv"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func page[T any](items []T, token string, limit int) ([]T, string, error) {
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", protocol.Invalid("Invalid next token.")
		}
		start = n
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	end := min(start+limit, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	if items == nil {
		items = []T{}
	}
	return items[start:end], next, nil
}
