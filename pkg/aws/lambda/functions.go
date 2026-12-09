package lambda

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var functionName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var accountID = regexp.MustCompile(`^[0-9]{12}$`)
var regionName = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)

type functionRef struct {
	account, region, name, qualifier string
}

func resolve(c protocol.Caller, name, qualifier string) (functionRef, error) {
	ref := functionRef{account: c.Account, region: c.Region}
	if strings.HasPrefix(name, "arn:") {
		a, err := awslocal.ParseARN(name)
		if err != nil || a.Service != "lambda" || !strings.HasPrefix(a.Resource, "function:") {
			return ref, invalid("Invalid function ARN: %s", name)
		}
		ref.account, ref.region, name = a.Account, a.Region, strings.TrimPrefix(a.Resource, "function:")
	} else if account, resource, ok := strings.Cut(name, ":function:"); ok {
		ref.account, name = account, resource
	}
	ref.name, ref.qualifier, _ = strings.Cut(name, ":")
	if qualifier != "" {
		if ref.qualifier != "" && ref.qualifier != qualifier {
			return ref, invalid("The qualifiers must match.")
		}
		ref.qualifier = qualifier
	}
	if !functionName.MatchString(ref.name) || !accountID.MatchString(ref.account) || !regionName.MatchString(ref.region) ||
		(ref.qualifier != "" && ref.qualifier != "$LATEST" && !functionName.MatchString(ref.qualifier)) {
		return ref, invalid("Invalid function name: %s", name)
	}
	if ref.account != c.Account || ref.region != c.Region {
		return ref, missing("Function not found: " + ref.arn())
	}
	return ref, nil
}

func (r functionRef) arn() string {
	resource := "function:" + r.name
	if r.qualifier != "" {
		resource += ":" + r.qualifier
	}
	return awslocal.MakeARN("lambda", r.region, r.account, resource)
}

func (r functionRef) key(version string) string {
	return r.account + "/" + r.region + "/" + r.name + ":" + version
}

func (r functionRef) configuration(db store) (doc, error) {
	version := r.qualifier
	if version == "" {
		version = "$LATEST"
	}
	if version != "$LATEST" {
		if _, err := strconv.Atoi(version); err != nil {
			alias, err := db.get("alias", r.name, version)
			if err != nil {
				return nil, err
			}
			version = alias.str("FunctionVersion")
		}
	}
	cfg, err := db.get("function", r.name, version)
	if isMissing(err) {
		return nil, missing("Function not found: " + r.arn())
	}
	return cfg, err
}

func (s *Service) call(ctx context.Context, op string, in doc) (doc, error) {
	if !s.begin() {
		return nil, fmt.Errorf("Lambda is closing")
	}
	defer s.active.Done()
	for key := range in {
		if strings.HasPrefix(key, "_") {
			delete(in, key)
		}
	}
	c := protocol.CallerFrom(ctx)
	if op == "InvokeWithResponseStream" {
		if t := in.str("InvocationType"); t != "" && t != "RequestResponse" && t != "DryRun" {
			return nil, invalid("1 validation error detected: Value '%s' at 'invocationType' failed to satisfy constraint: Member must satisfy enum value set: [RequestResponse, DryRun]", t)
		}
	}
	if op == "Invoke" || op == "InvokeWithResponseStream" {
		return s.invoke(ctx, c, in)
	}
	var retired func()
	s.mu.Lock()
	defer func() {
		s.mu.Unlock()
		if retired != nil {
			retired()
		}
	}()
	db, err := s.store(c)
	if err != nil {
		return nil, err
	}
	switch op {
	case "PublishLayerVersion", "GetLayerVersion", "GetLayerVersionByArn", "ListLayers", "ListLayerVersions",
		"DeleteLayerVersion", "AddLayerVersionPermission", "RemoveLayerVersionPermission", "GetLayerVersionPolicy":
		return s.layerOperation(ctx, db, c, op, in)
	case "ListFunctions", "GetAccountSettings":
		all, err := db.list("function", nil)
		if err != nil {
			return nil, err
		}
		latest := []doc{}
		var total int
		for _, cfg := range all {
			total += cfg.integer("CodeSize")
			if cfg.str("Version") == "$LATEST" || in.str("FunctionVersion") == "ALL" {
				latest = append(latest, publicConfig(cfg))
			}
		}
		if op == "ListFunctions" {
			return page(in, "Functions", latest)
		}
		return doc{"AccountLimit": doc{"TotalCodeSize": 75 << 30, "CodeSizeUnzipped": 250 << 20, "CodeSizeZipped": 50 << 20, "ConcurrentExecutions": 1000, "UnreservedConcurrentExecutions": 1000},
			"AccountUsage": doc{"TotalCodeSize": total, "FunctionCount": len(latest)}}, nil
	case "CreateEventSourceMapping", "ListEventSourceMappings", "GetEventSourceMapping", "UpdateEventSourceMapping", "DeleteEventSourceMapping":
		return s.mapping(db, c, op, in)
	case "TagResource", "UntagResource", "ListTags":
		// Event source mappings take tags too; the AWS provider reads them.
		if id, ok := strings.CutPrefix(in.str("Resource"), awslocal.MakeARN("lambda", c.Region, c.Account, "event-source-mapping:")); ok {
			if _, err := s.mapping(db, c, "GetEventSourceMapping", doc{"UUID": id}); err != nil {
				return nil, err
			}
			return tagOperation(db, functionRef{name: mappingTagsOwner(id)}, op, in)
		}
	}
	name := in.str("FunctionName")
	if in.str("Resource") != "" {
		name = in.str("Resource")
	}
	ref, err := resolve(c, name, in.str("Qualifier"))
	if err != nil {
		return nil, err
	}
	if op == "CreateFunction" {
		return s.create(ctx, db, ref, in)
	}
	switch op {
	case "CreateFunctionUrlConfig", "GetFunctionUrlConfig", "UpdateFunctionUrlConfig", "DeleteFunctionUrlConfig", "ListFunctionUrlConfigs":
		return s.urlOperation(ctx, db, ref, op, in)
	}
	cfg, err := ref.configuration(db)
	if err != nil {
		return nil, err
	}
	switch op {
	case "GetFunctionCodeSigningConfig":
		// Terraform reads this on every refresh, even for unsigned functions.
		return doc{"FunctionName": ref.name}, nil
	case "GetFunctionConfiguration":
		return publicConfig(cfg), nil
	case "GetFunction":
		code := doc{"RepositoryType": "S3"}
		if cfg.str("PackageType") == "Image" {
			code = doc{"RepositoryType": "ECR", "ImageUri": cfg.str("_image"), "ResolvedImageUri": cfg.str("_image")}
		}
		out := doc{"Configuration": publicConfig(cfg), "Code": code}
		if tags, err := db.get("tags", ref.name, ""); err == nil {
			out["Tags"] = tags
		} else if !isMissing(err) {
			return nil, err
		}
		if limits, err := db.get("concurrency", ref.name, ""); err == nil {
			out["Concurrency"] = limits
		} else if !isMissing(err) {
			return nil, err
		}
		return out, nil
	case "UpdateFunctionCode", "UpdateFunctionConfiguration":
		if ref.qualifier != "" && ref.qualifier != "$LATEST" {
			return nil, invalid("Only the unpublished function can be updated.")
		}
		if err := checkRevision(in, cfg); err != nil {
			return nil, err
		}
		if op == "UpdateFunctionCode" {
			if key := in["SourceKMSKeyArn"]; key != nil {
				cfg["SourceKMSKeyArn"] = key
			}
			if architecture := in["Architectures"]; architecture != nil {
				cfg["Architectures"] = architecture
			}
			if err := s.setCode(ctx, ref, cfg, in); err != nil {
				return nil, err
			}
			if in["DryRun"] == true {
				return publicConfig(cfg), nil
			}
		} else {
			cfg.merge(in, "FunctionName", "Qualifier", "RevisionId", "FunctionArn", "Version", "PackageType", "CodeSha256", "CodeSize", "Publish", "Layers")
			if err := s.setLayers(ref, cfg, in); err != nil {
				return nil, err
			}
		}
		if err := validateConfig(cfg); err != nil {
			return nil, err
		}
		s.markUpdated(cfg)
		return db.transaction(ctx, func(tx store) (doc, error) {
			if err := tx.put("function", ref.name, "$LATEST", cfg); err != nil {
				return nil, err
			}
			if in["Publish"] == true {
				return publish(tx, ref, cfg, doc{})
			}
			return publicConfig(cfg), nil
		})
	case "DeleteFunction":
		if err := s.deleteFunction(db, ref, cfg); err != nil {
			return nil, err
		}
		retired = func() { s.retire(ctx, ref, cfg) }
		return nil, nil
	case "PublishVersion":
		if cfg.str("Version") != "$LATEST" {
			return nil, invalid("Only the unpublished function can be published.")
		}
		return db.transaction(ctx, func(tx store) (doc, error) { return publish(tx, ref, cfg, in) })
	case "ListVersionsByFunction":
		all, err := db.list("function", &ref.name)
		if err != nil {
			return nil, err
		}
		slices.SortStableFunc(all, func(a, b doc) int {
			av, _ := strconv.Atoi(a.str("Version"))
			bv, _ := strconv.Atoi(b.str("Version"))
			return av - bv
		})
		for i := range all {
			all[i] = publicConfig(all[i])
		}
		return page(in, "Versions", all)
	case "CreateAlias", "GetAlias", "UpdateAlias", "DeleteAlias", "ListAliases":
		if op == "DeleteAlias" {
			return db.transaction(ctx, func(tx store) (doc, error) {
				if _, err := aliasOperation(tx, ref, op, in); err != nil {
					return nil, err
				}
				return nil, removeURL(tx, ref.name, in.str("Name"))
			})
		}
		return aliasOperation(db, ref, op, in)
	case "AddPermission", "RemovePermission", "GetPolicy":
		return policyOperation(db, ref, op, in)
	case "TagResource", "UntagResource", "ListTags":
		return tagOperation(db, ref, op, in)
	default:
		return s.settings(db, ref, op, in)
	}
}

func (s *Service) create(ctx context.Context, db store, ref functionRef, in doc) (doc, error) {
	if ref.qualifier != "" {
		return nil, invalid("A new function cannot have a qualifier.")
	}
	if _, err := db.get("function", ref.name, "$LATEST"); err == nil {
		return nil, conflict("Function already exists: " + ref.arn())
	} else if !isMissing(err) {
		return nil, err
	}
	cfg := doc{"FunctionName": ref.name, "FunctionArn": ref.arn(), "Version": "$LATEST", "PackageType": "Zip", "Description": "",
		"Timeout": 3, "MemorySize": 128, "Architectures": []string{"x86_64"}, "EphemeralStorage": doc{"Size": 512},
		"LoggingConfig": doc{"LogFormat": "Text", "LogGroup": "/aws/lambda/" + ref.name}, "TracingConfig": doc{"Mode": "PassThrough"}}
	cfg.merge(in, "FunctionName", "FunctionArn", "Version", "Code", "Tags", "Publish", "Qualifier", "Layers")
	if err := s.setLayers(ref, cfg, in); err != nil {
		return nil, err
	}
	cfg["_instance"] = revision()
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if err := s.setCode(ctx, ref, cfg, in.obj("Code")); err != nil {
		return nil, err
	}
	s.markUpdated(cfg)
	return db.transaction(ctx, func(tx store) (doc, error) {
		if tags := in.obj("Tags"); tags != nil {
			if err := tx.put("tags", ref.name, "", tags); err != nil {
				return nil, err
			}
		}
		if err := tx.put("function", ref.name, "$LATEST", cfg); err != nil {
			return nil, err
		}
		if in["Publish"] == true {
			return publish(tx, ref, cfg, doc{})
		}
		return publicConfig(cfg), nil
	})
}

func validateConfig(cfg doc) error {
	switch cfg.str("PackageType") {
	case "Zip":
		if _, err := runtimeImage(cfg.str("Runtime")); err != nil {
			return err
		}
		if cfg.str("Handler") == "" {
			return invalid("Handler is required for a Zip function.")
		}
	case "Image":
	default:
		return invalid("Invalid package type: %s", cfg.str("PackageType"))
	}
	if n := cfg.integer("Timeout"); n < 1 || n > 900 {
		return invalid("Timeout must be between 1 and 900 seconds.")
	}
	if n := cfg.integer("MemorySize"); n < 128 || n > 10240 {
		return invalid("MemorySize must be between 128 and 10240 MB.")
	}
	return nil
}

func (s *Service) markUpdated(cfg doc) {
	cfg["LastModified"] = s.opts.Now().UTC().Format("2006-01-02T15:04:05.000+0000")
	cfg["LastUpdateStatus"] = "Successful"
	cfg["State"] = "Active"
	cfg["RevisionId"] = protocol.RequestID()
}

func publicConfig(cfg doc) doc {
	out := doc{}
	out.merge(cfg, "_zip", "_image", "_instance", "_layerArchives")
	// Older state could contain a raw list of ARNs without local layer packages.
	if cfg["_layerArchives"] == nil {
		delete(out, "Layers")
	}
	if image, ok := out["ImageConfig"]; ok {
		out["ImageConfigResponse"] = doc{"ImageConfig": image}
		delete(out, "ImageConfig")
	}
	return out
}

func checkRevision(in, current doc) error {
	if id := in.str("RevisionId"); id != "" && id != current.str("RevisionId") {
		return protocol.Errorf(http.StatusPreconditionFailed, "PreconditionFailedException", "The Revision Id provided does not match the latest Revision Id.")
	}
	return nil
}

func publish(db store, ref functionRef, cfg, in doc) (doc, error) {
	if err := checkRevision(in, cfg); err != nil {
		return nil, err
	}
	if sha := in.str("CodeSha256"); sha != "" && sha != cfg.str("CodeSha256") {
		return nil, protocol.Errorf(412, "PreconditionFailedException", "The CodeSha256 provided does not match the latest CodeSha256.")
	}
	counter, err := db.get("version-counter", ref.name, "")
	if err != nil && !isMissing(err) {
		return nil, err
	}
	next := counter.integer("Version") + 1
	version := strconv.Itoa(next)
	published := doc{}
	published.merge(cfg)
	if description, ok := in["Description"]; ok {
		published["Description"] = description
	}
	ref.qualifier = version
	published["Version"], published["FunctionArn"] = version, ref.arn()
	if err := db.put("version-counter", ref.name, "", doc{"Version": next}); err != nil {
		return nil, err
	}
	return publicConfig(published), db.put("function", ref.name, version, published)
}

func (s *Service) deleteFunction(db store, ref functionRef, cfg doc) error {
	if ref.qualifier == "" {
		_, err := db.db.Exec(`DELETE FROM lambda_resources WHERE region=? AND owner=? AND kind NOT IN ('layer', 'layer-counter', 'layer-policy')`, db.region, ref.name)
		return err
	}
	version := cfg.str("Version")
	if ref.qualifier != version || version == "$LATEST" {
		return invalid("Specify a published version to delete it.")
	}
	aliases, err := db.list("alias", &ref.name)
	if err != nil {
		return err
	}
	for _, a := range aliases {
		if a.str("FunctionVersion") == version || a.obj("RoutingConfig").obj("AdditionalVersionWeights")[version] != nil {
			return conflict(fmt.Sprintf("Version %s is referenced by alias %s.", version, a.str("Name")))
		}
	}
	return db.remove("function", ref.name, version)
}
