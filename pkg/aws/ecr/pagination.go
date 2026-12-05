package ecr

import (
	"encoding/base64"
	"strconv"
)

func paginate[T any](items []T, in pageInput, defaultLimit, maxLimit int) ([]T, string, error) {
	limit := in.MaxResults
	if limit == 0 {
		limit = defaultLimit
	}
	if limit < 0 || limit > maxLimit {
		return nil, "", invalid("Invalid maxResults value.")
	}
	start := 0
	if in.NextToken != "" {
		data, err := base64.RawURLEncoding.DecodeString(in.NextToken)
		if err != nil {
			return nil, "", invalid("Invalid nextToken.")
		}
		start, err = strconv.Atoi(string(data))
		if err != nil || start < 0 || start > len(items) {
			return nil, "", invalid("Invalid nextToken.")
		}
	}
	end := start + min(limit, len(items)-start)
	next := ""
	if end < len(items) {
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return items[start:end], next, nil
}
