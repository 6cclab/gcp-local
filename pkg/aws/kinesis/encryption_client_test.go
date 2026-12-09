package kinesis_test

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/kinesis"
	"github.com/aws/aws-sdk-go-v2/service/kinesis/types"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type fakeKeys struct {
	mu    sync.Mutex
	state map[string]error
	used  []string
}

func (f *fakeKeys) CheckKey(_ context.Context, _, _, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state[key]
}

func (f *fakeKeys) UseKey(ctx context.Context, account, region, key, action string) error {
	f.mu.Lock()
	f.used = append(f.used, action+" "+key)
	f.mu.Unlock()
	return f.CheckKey(ctx, account, region, key)
}

func (f *fakeKeys) set(key string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state[key] = err
}

func TestStreamEncryptionUsesTheKey(t *testing.T) {
	e := start(t)
	keys := &fakeKeys{state: map[string]error{
		"gone": protocol.Errorf(400, "NotFoundException", "Key 'gone' does not exist"),
	}}
	e.svc.SetKeyService(keys)
	arn := e.create("orders", 1)
	start := func(key string) error {
		_, err := e.c.StartStreamEncryption(e.ctx, &sdk.StartStreamEncryptionInput{StreamARN: aws.String(arn), EncryptionType: types.EncryptionTypeKms, KeyId: aws.String(key)})
		return err
	}

	errorCode(t, start("gone"), "KMSNotFoundException")
	if got := e.summary(arn).EncryptionType; got != types.EncryptionTypeNone {
		t.Fatalf("encryption after a refused start = %s", got)
	}
	check(t, start("alias/aws/kinesis"))
	check(t, start("key-1"))
	if got := e.summary(arn); got.EncryptionType != types.EncryptionTypeKms || aws.ToString(got.KeyId) != "key-1" {
		t.Fatalf("summary = %+v", got)
	}

	// Puts need kms:GenerateDataKey, reads kms:Decrypt, both on the stream's key.
	keys.used = nil
	put := e.put(arn, "k", "payload")
	if put.EncryptionType != types.EncryptionTypeKms {
		t.Errorf("put encryption = %s", put.EncryptionType)
	}
	batch, err := e.c.PutRecords(e.ctx, &sdk.PutRecordsInput{StreamARN: aws.String(arn), Records: []types.PutRecordsRequestEntry{{PartitionKey: aws.String("k"), Data: []byte("two")}}})
	check(t, err)
	if batch.EncryptionType != types.EncryptionTypeKms {
		t.Errorf("batch encryption = %s", batch.EncryptionType)
	}
	it := e.iterator(arn, aws.ToString(put.ShardId), types.ShardIteratorTypeTrimHorizon, nil, nil)
	got := e.read(it, nil)
	if len(got.Records) != 2 || got.Records[0].EncryptionType != types.EncryptionTypeKms {
		t.Fatalf("records = %+v", got.Records)
	}
	want := []string{"kms:GenerateDataKey key-1", "kms:GenerateDataKey key-1", "kms:Decrypt key-1"}
	if len(keys.used) != len(want) {
		t.Fatalf("key uses = %v, want %v", keys.used, want)
	}
	for i := range want {
		if keys.used[i] != want[i] {
			t.Errorf("key use %d = %s, want %s", i, keys.used[i], want[i])
		}
	}

	// A disabled key stops puts and reads.
	keys.set("key-1", protocol.Errorf(400, "DisabledException", "key-1 is disabled."))
	_, err = e.c.PutRecord(e.ctx, &sdk.PutRecordInput{StreamARN: aws.String(arn), PartitionKey: aws.String("k"), Data: []byte("refused")})
	errorCode(t, err, "KMSDisabledException")
	_, err = e.c.PutRecords(e.ctx, &sdk.PutRecordsInput{StreamARN: aws.String(arn), Records: []types.PutRecordsRequestEntry{{PartitionKey: aws.String("k"), Data: []byte("refused")}}})
	errorCode(t, err, "KMSDisabledException")
	_, err = e.c.GetRecords(e.ctx, &sdk.GetRecordsInput{ShardIterator: it})
	errorCode(t, err, "KMSDisabledException")

	// Pending deletion is its own error.
	keys.set("key-1", protocol.Errorf(400, "KMSInvalidStateException", "key-1 is pending deletion."))
	_, err = e.c.PutRecord(e.ctx, &sdk.PutRecordInput{StreamARN: aws.String(arn), PartitionKey: aws.String("k"), Data: []byte("refused")})
	errorCode(t, err, "KMSInvalidStateException")

	// Re-enabled, the stream works again, and nothing was stored while it was refused.
	keys.set("key-1", nil)
	if n := len(e.read(it, nil).Records); n != 2 {
		t.Errorf("read %d records after the key came back, want the 2 put before", n)
	}
	_, err = e.c.StopStreamEncryption(e.ctx, &sdk.StopStreamEncryptionInput{StreamARN: aws.String(arn), EncryptionType: types.EncryptionTypeKms, KeyId: aws.String("key-1")})
	check(t, err)
	keys.set("key-1", protocol.Errorf(400, "DisabledException", "key-1 is disabled."))
	if put := e.put(arn, "k", "plain"); put.EncryptionType != types.EncryptionTypeNone {
		t.Errorf("put after stopping encryption = %s", put.EncryptionType)
	}
}
