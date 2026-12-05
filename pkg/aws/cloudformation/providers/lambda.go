package providers

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"maps"
	"strings"
)

const functionConfig = "Architectures DeadLetterConfig Description Environment EphemeralStorage FileSystemConfigs Handler ImageConfig KmsKeyArn Layers LoggingConfig MemorySize PackageType Role Runtime RuntimeManagementConfig SnapStart Timeout TracingConfig VpcConfig CodeSigningConfigArn RecursiveLoop RuntimeConfig DurableConfig AcceleratorConfig TenancyConfig CapacityProviderConfig FunctionScalingConfig"

func lambdaCode(props Object) (Object, error) {
	code, _ := props["Code"].(Object)
	in := pick(code, "S3Bucket S3Key S3ObjectVersion ImageUri SourceKMSKeyArn")
	if source, ok := code["ZipFile"].(string); ok {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		var filename string
		switch runtime := str(props, "Runtime"); {
		case strings.HasPrefix(runtime, "python"):
			filename = "index.py"
		case strings.HasPrefix(runtime, "nodejs"):
			filename = "index.js"
		default:
			return nil, fmt.Errorf("Lambda inline ZipFile requires a Python or Node.js runtime")
		}
		entry, err := z.Create(filename)
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write([]byte(source)); err != nil {
			return nil, err
		}
		if err := z.Close(); err != nil {
			return nil, err
		}
		in["ZipFile"] = buf.Bytes()
	}
	return in, nil
}

func function() Provider {
	config := func(p Object) Object {
		in := pick(p, functionConfig)
		if v, ok := in["KmsKeyArn"]; ok {
			in["KMSKeyArn"] = v
			delete(in, "KmsKeyArn")
		}
		return in
	}
	return Provider{
		NameProperty: "FunctionName", ReplaceOn: strings.Fields("FunctionName PackageType DurableConfig AcceleratorConfig TenancyConfig"),
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			in := config(p)
			code, err := lambdaCode(p)
			if err != nil {
				return State{}, err
			}
			in["Code"], in["FunctionName"], in["Tags"] = code, name, tags(p["Tags"])
			out, err := c.Call(ctx, "lambda", "CreateFunction", in)
			if err != nil {
				return State{}, err
			}
			s := state(name, name, Object{"Arn": out["FunctionArn"], "SnapStartResponse": out["SnapStart"], "SnapStartResponse.ApplyOn": nested(out, "SnapStart.ApplyOn"), "SnapStartResponse.OptimizationStatus": nested(out, "SnapStart.OptimizationStatus")})
			if v, ok := p["ReservedConcurrentExecutions"]; ok {
				_, err = c.Call(ctx, "lambda", "PutFunctionConcurrency", Object{"FunctionName": name, "ReservedConcurrentExecutions": v})
			}
			return s, err
		},
		Read: func(ctx context.Context, c Client, s State, _ Object) (Object, error) {
			out, err := c.Call(ctx, "lambda", "GetFunctionConfiguration", Object{"FunctionName": s.Name})
			if value, ok := out["KMSKeyArn"]; ok {
				out["KmsKeyArn"] = value
			}
			return out, err
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			in := config(p)
			delete(in, "Architectures")
			delete(in, "PackageType")
			in["FunctionName"] = s.Name
			out, err := c.Call(ctx, "lambda", "UpdateFunctionConfiguration", in)
			if err != nil {
				return s, err
			}
			s.Attributes = maps.Clone(s.Attributes)
			if value, ok := out["SnapStart"]; ok {
				s.Attributes["SnapStartResponse"] = value
				s.Attributes["SnapStartResponse.ApplyOn"] = nested(out, "SnapStart.ApplyOn")
				s.Attributes["SnapStartResponse.OptimizationStatus"] = nested(out, "SnapStart.OptimizationStatus")
			}
			if err := syncTags(ctx, c, "lambda", "TagResource", "UntagResource", Object{"Resource": s.Attributes["Arn"]}, old, p, false); err != nil {
				return s, err
			}
			if !equal(old["Code"], p["Code"]) || !equal(old["Architectures"], p["Architectures"]) {
				code, err := lambdaCode(p)
				if err != nil {
					return s, err
				}
				code["FunctionName"] = s.Name
				if v, ok := p["Architectures"]; ok {
					code["Architectures"] = v
				}
				if _, err := c.Call(ctx, "lambda", "UpdateFunctionCode", code); err != nil {
					return s, err
				}
			}
			if v, ok := p["ReservedConcurrentExecutions"]; ok {
				_, err := c.Call(ctx, "lambda", "PutFunctionConcurrency", Object{"FunctionName": s.Name, "ReservedConcurrentExecutions": v})
				return s, err
			}
			if _, ok := old["ReservedConcurrentExecutions"]; ok {
				_, err := c.Call(ctx, "lambda", "DeleteFunctionConcurrency", Object{"FunctionName": s.Name})
				return s, err
			}
			return s, nil
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "lambda", "DeleteFunction", Object{"FunctionName": s.Name})
			return err
		},
	}
}

func lambdaVersion() Provider {
	return operation{service: "lambda", create: "PublishVersion", read: "GetFunctionConfiguration", remove: "DeleteFunction",
		fields: "FunctionName CodeSha256 Description RuntimePolicy ProvisionedConcurrencyConfig FunctionScalingConfig",
		target: func(s State, p Object) Object {
			return Object{"FunctionName": p["FunctionName"], "Qualifier": s.Attributes["Version"]}
		},
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, str(out, "FunctionArn"), Object{"FunctionArn": out["FunctionArn"], "Version": out["Version"]})
		},
	}.provider()
}

func lambdaAlias() Provider {
	p := operation{service: "lambda", create: "CreateAlias", read: "GetAlias", update: "UpdateAlias", remove: "DeleteAlias", name: "Name", fields: "FunctionName FunctionVersion Description RoutingConfig",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "FunctionName FunctionVersion Description RoutingConfig")
			in["Name"] = name
			if routing, ok := in["RoutingConfig"].(Object); ok {
				if list, ok := routing["AdditionalVersionWeights"].([]any); ok {
					weights := Object{}
					for _, v := range list {
						if row, ok := v.(Object); ok {
							weights[str(row, "FunctionVersion")] = row["FunctionWeight"]
						}
					}
					in["RoutingConfig"] = Object{"AdditionalVersionWeights": weights}
				}
			}
			return in
		},
		target: func(s State, p Object) Object { return Object{"FunctionName": p["FunctionName"], "Name": s.Name} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, str(out, "AliasArn"), Object{"AliasArn": out["AliasArn"]})
		},
	}.provider()
	p.ReplaceOn = []string{"Name", "FunctionName"}
	return p
}

func lambdaPermission() Provider {
	return operation{service: "lambda", create: "AddPermission", remove: "RemovePermission",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "Action FunctionName FunctionUrlAuthType InvokedViaFunctionUrl Principal PrincipalOrgID SourceAccount SourceArn EventSourceToken")
			in["StatementId"] = name
			return in
		},
		result: func(_ context.Context, name string, _, _ Object) State {
			return state(name, name, Object{"Id": name})
		},
		target: func(s State, p Object) Object {
			return Object{"FunctionName": p["FunctionName"], "StatementId": s.Name}
		},
	}.provider()
}

func lambdaMapping() Provider {
	p := operation{service: "lambda", create: "CreateEventSourceMapping", read: "GetEventSourceMapping", update: "UpdateEventSourceMapping", remove: "DeleteEventSourceMapping",
		fields: "BatchSize BisectBatchOnFunctionError DestinationConfig Enabled EventSourceArn FilterCriteria FunctionName FunctionResponseTypes KmsKeyArn MaximumBatchingWindowInSeconds MaximumRecordAgeInSeconds MaximumRetryAttempts MetricsConfig ParallelizationFactor ProvisionedPollerConfig ScalingConfig SourceAccessConfigurations StartingPosition StartingPositionTimestamp Tags TumblingWindowInSeconds SelfManagedEventSource AmazonManagedKafkaEventSourceConfig SelfManagedKafkaEventSourceConfig DocumentDBEventSourceConfig",
		target: func(s State, _ Object) Object { return Object{"UUID": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, str(out, "UUID"), Object{"Id": out["UUID"], "EventSourceMappingArn": out["EventSourceMappingArn"]})
		},
	}.provider()
	p.ReplaceOn = []string{"EventSourceArn", "StartingPosition", "StartingPositionTimestamp", "SelfManagedEventSource"}
	return p
}

func lambdaLayer() Provider {
	return operation{service: "lambda", create: "PublishLayerVersion", read: "GetLayerVersion", remove: "DeleteLayerVersion", name: "LayerName",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "Content CompatibleArchitectures CompatibleRuntimes Description LicenseInfo")
			in["LayerName"] = name
			return in
		},
		target: func(s State, _ Object) Object {
			return Object{"LayerName": s.Name, "VersionNumber": s.Attributes["Version"]}
		},
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, str(out, "LayerVersionArn"), Object{"LayerVersionArn": out["LayerVersionArn"], "Version": out["Version"]})
		},
	}.provider()
}

func lambdaURL() Provider {
	p := operation{service: "lambda", create: "CreateFunctionUrlConfig", read: "GetFunctionUrlConfig", update: "UpdateFunctionUrlConfig", remove: "DeleteFunctionUrlConfig",
		build: func(_ context.Context, _ string, p Object) Object {
			in := pick(p, "AuthType Cors InvokeMode Qualifier")
			in["FunctionName"] = p["TargetFunctionArn"]
			return in
		},
		target: func(_ State, p Object) Object {
			return Object{"FunctionName": p["TargetFunctionArn"], "Qualifier": p["Qualifier"]}
		},
		result: func(_ context.Context, _ string, _ Object, out Object) State {
			return state(str(out, "FunctionArn"), fmt.Sprint(out["FunctionArn"]), Object{"FunctionArn": out["FunctionArn"], "FunctionUrl": out["FunctionUrl"]})
		},
	}.provider()
	p.ReplaceOn = []string{"TargetFunctionArn", "Qualifier"}
	return p
}
