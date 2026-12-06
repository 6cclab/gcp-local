package lro

import (
	"crypto/rand"
	"encoding/hex"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// Complete records a finished synchronous operation under its owning resource.
func (st *Store) Complete(owner string, result, metadata proto.Message) (*longrunningpb.Operation, error) {
	var id [16]byte
	rand.Read(id[:])
	op := &longrunningpb.Operation{Name: owner + "/operations/" + hex.EncodeToString(id[:])}
	if metadata != nil {
		var err error
		op.Metadata, err = anypb.New(metadata)
		if err != nil {
			return nil, err
		}
	}
	st.Lock.Lock()
	defer st.Lock.Unlock()
	db, err := st.projectDB(op.Name, 6)
	if err != nil {
		return nil, err
	}
	return op, st.FinishLocked(db, op, result, nil)
}
