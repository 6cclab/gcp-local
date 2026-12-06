package storage

import (
	"encoding/json"
	"io"
	"net/http"
)

func (s *Service) composeObject(w http.ResponseWriter, r *http.Request, bucket, name string) error {
	if r.Method != http.MethodPost {
		return methodNotAllowed()
	}
	var request struct {
		Destination   json.RawMessage
		SourceObjects []struct {
			Name                string
			Generation          json.RawMessage
			ObjectPreconditions struct{ IfGenerationMatch json.RawMessage }
		}
		DeleteSourceObjects bool
	}
	if err := decodeJSON(r, &request); err != nil {
		return err
	}
	if request.DeleteSourceObjects {
		return notImplemented("Compose with deleteSourceObjects")
	}
	if len(request.SourceObjects) == 0 || len(request.SourceObjects) > 32 {
		return badRequest("invalid", "Compose requires between 1 and 32 source objects.")
	}
	meta, err := decodeObjectMeta(request.Destination)
	if err != nil {
		return err
	}
	meta.Name = name
	write, err := meta.write(bucket, r.URL.Query())
	if err != nil {
		return err
	}
	if err := setEncryption(&write, r); err != nil {
		return err
	}
	if write.Attrs.Extra == nil {
		write.Attrs.Extra = map[string]json.RawMessage{}
	}
	var readers []io.Reader
	var componentCount int64
	var class string
	for _, source := range request.SourceObjects {
		gen, _ := int64Of(source.Generation)
		var cond conditions
		if raw := source.ObjectPreconditions.IfGenerationMatch; len(raw) > 0 {
			match, ok := int64Of(raw)
			if !ok || gen != 0 && gen != match {
				return badRequest("invalid", "Invalid source generation precondition.")
			}
			cond.IfGenerationMatch = &match
		}
		obj, reader, err := s.OpenObject(bucket, source.Name, gen, cond, write.customerKey)
		if err != nil {
			return err
		}
		defer reader.Close()
		var sourceClass string
		json.Unmarshal(obj.Extra["storageClass"], &sourceClass)
		sourceClass = firstNonEmpty(sourceClass, "STANDARD")
		if class != "" && class != sourceClass {
			return badRequest("invalid", "Compose source objects must use the same storage class.")
		}
		class = sourceClass
		count, _ := int64Of(obj.Extra["componentCount"])
		componentCount += max(1, count)
		readers = append(readers, reader)
	}
	write.Attrs.Extra["componentCount"] = mustJSON(componentCount)
	write.Attrs.Extra["storageClass"] = mustJSON(class)
	obj, err := s.PutObject(write, io.MultiReader(readers...))
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, renderObject(obj, baseURL(r), false))
}
