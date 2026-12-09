package dynamodb

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type iteratorResource struct {
	ARN     string
	Expires time.Time
}

func (s *Service) authorizeForwarded(service, operation string, fields map[string]any) error {
	if service != StreamsPrefix || operation != "GetRecords" {
		return nil
	}
	iterator, _ := fields["ShardIterator"].(string)
	s.iteratorMu.Lock()
	resource := s.iterators[iterator]
	if !s.opts.Now().Before(resource.Expires) {
		delete(s.iterators, iterator)
		resource = iteratorResource{}
	}
	s.iteratorMu.Unlock()
	if resource.ARN == "" {
		return protocol.Errorf(400, "ExpiredIteratorException", "The shard iterator has expired.")
	}
	fields["StreamArn"] = resource.ARN
	return nil
}

func (s *Service) recordIterator(service, operation string, request map[string]any, response []byte) {
	if service != StreamsPrefix {
		return
	}
	arn, _ := request["StreamArn"].(string)
	if arn == "" {
		return
	}
	var reply struct{ ShardIterator, NextShardIterator string }
	if err := json.Unmarshal(response, &reply); err != nil {
		return
	}
	iterator := reply.ShardIterator
	if operation == "GetRecords" {
		iterator = reply.NextShardIterator
	}
	if strings.TrimSpace(iterator) == "" {
		return
	}
	s.iteratorMu.Lock()
	defer s.iteratorMu.Unlock()
	now := s.opts.Now()
	if s.iterators == nil {
		s.iterators = make(map[string]iteratorResource)
	}
	if now.After(s.iteratorCleanup) {
		for token, entry := range s.iterators {
			if !now.Before(entry.Expires) {
				delete(s.iterators, token)
			}
		}
		s.iteratorCleanup = now.Add(time.Minute)
	}
	s.iterators[iterator] = iteratorResource{ARN: arn, Expires: now.Add(15 * time.Minute)}
}
