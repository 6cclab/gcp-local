package ses

import (
	"encoding/json"
	"strings"
)

type configuration struct {
	Name         string
	Options      document
	Tags         []resourceTag
	Destinations []eventDestination
}

type eventDestination struct {
	Name    string
	Options document
}

func (d eventDestination) matches(kind string) bool {
	events, _ := d.Options["MatchingEventTypes"].([]any)
	for _, event := range events {
		if value, ok := event.(string); ok && strings.EqualFold(value, kind) {
			return true
		}
	}
	return false
}

func getConfiguration(d dataStore, name, code string) (configuration, error) {
	var c configuration
	err := require(d, "configuration set", name, &c, code)
	return c, err
}

func changeDestination(d dataStore, op, set, name string, options document, missingSet, missingDestination, duplicate string) error {
	c, err := getConfiguration(d, set, missingSet)
	if err != nil {
		return err
	}
	for i, dest := range c.Destinations {
		if dest.Name != name {
			continue
		}
		switch op {
		case "create":
			return resourceExists(duplicate, "event destination", name)
		case "update":
			for key, value := range options {
				dest.Options[key] = value
			}
			c.Destinations[i] = dest
		case "delete":
			c.Destinations = append(c.Destinations[:i], c.Destinations[i+1:]...)
		}
		return d.put("configuration set", set, c)
	}
	if op != "create" {
		return resourceMissing(missingDestination, "event destination", name)
	}
	if name == "" {
		return invalidName("event destination")
	}
	c.Destinations = append(c.Destinations, eventDestination{Name: name, Options: options})
	return d.put("configuration set", set, c)
}

func queryDestination(in EventDestination) document {
	out := document{"Enabled": in.Enabled, "MatchingEventTypes": in.MatchingEventTypes}
	if in.SNSDestination.TopicARN != "" {
		out["SnsDestination"] = document{"TopicArn": in.SNSDestination.TopicARN}
	}
	if in.KinesisFirehoseDestination.DeliveryStreamARN != "" {
		out["KinesisFirehoseDestination"] = document{
			"DeliveryStreamArn": in.KinesisFirehoseDestination.DeliveryStreamARN, "IamRoleArn": in.KinesisFirehoseDestination.IAMRoleARN}
	}
	if len(in.CloudWatchDestination.DimensionConfigurations) > 0 {
		out["CloudWatchDestination"] = in.CloudWatchDestination
	}
	if in.EventBridgeDestination.EventBusArn != "" {
		out["EventBridgeDestination"] = in.EventBridgeDestination
	}
	return out
}

func queryEventDestination(dest eventDestination) (EventDestination, error) {
	var out EventDestination
	raw, err := json.Marshal(dest.Options)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	out.Name = dest.Name
	for i, kind := range out.MatchingEventTypes {
		if strings.EqualFold(kind, "RENDERING_FAILURE") {
			out.MatchingEventTypes[i] = "renderingFailure"
		} else {
			out.MatchingEventTypes[i] = strings.ToLower(kind)
		}
	}
	return out, nil
}

func (s *Service) registerQueryConfigurations() {
	queryOp(s, "CreateConfigurationSet", func(d dataStore, in *CreateConfigurationSetRequest, _ *CreateConfigurationSetResponse) error {
		name := in.ConfigurationSet.Name
		return create(d, "configuration set", name, configuration{Name: name}, "ConfigurationSetAlreadyExists")
	})
	queryOp(s, "DeleteConfigurationSet", func(d dataStore, in *DeleteConfigurationSetRequest, _ *DeleteConfigurationSetResponse) error {
		if _, err := getConfiguration(d, in.ConfigurationSetName, "ConfigurationSetDoesNotExist"); err != nil {
			return err
		}
		return d.delete("configuration set", in.ConfigurationSetName)
	})
	queryOp(s, "ListConfigurationSets", func(d dataStore, in *ListConfigurationSetsRequest, out *ListConfigurationSetsResponse) error {
		sets, err := list[configuration](d, "configuration set")
		if err != nil {
			return err
		}
		sets, out.NextToken, err = page(sets, in.NextToken, in.MaxItems)
		for _, c := range sets {
			out.ConfigurationSets = append(out.ConfigurationSets, ConfigurationSet{Name: c.Name})
		}
		return err
	})
	queryOp(s, "DescribeConfigurationSet", func(d dataStore, in *DescribeConfigurationSetRequest, out *DescribeConfigurationSetResponse) error {
		c, err := getConfiguration(d, in.ConfigurationSetName, "ConfigurationSetDoesNotExist")
		if err != nil {
			return err
		}
		out.ConfigurationSet.Name = c.Name
		for _, dest := range c.Destinations {
			v, err := queryEventDestination(dest)
			if err != nil {
				return err
			}
			out.EventDestinations = append(out.EventDestinations, v)
		}
		raw, err := json.Marshal(c.Options)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return err
		}
		// A new configuration set can send, with reputation metrics off.
		if out.ReputationOptions.SendingEnabled == nil {
			out.ReputationOptions.SendingEnabled = new(true)
		}
		if out.ReputationOptions.ReputationMetricsEnabled == nil {
			out.ReputationOptions.ReputationMetricsEnabled = new(false)
		}
		return nil
	})
	queryOp(s, "CreateConfigurationSetEventDestination", func(d dataStore, in *CreateConfigurationSetEventDestinationRequest, _ *CreateConfigurationSetEventDestinationResponse) error {
		return changeDestination(d, "create", in.ConfigurationSetName, in.EventDestination.Name, queryDestination(in.EventDestination),
			"ConfigurationSetDoesNotExist", "EventDestinationDoesNotExist", "EventDestinationAlreadyExists")
	})
	queryOp(s, "UpdateConfigurationSetEventDestination", func(d dataStore, in *UpdateConfigurationSetEventDestinationRequest, _ *UpdateConfigurationSetEventDestinationResponse) error {
		return changeDestination(d, "update", in.ConfigurationSetName, in.EventDestination.Name, queryDestination(in.EventDestination),
			"ConfigurationSetDoesNotExist", "EventDestinationDoesNotExist", "EventDestinationAlreadyExists")
	})
	queryOp(s, "DeleteConfigurationSetEventDestination", func(d dataStore, in *DeleteConfigurationSetEventDestinationRequest, _ *DeleteConfigurationSetEventDestinationResponse) error {
		return changeDestination(d, "delete", in.ConfigurationSetName, in.EventDestinationName, nil,
			"ConfigurationSetDoesNotExist", "EventDestinationDoesNotExist", "EventDestinationAlreadyExists")
	})
}
