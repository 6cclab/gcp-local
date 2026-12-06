package billing

import (
	"encoding/json"

	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// The public budget proto has no SKU filter. Preserve the local REST field
// in the stored filter's protobuf unknown fields.
const skuFilterField = 50000

func skuFilter(f *pb.Filter) ([]string, bool) {
	if f == nil {
		return nil, false
	}
	raw := f.ProtoReflect().GetUnknown()
	for len(raw) != 0 {
		num, typ, n := protowire.ConsumeField(raw)
		if n < 0 {
			break
		}
		if num == skuFilterField && typ == protowire.BytesType {
			_, _, tag := protowire.ConsumeTag(raw)
			data, _ := protowire.ConsumeBytes(raw[tag:n])
			var skus []string
			if json.Unmarshal(data, &skus) == nil {
				return skus, true
			}
		}
		raw = raw[n:]
	}
	return nil, false
}

func setSKUFilter(f *pb.Filter, skus []string, present bool) {
	m := f.ProtoReflect()
	raw := m.GetUnknown()
	var kept []byte
	for len(raw) != 0 {
		num, _, n := protowire.ConsumeField(raw)
		if n < 0 {
			break
		}
		if num != skuFilterField {
			kept = append(kept, raw[:n]...)
		}
		raw = raw[n:]
	}
	if present {
		data, _ := json.Marshal(skus)
		kept = protowire.AppendTag(kept, skuFilterField, protowire.BytesType)
		kept = protowire.AppendBytes(kept, data)
	}
	m.SetUnknown(kept)
}

func budgetSKUs(b *pb.Budget) []string {
	skus, _ := skuFilter(b.GetBudgetFilter())
	return skus
}

func decodeBillingJSON(data []byte, target proto.Message) error {
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, target); err != nil {
		return err
	}
	b, ok := target.(*pb.Budget)
	if !ok || b.GetBudgetFilter() == nil {
		return nil
	}
	type filter struct {
		SKUs json.RawMessage `json:"skus"`
	}
	var fields struct {
		Filter      filter `json:"budgetFilter"`
		ProtoFilter filter `json:"budget_filter"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields.Filter.SKUs == nil {
		fields.Filter = fields.ProtoFilter
	}
	if fields.Filter.SKUs != nil {
		var skus []string
		if err := json.Unmarshal(fields.Filter.SKUs, &skus); err != nil {
			return err
		}
		setSKUFilter(b.BudgetFilter, skus, true)
	}
	return nil
}

func encodeBillingJSON(data []byte, out proto.Message) ([]byte, error) {
	switch b := out.(type) {
	case *pb.Budget:
		skus, ok := skuFilter(b.GetBudgetFilter())
		if !ok {
			return data, nil
		}
		var resource map[string]json.RawMessage
		var filter map[string]json.RawMessage
		if err := json.Unmarshal(data, &resource); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(resource["budgetFilter"], &filter); err != nil {
			return nil, err
		}
		filter["skus"], _ = json.Marshal(skus)
		resource["budgetFilter"], _ = json.Marshal(filter)
		return json.Marshal(resource)
	case *pb.ListBudgetsResponse:
		var resource map[string]json.RawMessage
		var budgets []json.RawMessage
		if len(b.Budgets) == 0 {
			return data, nil
		}
		if err := json.Unmarshal(data, &resource); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(resource["budgets"], &budgets); err != nil {
			return nil, err
		}
		for i, budget := range b.Budgets {
			encoded, err := encodeBillingJSON(budgets[i], budget)
			if err != nil {
				return nil, err
			}
			budgets[i] = encoded
		}
		resource["budgets"], _ = json.Marshal(budgets)
		return json.Marshal(resource)
	}
	return data, nil
}
