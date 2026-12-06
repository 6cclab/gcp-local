package dns

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
)

// resource describes one kind of stored resource that is plain CRUD: policies,
// response policies and response policy rules.
type resource struct {
	kind      string // docs.kind
	nameField string // the field holding the resource's name
	param     string // its name in URLs and errors: "policy", "responsePolicy", ...
	apiKind   string // its "kind" field; "" for none
	hasID     bool
	listKind  string
	listField string
	// patchField is the field of the answer to PATCH and PUT that holds the resource.
	patchField string
	validate   func(c *call, parent string, d doc) error
	// beforeDelete may refuse to delete the resource.
	beforeDelete func(c *call, parent string, d doc) error
}

var policies = resource{
	kind: "policy", nameField: "name", param: "policy", apiKind: "dns#policy", hasID: true,
	listKind: "dns#policiesListResponse", listField: "policies", patchField: "policy",
	validate: func(c *call, _ string, d doc) error {
		if err := limit("targetNameServersPerPolicy", len(objects(object(d, "alternativeNameServerConfig"), "targetNameServers"))); err != nil {
			return err
		}
		if err := limit("networksPerPolicy", len(objects(d, "networks"))); err != nil {
			return err
		}
		return c.checkNetworks(d, "entity.policy.networks")
	},
	beforeDelete: func(_ *call, _ string, d doc) error {
		if n, _ := d["networks"].([]any); len(n) > 0 {
			return notEmpty("The policy '%s' can't be deleted while it is attached to networks. Remove its networks first.", str(d, "name"))
		}
		return nil
	},
}

var responsePolicies = resource{
	kind: "responsePolicy", nameField: "responsePolicyName", param: "responsePolicy", apiKind: "dns#responsePolicy", hasID: true,
	listKind: "dns#responsePoliciesListResponse", listField: "responsePolicies", patchField: "responsePolicy",
	validate: func(c *call, _ string, d doc) error {
		if err := limit("networksPerResponsePolicy", len(objects(d, "networks"))); err != nil {
			return err
		}
		return c.checkNetworks(d, "entity.responsePolicy.networks")
	},
	beforeDelete: func(c *call, _ string, d doc) error {
		name := str(d, "responsePolicyName")
		for _, k := range []string{"networks", "gkeClusters"} {
			if n, _ := d[k].([]any); len(n) > 0 {
				return notEmpty("The response policy '%s' can't be deleted while it is attached to networks or GKE clusters. Remove them first.", name)
			}
		}
		rules, err := listDocs(c.db, "rule", name)
		if err != nil {
			return err
		}
		if len(rules) > 0 {
			return notEmpty("The response policy '%s' can't be deleted while it has rules.", name)
		}
		return nil
	},
}

var rules = resource{
	kind: "rule", nameField: "ruleName", param: "responsePolicyRule", apiKind: "dns#responsePolicyRule",
	listKind: "dns#responsePolicyRulesListResponse", listField: "responsePolicyRules", patchField: "responsePolicyRule",
	validate: validateRule,
}

var behaviors = []string{"behaviorUnspecified", "bypassResponsePolicy"}

func validateRule(c *call, parent string, d doc) error {
	name, ok := normalizeDomain(str(d, "dnsName"))
	if !ok {
		return invalidValue("entity.responsePolicyRule.dnsName", str(d, "dnsName"))
	}
	d["dnsName"] = name
	existing, err := listDocs(c.db, "rule", parent)
	if err != nil {
		return err
	}
	for _, rule := range existing {
		if str(rule, "ruleName") != str(d, "ruleName") && str(rule, "dnsName") == name {
			return alreadyExists("A response policy rule for '%s' already exists.", name)
		}
	}
	local, hasLocal := d["localData"].(map[string]any)
	behavior := str(d, "behavior")
	if hasLocal == (behavior != "" && behavior != "behaviorUnspecified") {
		return badRequest("A response policy rule needs exactly one of localData and behavior.")
	}
	if behavior != "" && !slices.Contains(behaviors, behavior) {
		return invalidValue("entity.responsePolicyRule.behavior", behavior)
	}
	if hasLocal {
		items, _ := local["localDatas"].([]any)
		types := map[string]bool{}
		for i, item := range items {
			raw, err := json.Marshal(item)
			if err != nil {
				return err
			}
			var r RRSet
			if err := json.Unmarshal(raw, &r); err != nil {
				return badRequest("Invalid value for 'entity.responsePolicyRule.localData.localDatas[%d]'.", i)
			}
			if err := normalizeAddition(".", "entity.responsePolicyRule.localData.localDatas["+strconv.Itoa(i)+"]", &r); err != nil {
				return err
			}
			if r.Name != name || types[r.Type] || r.Type == "NS" || r.Type == "SOA" || len(r.RoutingPolicy) != 0 {
				return invalidValue("entity.responsePolicyRule.localData.localDatas["+strconv.Itoa(i)+"]", string(raw))
			}
			types[r.Type] = true
			if raw, err = json.Marshal(r); err != nil {
				return err
			}
			var back doc
			if err := json.Unmarshal(raw, &back); err != nil {
				return err
			}
			items[i] = back
		}
	}
	return nil
}

func (r resource) notFound(name string) error {
	return notFound("The 'parameters.%s' resource named '%s' does not exist.", r.param, name)
}

func (r resource) get(c *call, parent, name string) (doc, error) {
	d, err := getDoc(c.db, r.kind, parent, name)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, r.notFound(name)
	}
	return d, nil
}

func (r resource) list(c *call, parent string) (any, error) {
	items, err := listDocs(c.db, r.kind, parent)
	if err != nil {
		return nil, err
	}
	items, next, err := page(items, c.q, 100)
	if err != nil {
		return nil, err
	}
	return listResponse(r.listKind, r.listField, nonNil(items), next), nil
}

func (r resource) create(c *call, parent string) (int, any, error) {
	field := map[string]string{"policy": "policies", "responsePolicy": "responsePolicies", "rule": "responsePolicyRulesPerResponsePolicy"}[r.kind]
	if err := c.checkCount(field, r.kind, parent); err != nil {
		return 0, nil, err
	}
	d, err := c.params()
	if err != nil {
		return 0, nil, err
	}
	name := str(d, r.nameField)
	if !resourceName.MatchString(name) {
		return 0, nil, invalidValue("entity."+r.param+"."+r.nameField, name)
	}
	if existing, err := getDoc(c.db, r.kind, parent, name); err != nil {
		return 0, nil, err
	} else if existing != nil {
		return 0, nil, alreadyExists("The resource 'entity.%s' named '%s' already exists", r.param, name)
	}
	if r.validate != nil {
		if err := r.validate(c, parent, d); err != nil {
			return 0, nil, err
		}
	}
	if r.apiKind != "" {
		d["kind"] = r.apiKind
	}
	if r.hasID {
		d["id"] = strconv.FormatInt(c.s.nextID(), 10)
	}
	if err := putDoc(c.db, r.kind, parent, name, d); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, d, nil
}

// change updates a resource from PATCH (merge: true) or PUT; the answer wraps it.
func (r resource) change(c *call, parent, name string, merge bool) (int, any, error) {
	old, err := r.get(c, parent, name)
	if err != nil {
		return 0, nil, err
	}
	body, err := c.params()
	if err != nil {
		return 0, nil, err
	}
	immutable := []string{"kind", "id", r.nameField}
	var next doc
	if merge {
		next = mergePatch(old, body, immutable...)
	} else {
		next = doc{}
		for _, k := range immutable {
			if v, ok := old[k]; ok {
				next[k] = v
			}
		}
		for k, v := range body {
			if !slices.Contains(immutable, k) && v != nil {
				next[k] = v
			}
		}
	}
	if r.validate != nil {
		if err := r.validate(c, parent, next); err != nil {
			return 0, nil, err
		}
	}
	if err := putDoc(c.db, r.kind, parent, name, next); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, doc{r.patchField: next}, nil
}

func (r resource) delete(c *call, parent, name string) error {
	d, err := r.get(c, parent, name)
	if err != nil {
		return err
	}
	if r.beforeDelete != nil {
		if err := r.beforeDelete(c, parent, d); err != nil {
			return err
		}
	}
	return deleteDoc(c.db, r.kind, parent, name)
}

// ---- Policies ----

func (c *call) listPolicies() (any, error)              { return policies.list(c, "") }
func (c *call) createPolicy() (int, any, error)         { return policies.create(c, "") }
func (c *call) patchPolicy(n string) (int, any, error)  { return policies.change(c, "", n, true) }
func (c *call) updatePolicy(n string) (int, any, error) { return policies.change(c, "", n, false) }
func (c *call) deletePolicy(n string) error             { return policies.delete(c, "", n) }
func (c *call) getPolicy(n string) (any, error)         { return policies.get(c, "", n) }

// ---- Response policies ----

func (c *call) listResponsePolicies() (any, error)      { return responsePolicies.list(c, "") }
func (c *call) createResponsePolicy() (int, any, error) { return responsePolicies.create(c, "") }
func (c *call) patchResponsePolicy(n string) (int, any, error) {
	return responsePolicies.change(c, "", n, true)
}
func (c *call) updateResponsePolicy(n string) (int, any, error) {
	return responsePolicies.change(c, "", n, false)
}
func (c *call) deleteResponsePolicy(n string) error     { return responsePolicies.delete(c, "", n) }
func (c *call) getResponsePolicy(n string) (any, error) { return responsePolicies.get(c, "", n) }

// ---- Response policy rules ----

// ruleParent checks that a rule's response policy exists.
func (c *call) ruleParent(policy string) error {
	_, err := responsePolicies.get(c, "", policy)
	return err
}

func (c *call) listRules(policy string) (any, error) {
	if err := c.ruleParent(policy); err != nil {
		return nil, err
	}
	return rules.list(c, policy)
}

func (c *call) createRule(policy string) (int, any, error) {
	if err := c.ruleParent(policy); err != nil {
		return 0, nil, err
	}
	return rules.create(c, policy)
}

func (c *call) getRule(policy, name string) (any, error) {
	if err := c.ruleParent(policy); err != nil {
		return nil, err
	}
	return rules.get(c, policy, name)
}

func (c *call) patchRule(policy, name string, merge bool) (int, any, error) {
	if err := c.ruleParent(policy); err != nil {
		return 0, nil, err
	}
	return rules.change(c, policy, name, merge)
}

func (c *call) deleteRule(policy, name string) error {
	if err := c.ruleParent(policy); err != nil {
		return err
	}
	return rules.delete(c, policy, name)
}
