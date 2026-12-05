package bigquery

import (
	"net/http"
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"gcp-local/pkg/gcp/iampolicy"
)

// The emulator has no IAM, so gcp-local keeps table and routine policies,
// for Terraform's google_bigquery_table_iam_* resources and the client
// libraries' Policy calls. They aren't enforced. Dataset IAM needs nothing
// here: it is the dataset's access list.

// iam answers getIamPolicy, setIamPolicy and testIamPermissions, once the
// emulator says the table or routine exists.
func (h *handler) iam() (*reply, error) {
	kind := strings.Split(h.rt.resource, "/")[4] // projects/P/datasets/D/{tables,routines}/N
	got, err := h.s.forward(h.r.Context(), h.em, http.MethodGet, "/bigquery/v2/projects/"+h.rt.project+"/datasets/"+h.rt.dataset+"/"+kind+"/"+h.rt.table, "", "", nil)
	if err != nil || got.status != http.StatusOK {
		return got, err
	}
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return nil, err
	}
	var out proto.Message
	switch h.rt.verb {
	case "getIamPolicy":
		out, err = iampolicy.Get(db, h.rt.resource, nil)
	case "setIamPolicy":
		var in iampb.SetIamPolicyRequest
		if err := unmarshalProto(h.body, &in); err != nil {
			return nil, err
		}
		out, err = iampolicy.Set(db, h.rt.resource, in.GetPolicy(), in.GetUpdateMask(), nil)
	case "testIamPermissions":
		var in iampb.TestIamPermissionsRequest
		if err := unmarshalProto(h.body, &in); err != nil {
			return nil, err
		}
		out = iampolicy.Test(h.r.Context(), h.rt.resource, in.GetPermissions())
	}
	if err != nil {
		return nil, &apiError{http.StatusBadRequest, "invalid", err.Error()}
	}
	b, err := protojson.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &reply{status: http.StatusOK, header: http.Header{"Content-Type": {"application/json; charset=UTF-8"}}, body: b}, nil
}

func unmarshalProto(body []byte, m proto.Message) error {
	if len(body) == 0 {
		return nil
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, m); err != nil {
		return &apiError{http.StatusBadRequest, "invalid", "The request isn't valid: " + err.Error()}
	}
	return nil
}
