package gcplocal

import (
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Page returns a page of an already ordered result.
func Page[T any](size int32, pageToken string, items []T) ([]T, string, error) {
	start := 0
	if pageToken != "" {
		var err error
		start, err = strconv.Atoi(pageToken)
		if err != nil || start < 0 || start > len(items) {
			return nil, "", status.Error(codes.InvalidArgument, "Invalid page token.")
		}
	}
	if size < 0 {
		return nil, "", status.Error(codes.InvalidArgument, "Invalid page size.")
	}
	end := len(items)
	token := ""
	if size > 0 && int(size) < end-start {
		end = start + int(size)
		token = strconv.Itoa(end)
	}
	return items[start:end], token, nil
}
