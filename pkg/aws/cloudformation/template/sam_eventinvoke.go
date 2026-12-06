package template

import "strings"

// destinationTypes maps an EventInvokeConfig destination type to the action
// SAM allows the function's role to call on it.
var destinationTypes = map[string]struct{ action, label string }{
	"SQS":         {"sqs:SendMessage", "SQS"},
	"SNS":         {"sns:publish", "SNS"},
	"Lambda":      {"lambda:InvokeFunction", "Lambda"},
	"EventBridge": {"events:PutEvents", "EventBridge"},
}

// eventInvokeConfig expands a function's EventInvokeConfig into an
// AWS::Lambda::EventInvokeConfig, as SAM does: for a function with
// AutoPublishAlias it configures the alias, and otherwise $LATEST. A
// destination of type SQS or SNS without a Destination gets a queue or topic.
// The generated role may call each destination.
func (s *sam) eventInvokeConfig(f *fnContext, props Object, aliasName, aliasID string) error {
	value, ok := props["EventInvokeConfig"]
	if !ok {
		return nil
	}
	config := obj(value)
	if config == nil {
		return samError(f.id, "EventInvokeConfig must be an object.")
	}
	if err := checkProperties(f.id, "EventInvokeConfig", config, "MaximumEventAgeInSeconds", "MaximumRetryAttempts", "DestinationConfig"); err != nil {
		return err
	}
	qualifier := "$LATEST"
	if aliasName != "" {
		qualifier = aliasName
	}
	out := Object{"FunctionName": ref(f.id), "Qualifier": qualifier}
	for _, key := range []string{"MaximumEventAgeInSeconds", "MaximumRetryAttempts"} {
		if v, ok := config[key]; ok {
			out[key] = v
		}
	}
	destinations := Object{}
	if v, ok := config["DestinationConfig"]; ok {
		destinationConfig := obj(v)
		if destinationConfig == nil {
			return samError(f.id, "EventInvokeConfig DestinationConfig must be an object.")
		}
		for _, when := range []string{"OnSuccess", "OnFailure"} {
			entry := obj(destinationConfig[when])
			if entry == nil {
				continue
			}
			destination, err := s.invokeDestination(f, when, entry)
			if err != nil {
				return err
			}
			destinations[when] = Object{"Destination": destination}
		}
		if len(destinations) > 0 {
			out["DestinationConfig"] = destinations
		}
	}
	var attrs []Object
	if aliasID != "" {
		attrs = append(attrs, Object{"DependsOn": []any{aliasID}})
	}
	return s.add(f.id+"EventInvokeConfig", "AWS::Lambda::EventInvokeConfig", out, append([]Object{f.attrs}, attrs...)...)
}

func (s *sam) invokeDestination(f *fnContext, when string, entry Object) (any, error) {
	kind := String(entry["Type"])
	allowed, known := destinationTypes[kind]
	if !known {
		return nil, samError(f.id, "EventInvokeConfig %s Type must be one of SQS, SNS, Lambda or EventBridge.", when)
	}
	destination := entry["Destination"]
	if destination == nil {
		id := f.id + "EventInvokeConfig" + when + map[string]string{"SQS": "Queue", "SNS": "Topic"}[kind]
		switch kind {
		case "SQS":
			if err := s.add(id, "AWS::SQS::Queue", Object{}, f.attrs); err != nil {
				return nil, err
			}
			obj(s.out[id])["Properties"] = Object{}
			destination = attr(id, "Arn")
		case "SNS":
			if err := s.add(id, "AWS::SNS::Topic", Object{}, f.attrs); err != nil {
				return nil, err
			}
			obj(s.out[id])["Properties"] = Object{}
			destination = ref(id)
		default:
			return nil, samError(f.id, "EventInvokeConfig %s needs a Destination when Type is not SQS or SNS.", when)
		}
	}
	f.invokePolicies = append(f.invokePolicies, Object{
		"PolicyName": f.id + "EventInvokeConfig" + when + allowed.label + "Policy",
		"PolicyDocument": Object{"Statement": []any{Object{
			"Action": allowed.action, "Effect": "Allow", "Resource": destination,
		}}},
	})
	return destination, nil
}

// application expands AWS::Serverless::Application into a nested stack. Its
// Location is the S3 URL of a template; the Serverless Application
// Repository isn't emulated.
func (s *sam) application(id string, r Object) error {
	props := obj(r["Properties"])
	if err := checkProperties(id, "AWS::Serverless::Application", props, "Location", "NotificationARNs", "Parameters", "Tags", "TimeoutInMinutes"); err != nil {
		return err
	}
	var location any
	switch v := props["Location"].(type) {
	case string:
		location = v
		if rest, ok := strings.CutPrefix(v, "s3://"); ok {
			// CloudFormation reads templates over HTTPS; local S3 answers this URL.
			location = "https://s3.amazonaws.com/" + rest
		}
	case map[string]any:
		if v["ApplicationId"] != nil || v["SemanticVersion"] != nil {
			return samError(id, "Location with an ApplicationId and SemanticVersion reads from the Serverless Application Repository, which aws-local doesn't emulate. Use the S3 URL of the template as Location.")
		}
		if isIntrinsic(v) {
			location = v
		}
	}
	if location == nil {
		return samError(id, "Property 'Location' is required and must be the S3 URL of a template.")
	}
	stack := Object{"TemplateURL": location}
	for _, key := range []string{"NotificationARNs", "Parameters", "TimeoutInMinutes"} {
		if v, ok := props[key]; ok {
			stack[key] = v
		}
	}
	// SAM puts its own tag first, then the template's.
	stack["Tags"] = append([]any{createdBySAM}, tagList(props["Tags"])...)
	return s.add(id, "AWS::CloudFormation::Stack", stack, attributes(r, mainAttributes...))
}
