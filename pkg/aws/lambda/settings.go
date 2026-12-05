package lambda

import (
	"encoding/json"
	"strconv"
	"strings"
)

func aliasOperation(db store, ref functionRef, op string, in doc) (doc, error) {
	if op == "ListAliases" {
		all, err := db.list("alias", &ref.name)
		if err != nil {
			return nil, err
		}
		if version := in.str("FunctionVersion"); version != "" {
			matches := []doc{}
			for _, a := range all {
				if a.str("FunctionVersion") == version {
					matches = append(matches, a)
				}
			}
			all = matches
		}
		return page(in, "Aliases", all)
	}
	name := in.str("Name")
	if _, err := strconv.Atoi(name); err == nil || !functionName.MatchString(name) {
		return nil, invalid("Invalid alias name: %s", name)
	}
	current, err := db.get("alias", ref.name, name)
	if op == "CreateAlias" {
		if err == nil {
			return nil, conflict("Alias already exists: " + name)
		}
		if !isMissing(err) {
			return nil, err
		}
		current = doc{"Name": name, "Description": ""}
	} else if err != nil {
		return nil, err
	}
	if err := checkRevision(in, current); err != nil {
		return nil, err
	}
	switch op {
	case "GetAlias":
		return current, nil
	case "DeleteAlias":
		return nil, db.remove("alias", ref.name, name)
	}
	current.merge(in, "FunctionName", "Qualifier", "RevisionId")
	// An alias with no weighted versions has no RoutingConfig in AWS's
	// answers, even when the request sent an empty one.
	if len(current.obj("RoutingConfig").obj("AdditionalVersionWeights")) == 0 {
		delete(current, "RoutingConfig")
	}
	version := current.str("FunctionVersion")
	if _, err := strconv.Atoi(version); err != nil {
		return nil, invalid("Alias must refer to a published version.")
	}
	if _, err := db.get("function", ref.name, version); err != nil {
		return nil, err
	}
	ref.qualifier = name
	current["AliasArn"], current["RevisionId"] = ref.arn(), revision()
	return current, db.put("alias", ref.name, name, current)
}

func policyOperation(db store, ref functionRef, op string, in doc) (doc, error) {
	if ref.qualifier == "$LATEST" {
		return nil, invalid("You cannot add policies for $LATEST.")
	}
	policy, err := db.get("policy", ref.name, ref.qualifier)
	if isMissing(err) {
		if op != "AddPermission" {
			return nil, err
		}
		policy = doc{}
	} else if err != nil {
		return nil, err
	}
	if err := checkRevision(in, policy); err != nil {
		return nil, err
	}
	statements := policy.obj("Statements")
	if statements == nil {
		statements = doc{}
	}
	id := in.str("StatementId")
	switch op {
	case "GetPolicy":
		ordered := []any{}
		for _, id := range sortedKeys(statements) {
			ordered = append(ordered, statements[id])
		}
		body, err := json.Marshal(doc{"Version": "2012-10-17", "Id": "default", "Statement": ordered})
		return doc{"Policy": string(body), "RevisionId": policy.str("RevisionId")}, err
	case "RemovePermission":
		if statements[id] == nil {
			return nil, missing("Statement not found: " + id)
		}
		delete(statements, id)
		if len(statements) == 0 {
			return nil, db.remove("policy", ref.name, ref.qualifier)
		}
		policy["RevisionId"] = revision()
		return nil, db.put("policy", ref.name, ref.qualifier, policy)
	}
	if id == "" || in.str("Principal") == "" || in.str("Action") == "" {
		return nil, invalid("StatementId, Principal, and Action are required.")
	}
	if statements[id] != nil {
		return nil, conflict("The statement id (" + id + ") provided already exists.")
	}
	principal := in.str("Principal")
	var p any = principal
	switch {
	case accountID.MatchString(principal):
		p = doc{"AWS": "arn:aws:iam::" + principal + ":root"}
	case strings.HasPrefix(principal, "arn:"):
		p = doc{"AWS": principal}
	case strings.Contains(principal, "."):
		p = doc{"Service": principal}
	}
	statement := doc{"Sid": id, "Effect": "Allow", "Principal": p, "Action": in.str("Action"), "Resource": ref.arn()}
	conditions := doc{}
	if arn := in.str("SourceArn"); arn != "" {
		conditions["ArnLike"] = doc{"AWS:SourceArn": arn}
	}
	equal := doc{}
	for field, key := range map[string]string{"SourceAccount": "AWS:SourceAccount", "PrincipalOrgID": "aws:PrincipalOrgID", "FunctionUrlAuthType": "lambda:FunctionUrlAuthType"} {
		if value := in.str(field); value != "" {
			equal[key] = value
		}
	}
	if len(equal) > 0 {
		conditions["StringEquals"] = equal
	}
	if token := in.str("EventSourceToken"); token != "" {
		conditions["StringEqualsIfExists"] = doc{"lambda:EventSourceToken": token}
	}
	if in["InvokedViaFunctionUrl"] == true {
		conditions["Bool"] = doc{"lambda:InvokedViaFunctionUrl": "true"}
	}
	if len(conditions) > 0 {
		statement["Condition"] = conditions
	}
	statements[id] = statement
	policy["Statements"], policy["RevisionId"] = statements, revision()
	if err := db.put("policy", ref.name, ref.qualifier, policy); err != nil {
		return nil, err
	}
	body, err := json.Marshal(statement)
	return doc{"Statement": string(body)}, err
}

func tagOperation(db store, ref functionRef, op string, in doc) (doc, error) {
	tags, err := db.get("tags", ref.name, "")
	if isMissing(err) {
		tags = doc{}
	} else if err != nil {
		return nil, err
	}
	switch op {
	case "ListTags":
		return doc{"Tags": tags}, nil
	case "TagResource":
		tags.merge(in.obj("Tags"))
	case "UntagResource":
		for _, key := range stringsOf(in["TagKeys"]) {
			delete(tags, key)
		}
	}
	return nil, db.put("tags", ref.name, "", tags)
}

func (s *Service) settings(db store, ref functionRef, op string, in doc) (doc, error) {
	switch op {
	case "GetFunctionConcurrency":
		d, err := db.get("concurrency", ref.name, "")
		if isMissing(err) {
			return doc{}, nil
		}
		return d, err
	case "PutFunctionConcurrency":
		n := in.integer("ReservedConcurrentExecutions")
		if n < 0 || in["ReservedConcurrentExecutions"] == nil {
			return nil, invalid("ReservedConcurrentExecutions must be nonnegative.")
		}
		out := doc{"ReservedConcurrentExecutions": n}
		return out, db.put("concurrency", ref.name, "", out)
	case "DeleteFunctionConcurrency":
		return nil, db.remove("concurrency", ref.name, "")
	}
	if ref.qualifier == "" {
		ref.qualifier = "$LATEST"
	}
	out, err := db.get("invoke-config", ref.name, ref.qualifier)
	if op == "PutFunctionEventInvokeConfig" {
		if err != nil && !isMissing(err) {
			return nil, err
		}
		out = doc{"MaximumRetryAttempts": 2, "MaximumEventAgeInSeconds": 21600}
	} else if err != nil {
		return nil, err
	}
	switch op {
	case "GetFunctionEventInvokeConfig":
		return out, nil
	case "DeleteFunctionEventInvokeConfig":
		return nil, db.remove("invoke-config", ref.name, ref.qualifier)
	}
	out.merge(in, "FunctionName", "Qualifier")
	out["FunctionArn"] = ref.arn()
	out["LastModified"] = float64(s.opts.Now().UnixMilli()) / 1000
	return out, db.put("invoke-config", ref.name, ref.qualifier, out)
}

func stringsOf(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case []any:
		out := []string{}
		for _, item := range list {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

// stringList validates list elements before accepting user configuration.
func stringList(value any) ([]string, bool) {
	switch list := value.(type) {
	case []string:
		return list, true
	case []any:
		out := stringsOf(list)
		return out, len(out) == len(list)
	}
	return nil, false
}
