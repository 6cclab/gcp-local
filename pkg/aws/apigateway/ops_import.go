package apigateway

import (
	"encoding/json"
	"strings"

	"gopkg.in/yaml.v3"

	"gcp-local/pkg/aws/protocol"
)

func init() {
	ops["GetExport"] = getExport
}

func importRestApi(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	spec, err := parseOpenAPI([]byte(str(in, "body")))
	if err != nil {
		return nil, err
	}
	title := str(obj(spec, "info"), "title")
	if title == "" {
		return nil, badRequest("The uploaded document needs an info.title, which becomes the API's name.")
	}
	api, err := createRestApi(s, c, st, doc{"name": title})
	if err != nil {
		return nil, err
	}
	// createRestApi saved a fresh API; import into the stored document.
	stored, err := s.loadAPI(c, st, str(api, "id"))
	if err != nil {
		return nil, err
	}
	if d := str(obj(spec, "info"), "description"); d != "" {
		stored["description"] = d
	}
	_, warnings, err := importOpenAPI(stored, spec, false, s.newID)
	if err == nil && boolean(in, "failonwarnings") && len(warnings) > 0 {
		err = badRequest("Warnings found during import:\n\t%s", strings.Join(warnings, "\n\t"))
	}
	if err != nil {
		st.del("restapi", "", str(stored, "id"))
		return nil, err
	}
	if err := s.saveAPI(st, stored); err != nil {
		return nil, err
	}
	out := apiOutput(stored)
	if len(warnings) > 0 {
		out["warnings"] = stringsToAny(warnings)
	}
	return out, nil
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func putRestApi(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	api, err := s.loadAPI(c, st, str(in, "restApiId"))
	if err != nil {
		return nil, err
	}
	mode := str(in, "mode")
	if mode != "" && mode != "merge" && mode != "overwrite" {
		return nil, badRequest("Invalid mode %q. Valid modes are merge and overwrite.", mode)
	}
	spec, err := parseOpenAPI([]byte(str(in, "body")))
	if err != nil {
		return nil, err
	}
	_, warnings, err := importOpenAPI(api, spec, mode != "overwrite", s.newID)
	if err != nil {
		return nil, err
	}
	if boolean(in, "failonwarnings") && len(warnings) > 0 {
		return nil, badRequest("Warnings found during import:\n\t%s", strings.Join(warnings, "\n\t"))
	}
	if err := s.saveAPI(st, api); err != nil {
		return nil, err
	}
	out := apiOutput(api)
	if len(warnings) > 0 {
		out["warnings"] = stringsToAny(warnings)
	}
	return out, nil
}

func getExport(s *Service, c protocol.Caller, st store, in doc) (doc, error) {
	apiID := str(in, "restApiId")
	if _, err := s.loadAPI(c, st, apiID); err != nil {
		return nil, err
	}
	stage, err := s.loadStage(c, st, apiID, str(in, "stageName"))
	if err != nil {
		return nil, err
	}
	kind := str(in, "exportType")
	if kind != "oas30" && kind != "swagger" {
		return nil, badRequest("Invalid export type %q. Valid types are oas30 and swagger.", kind)
	}
	dep, err := s.loadDeployment(st, apiID, str(stage, "deploymentId"))
	if err != nil {
		return nil, err
	}
	snap := obj(dep, "_snapshot")
	spec := exportOpenAPI(snap, str(stage, "stageName"), kind, apiID+".execute-api."+c.Region+".amazonaws.com", num(dep, "createdDate"))
	file := "swagger"
	if kind == "oas30" {
		file = "oas30"
	}
	if strings.Contains(str(in, "accepts"), "yaml") {
		data, err := yaml.Marshal(spec)
		if err != nil {
			return nil, err
		}
		return doc{"contentType": "application/yaml", "contentDisposition": `attachment; filename="` + file + `.yaml"`, "body": string(data)}, nil
	}
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, err
	}
	return doc{"contentType": "application/json", "contentDisposition": `attachment; filename="` + file + `.json"`, "body": string(data)}, nil
}
