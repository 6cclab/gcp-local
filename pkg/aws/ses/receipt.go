package ses

import (
	"database/sql"
	"errors"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type receiptSet struct {
	Metadata ReceiptRuleSetMetadata
	Rules    []ReceiptRule
}

func receiptSetByName(d dataStore, name string) (receiptSet, error) {
	var set receiptSet
	err := require(d, "receipt rule set", name, &set, "RuleSetDoesNotExist")
	return set, err
}

func ruleIndex(set receiptSet, name string) int {
	return slices.IndexFunc(set.Rules, func(rule ReceiptRule) bool { return rule.Name == name })
}

func putRule(d dataStore, set receiptSet, rule ReceiptRule, after *string) error {
	at := 0
	if after != nil && *after != "" {
		at = ruleIndex(set, *after) + 1
		if at == 0 {
			return resourceMissing("RuleDoesNotExist", "receipt rule", *after)
		}
	}
	set.Rules = slices.Insert(set.Rules, at, rule)
	return d.put("receipt rule set", set.Metadata.Name, set)
}

func (s *Service) registerReceiptRules() {
	queryOp(s, "CreateReceiptRuleSet", func(d dataStore, in *CreateReceiptRuleSetRequest, _ *CreateReceiptRuleSetResponse) error {
		set := receiptSet{Metadata: ReceiptRuleSetMetadata{in.RuleSetName, protocol.At(s.now())}}
		return create(d, "receipt rule set", in.RuleSetName, set, "AlreadyExists")
	})
	queryOp(s, "CloneReceiptRuleSet", func(d dataStore, in *CloneReceiptRuleSetRequest, _ *CloneReceiptRuleSetResponse) error {
		set, err := receiptSetByName(d, in.OriginalRuleSetName)
		if err != nil {
			return err
		}
		set.Metadata = ReceiptRuleSetMetadata{in.RuleSetName, protocol.At(s.now())}
		return create(d, "receipt rule set", in.RuleSetName, set, "AlreadyExists")
	})
	queryOp(s, "DeleteReceiptRuleSet", func(d dataStore, in *DeleteReceiptRuleSetRequest, _ *DeleteReceiptRuleSetResponse) error {
		var active string
		err := d.get("active receipt rule set", "", &active)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if active == in.RuleSetName {
			return protocol.Errorf(400, "CannotDelete", "Cannot delete the active receipt rule set.")
		}
		return d.delete("receipt rule set", in.RuleSetName)
	})
	queryOp(s, "SetActiveReceiptRuleSet", func(d dataStore, in *SetActiveReceiptRuleSetRequest, _ *SetActiveReceiptRuleSetResponse) error {
		if in.RuleSetName == nil || *in.RuleSetName == "" {
			return d.delete("active receipt rule set", "")
		}
		if _, err := receiptSetByName(d, *in.RuleSetName); err != nil {
			return err
		}
		return d.put("active receipt rule set", "", *in.RuleSetName)
	})
	queryOp(s, "DescribeActiveReceiptRuleSet", func(d dataStore, _ *DescribeActiveReceiptRuleSetRequest, out *DescribeActiveReceiptRuleSetResponse) error {
		var active string
		err := d.get("active receipt rule set", "", &active)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		set, err := receiptSetByName(d, active)
		out.Metadata, out.Rules = set.Metadata, set.Rules
		return err
	})
	queryOp(s, "DescribeReceiptRuleSet", func(d dataStore, in *DescribeReceiptRuleSetRequest, out *DescribeReceiptRuleSetResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		out.Metadata, out.Rules = set.Metadata, set.Rules
		return err
	})
	queryOp(s, "ListReceiptRuleSets", func(d dataStore, in *ListReceiptRuleSetsRequest, out *ListReceiptRuleSetsResponse) error {
		sets, err := list[receiptSet](d, "receipt rule set")
		if err != nil {
			return err
		}
		sets, out.NextToken, err = page(sets, in.NextToken, 100)
		for _, set := range sets {
			out.RuleSets = append(out.RuleSets, set.Metadata)
		}
		return err
	})
	queryOp(s, "CreateReceiptRule", func(d dataStore, in *CreateReceiptRuleRequest, _ *CreateReceiptRuleResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		if err != nil {
			return err
		}
		if ruleIndex(set, in.Rule.Name) >= 0 {
			return resourceExists("AlreadyExists", "receipt rule", in.Rule.Name)
		}
		return putRule(d, set, in.Rule, in.After)
	})
	queryOp(s, "DeleteReceiptRule", func(d dataStore, in *DeleteReceiptRuleRequest, _ *DeleteReceiptRuleResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		if err != nil {
			return err
		}
		if i := ruleIndex(set, in.RuleName); i >= 0 {
			set.Rules = slices.Delete(set.Rules, i, i+1)
		}
		return d.put("receipt rule set", in.RuleSetName, set)
	})
	queryOp(s, "DescribeReceiptRule", func(d dataStore, in *DescribeReceiptRuleRequest, out *DescribeReceiptRuleResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		if err != nil {
			return err
		}
		i := ruleIndex(set, in.RuleName)
		if i < 0 {
			return resourceMissing("RuleDoesNotExist", "receipt rule", in.RuleName)
		}
		out.Rule = set.Rules[i]
		return nil
	})
	queryOp(s, "UpdateReceiptRule", func(d dataStore, in *UpdateReceiptRuleRequest, _ *UpdateReceiptRuleResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		if err != nil {
			return err
		}
		i := ruleIndex(set, in.Rule.Name)
		if i < 0 {
			return resourceMissing("RuleDoesNotExist", "receipt rule", in.Rule.Name)
		}
		set.Rules[i] = in.Rule
		return d.put("receipt rule set", in.RuleSetName, set)
	})
	queryOp(s, "SetReceiptRulePosition", func(d dataStore, in *SetReceiptRulePositionRequest, _ *SetReceiptRulePositionResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		if err != nil {
			return err
		}
		i := ruleIndex(set, in.RuleName)
		if i < 0 {
			return resourceMissing("RuleDoesNotExist", "receipt rule", in.RuleName)
		}
		rule := set.Rules[i]
		set.Rules = slices.Delete(set.Rules, i, i+1)
		return putRule(d, set, rule, in.After)
	})
	queryOp(s, "ReorderReceiptRuleSet", func(d dataStore, in *ReorderReceiptRuleSetRequest, _ *ReorderReceiptRuleSetResponse) error {
		set, err := receiptSetByName(d, in.RuleSetName)
		if err != nil {
			return err
		}
		order := make([]ReceiptRule, 0, len(set.Rules))
		for _, name := range in.RuleNames {
			i := ruleIndex(set, name)
			if i < 0 {
				return resourceMissing("RuleDoesNotExist", "receipt rule", name)
			}
			order = append(order, set.Rules[i])
			set.Rules = slices.Delete(set.Rules, i, i+1)
		}
		set.Rules = append(order, set.Rules...)
		return d.put("receipt rule set", in.RuleSetName, set)
	})
}
