package lambda

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var layerName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,140}$`)
var statementID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
var layerDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

const layerDownloadPath = "/_aws-local/lambda-layer/"

type layerRef struct {
	account, region, name string
	version               int
}

func resolveLayer(c protocol.Caller, name string, version int) (layerRef, error) {
	ref := layerRef{account: c.Account, region: c.Region, name: name, version: version}
	if strings.HasPrefix(name, "arn:") {
		arn, err := awslocal.ParseARN(name)
		resource, ok := strings.CutPrefix(arn.Resource, "layer:")
		if err != nil || arn.Partition != "aws" || arn.Service != "lambda" || !accountID.MatchString(arn.Account) || !ok {
			return ref, invalid("Invalid layer ARN: %s", name)
		}
		ref.account, ref.region, ref.name = arn.Account, arn.Region, resource
	}
	if !layerName.MatchString(ref.name) {
		return ref, invalid("Invalid layer name: %s", name)
	}
	if ref.region != c.Region {
		return ref, missing("Layer version not found: " + ref.arn())
	}
	return ref, nil
}

func layerVersionRef(c protocol.Caller, arn string) (layerRef, error) {
	name, version, _ := strings.Cut(arn, ":layer:")
	resource, number, found := strings.Cut(version, ":")
	n, err := strconv.Atoi(number)
	if !strings.HasPrefix(name, "arn:") || !found || err != nil || n < 1 {
		return layerRef{}, invalid("Invalid layer version ARN: %s", arn)
	}
	return resolveLayer(c, name+":layer:"+resource, n)
}

func (r layerRef) arn() string {
	return awslocal.MakeARN("lambda", r.region, r.account, "layer:"+r.name)
}

func (r layerRef) id() string         { return strconv.Itoa(r.version) }
func (r layerRef) versionARN() string { return r.arn() + ":" + r.id() }

func (r layerRef) get(db store) (doc, error) {
	out, err := db.get("layer", r.name, r.id())
	if isMissing(err) {
		return nil, missing("Layer version not found: " + r.versionARN())
	}
	return out, err
}

func (s *Service) layerOperation(ctx context.Context, db store, c protocol.Caller, op string, in doc) (doc, error) {
	if op == "ListLayers" {
		return listLayers(db, nil, in)
	}
	ref, err := resolveLayer(c, in.str("LayerName"), in.integer("VersionNumber"))
	if op == "GetLayerVersionByArn" {
		ref, err = layerVersionRef(c, in.str("Arn"))
	}
	if err != nil {
		return nil, err
	}
	if op != "PublishLayerVersion" && op != "ListLayerVersions" && ref.version < 1 {
		return nil, invalid("VersionNumber must be a positive integer.")
	}
	if ref.account != c.Account {
		switch op {
		case "GetLayerVersion", "GetLayerVersionByArn":
			db, err = s.store(protocol.Caller{Account: ref.account, Region: ref.region})
			if err != nil {
				return nil, err
			}
		default:
			return nil, layerDenied(ref, c)
		}
	}
	switch op {
	case "PublishLayerVersion":
		return s.publishLayer(ctx, db, ref, in)
	case "ListLayerVersions":
		return listLayers(db, &ref.name, in)
	case "DeleteLayerVersion":
		return nil, db.transactionOnly(ctx, func(tx store) error {
			if _, err := ref.get(tx); err != nil {
				return err
			}
			if err := tx.remove("layer", ref.name, ref.id()); err != nil {
				return err
			}
			return tx.remove("layer-policy", ref.name, ref.id())
		})
	}
	out, err := ref.get(db)
	if err != nil {
		return nil, err
	}
	switch op {
	case "GetLayerVersion", "GetLayerVersionByArn":
		if err := authorizeLayer(db, ref, c); err != nil {
			return nil, err
		}
		return s.layerDetails(out), nil
	default:
		return layerPolicy(db, ref, op, in)
	}
}

func (s *Service) layerArchive(digest string) string {
	return filepath.Join(s.stateDir, "lambda-layer-zips", digest)
}

func (s *Service) layerDetails(layer doc) doc {
	out := doc{}
	out.merge(layer, "_digest")
	content := out.obj("Content")
	content["Location"] = s.edgeEndpoint() + layerDownloadPath + layer.str("_digest")
	return out
}

func (s *Service) publishLayer(ctx context.Context, db store, ref layerRef, in doc) (doc, error) {
	for key, limit := range map[string]int{"CompatibleArchitectures": 2, "CompatibleRuntimes": 15} {
		if value, ok := in[key]; ok {
			list, valid := stringList(value)
			if !valid || len(list) > limit {
				return nil, invalid("%s must be a list of up to %d strings.", key, limit)
			}
		}
	}
	content := in.obj("Content")
	data, err := s.readZip(ctx, ref.account, ref.region, content)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	digest := fmt.Sprintf("%x", sum)
	if err := saveLayerArchive(s.layerArchive(digest), data); err != nil {
		return nil, err
	}

	return db.transaction(ctx, func(tx store) (doc, error) {
		counter, err := tx.get("layer-counter", ref.name, "")
		if err != nil && !isMissing(err) {
			return nil, err
		}
		ref.version = counter.integer("Version") + 1
		out := doc{
			"LayerArn": ref.arn(), "LayerVersionArn": ref.versionARN(), "Version": ref.version,
			"CreatedDate": s.opts.Now().UTC().Format("2006-01-02T15:04:05.000+0000"),
			"_digest":     digest, "Content": doc{
				"CodeSha256": base64.StdEncoding.EncodeToString(sum[:]), "CodeSize": len(data),
			},
		}
		for _, key := range []string{"Description", "LicenseInfo", "CompatibleRuntimes", "CompatibleArchitectures"} {
			if value, ok := in[key]; ok {
				out[key] = value
			}
		}
		if err := tx.put("layer-counter", ref.name, "", doc{"Version": ref.version}); err != nil {
			return nil, err
		}
		if err := tx.put("layer", ref.name, ref.id(), out); err != nil {
			return nil, err
		}
		return s.layerDetails(out), nil
	})
}

// Validate the archive before publishing it and make the ZIP visible atomically.
func saveLayerArchive(file string, data []byte) error {
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(file)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".validate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	extracted := filepath.Join(staging, "extracted")
	if err := extractZip(extracted, data); err != nil {
		return err
	}
	archive := filepath.Join(staging, "archive")
	if err := os.WriteFile(archive, data, 0600); err != nil {
		return err
	}
	return os.Rename(archive, file)
}

func listLayers(db store, name *string, in doc) (doc, error) {
	layers, err := db.list("layer", name)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(layers, func(a, b doc) int {
		if diff := strings.Compare(a.str("LayerArn"), b.str("LayerArn")); diff != 0 {
			return diff
		}
		return b.integer("Version") - a.integer("Version")
	})
	items := []doc{}
	previous := ""
	runtime, arch := in.str("CompatibleRuntime"), in.str("CompatibleArchitecture")
	for _, layer := range layers {
		if runtime != "" && !slices.Contains(stringsOf(layer["CompatibleRuntimes"]), runtime) ||
			arch != "" && !slices.Contains(stringsOf(layer["CompatibleArchitectures"]), arch) {
			continue
		}
		summary := doc{}
		summary.merge(layer, "LayerArn", "Content", "_digest")
		if name != nil {
			items = append(items, summary)
		} else if arn := layer.str("LayerArn"); arn != previous {
			previous = arn
			items = append(items, doc{"LayerArn": arn, "LayerName": arn[strings.LastIndexByte(arn, ':')+1:], "LatestMatchingVersion": summary})
		}
	}
	if name != nil {
		return page(in, "LayerVersions", items)
	}
	return page(in, "Layers", items)
}

func layerDenied(ref layerRef, c protocol.Caller) error {
	identity := c.Arn
	if identity == "" {
		identity = "arn:aws:iam::" + c.Account + ":root"
	}
	return protocol.Errorf(http.StatusForbidden, "AccessDeniedException",
		"User: %s is not authorized to perform: lambda:GetLayerVersion on resource: %s because no resource-based policy allows the lambda:GetLayerVersion action",
		identity, ref.versionARN())
}

func authorizeLayer(db store, ref layerRef, c protocol.Caller) error {
	if c.Account == ref.account {
		return nil
	}
	policy, err := db.get("layer-policy", ref.name, ref.id())
	if err != nil && !isMissing(err) {
		return err
	}
	for id := range policy.obj("Statements") {
		statement := policy.obj("Statements").obj(id)
		if len(statement.obj("Condition")) == 0 && (statement.str("Principal") == "*" ||
			statement.obj("Principal").str("AWS") == "arn:aws:iam::"+c.Account+":root") {
			return nil
		}
	}
	return layerDenied(ref, c)
}

func layerPolicy(db store, ref layerRef, op string, in doc) (doc, error) {
	policy, err := db.get("layer-policy", ref.name, ref.id())
	if isMissing(err) && op == "AddLayerVersionPermission" {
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
	case "GetLayerVersionPolicy":
		ordered := make([]any, 0, len(statements))
		for _, key := range sortedKeys(statements) {
			ordered = append(ordered, statements[key])
		}
		data, err := json.Marshal(doc{"Version": "2012-10-17", "Id": "default", "Statement": ordered})
		return doc{"Policy": string(data), "RevisionId": policy.str("RevisionId")}, err
	case "RemoveLayerVersionPermission":
		if statements[id] == nil {
			return nil, missing("Statement not found: " + id)
		}
		delete(statements, id)
		if len(statements) == 0 {
			return nil, db.remove("layer-policy", ref.name, ref.id())
		}
		return nil, db.put("layer-policy", ref.name, ref.id(), doc{"Statements": statements, "RevisionId": revision()})
	}
	principal, action, org := in.str("Principal"), in.str("Action"), in.str("OrganizationId")
	if !statementID.MatchString(id) || action != "lambda:GetLayerVersion" ||
		(principal != "*" && !accountID.MatchString(principal) && !layerAccountPrincipal(principal)) ||
		(org != "" && (principal != "*" || !organizationID.MatchString(org))) {
		return nil, invalid("Invalid layer permission. Specify a valid statement ID, principal, and lambda:GetLayerVersion action.")
	}
	if statements[id] != nil {
		return nil, conflict("The statement id (" + id + ") provided already exists.")
	}
	var identity any = principal
	if principal != "*" {
		if accountID.MatchString(principal) {
			principal = "arn:aws:iam::" + principal + ":root"
		}
		identity = doc{"AWS": principal}
	}
	statement := doc{"Sid": id, "Effect": "Allow", "Principal": identity, "Action": action, "Resource": ref.versionARN()}
	if org != "" {
		statement["Condition"] = doc{"StringEquals": doc{"aws:PrincipalOrgID": org}}
	}
	statements[id] = statement
	rev := revision()
	if err := db.put("layer-policy", ref.name, ref.id(), doc{"Statements": statements, "RevisionId": rev}); err != nil {
		return nil, err
	}
	data, err := json.Marshal(statement)
	return doc{"Statement": string(data), "RevisionId": rev}, err
}

var organizationID = regexp.MustCompile(`^o-[a-z0-9]{10,32}$`)

func layerAccountPrincipal(principal string) bool {
	arn, err := awslocal.ParseARN(principal)
	return err == nil && arn.Service == "iam" && arn.Region == "" && arn.Resource == "root"
}

func (s *Service) setLayers(ref functionRef, cfg, in doc) error {
	value, exists := in["Layers"]
	if !exists {
		return nil
	}
	if cfg.str("PackageType") == "Image" {
		return invalid("Layers are not supported for functions with package type Image.")
	}
	arns, ok := stringList(value)
	if !ok {
		return invalid("Layers must be a list of layer version ARNs.")
	}
	if len(arns) > 5 {
		return invalid("A function can have a maximum of 5 layers.")
	}
	layers, archives := []doc{}, []string{}
	c := protocol.Caller{Account: ref.account, Region: ref.region}
	for _, arn := range arns {
		layer, err := layerVersionRef(c, arn)
		if err != nil {
			return err
		}
		db, err := s.store(protocol.Caller{Account: layer.account, Region: layer.region})
		if err != nil {
			return err
		}
		item, err := layer.get(db)
		if err != nil {
			return err
		}
		if err := authorizeLayer(db, layer, c); err != nil {
			return err
		}
		layers = append(layers, doc{"Arn": layer.versionARN(), "CodeSize": item.obj("Content").integer("CodeSize")})
		archives = append(archives, item.str("_digest"))
	}
	if len(layers) == 0 {
		delete(cfg, "_layerArchives")
		delete(cfg, "Layers")
		return nil
	}
	cfg["Layers"], cfg["_layerArchives"] = layers, archives
	return nil
}

func (s *Service) layerMount(ref functionRef, cfg doc) (string, error) {
	archives := stringsOf(cfg["_layerArchives"])
	if len(archives) == 0 {
		return "", nil
	}
	// A running container holds an immutable mount, including across edits
	// to $LATEST. Published versions each use their own mount directory.
	sum := sha256.Sum256([]byte(strings.Join(archives, "/")))
	dir := filepath.Join(s.stateDir, "lambda-layers", ref.account, ref.region, ref.name, cfg.str("Version"), fmt.Sprintf("%x", sum))
	return dir, s.applyLayers(dir, archives)
}

func (s *Service) applyLayers(dir string, archives []string) error {
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, ".extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0755); err != nil {
		return err
	}
	for _, digest := range archives {
		data, err := os.ReadFile(s.layerArchive(digest))
		if err != nil {
			return err
		}
		if err := unpackZip(staging, data, true); err != nil {
			return err
		}
	}
	return os.Rename(staging, dir)
}

func (s *Service) serveLayerDownload(w http.ResponseWriter, r *http.Request) {
	digest := strings.TrimPrefix(r.URL.Path, layerDownloadPath)
	if (r.Method != "GET" && r.Method != "HEAD") || !layerDigest.MatchString(digest) {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(s.layerArchive(digest))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/zip")
	http.ServeContent(w, r, "layer.zip", time.Time{}, file)
}
