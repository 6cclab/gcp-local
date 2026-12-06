package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Keep only the parts of the installed provider schema used by the console.
type terraformBlock struct {
	Attributes map[string]terraformAttribute   `json:"attributes,omitempty"`
	BlockTypes map[string]terraformNestedBlock `json:"block_types,omitempty"`
}

type terraformAttribute struct {
	Type       json.RawMessage      `json:"type,omitempty"`
	Optional   bool                 `json:"optional,omitempty"`
	Required   bool                 `json:"required,omitempty"`
	Computed   bool                 `json:"computed,omitempty"`
	Sensitive  bool                 `json:"sensitive,omitempty"`
	WriteOnly  bool                 `json:"write_only,omitempty"`
	NestedType *terraformNestedType `json:"nested_type,omitempty"`
}

type terraformNestedType struct {
	terraformBlock
	NestingMode string `json:"nesting_mode"`
}

type terraformNestedBlock struct {
	Block       terraformBlock `json:"block"`
	NestingMode string         `json:"nesting_mode"`
}

type terraformSchemas map[string]map[string]terraformResourceSchema

type terraformResourceSchema struct {
	Block terraformBlock `json:"block"`
}

const terraformSchemaFile = "console-provider-schema.json"

// RecordTerraformSchema stores the installed providers' resource shapes next
// to Terraform's local data. Readers see either the previous or the new file.
func RecordTerraformSchema(dir, dataDir string, data []byte) error {
	var doc struct {
		Providers map[string]struct {
			Resources map[string]terraformResourceSchema `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	schemas := make(terraformSchemas)
	for source, provider := range doc.Providers {
		schemas[source] = provider.Resources
	}
	cache := filepath.Join(dir, dataDir)
	file, err := os.CreateTemp(cache, ".console-schema-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(schemas)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(cache, terraformSchemaFile))
}

func readTerraformSchemas(dir, stateFile string) terraformSchemas {
	cache := filepath.Join(dir, ".terraform-"+strings.TrimSuffix(stateFile, ".tfstate"), terraformSchemaFile)
	var schemas terraformSchemas
	if data, err := os.ReadFile(cache); err == nil {
		if json.Unmarshal(data, &schemas) == nil {
			return schemas
		}
	}
	return nil
}

func (schemas terraformSchemas) resource(provider, name string) *terraformBlock {
	_, source, found := strings.Cut(provider, `provider["`)
	if !found {
		return nil
	}
	source, _, _ = strings.Cut(source, `"]`)
	if resource, ok := schemas[source][name]; ok {
		return &resource.Block
	}
	return nil
}

func (block terraformBlock) redact(values map[string]any) {
	for name, field := range block.Attributes {
		if field.Sensitive || field.WriteOnly {
			delete(values, name)
		} else if field.NestedType != nil {
			field.NestedType.terraformBlock.redactNested(values[name], field.NestedType.NestingMode)
		}
	}
	for name, field := range block.BlockTypes {
		field.Block.redactNested(values[name], field.NestingMode)
	}
}

func (block terraformBlock) redactNested(value any, mode string) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if obj, ok := item.(map[string]any); ok {
				block.redact(obj)
			}
		}
	case map[string]any:
		if mode == "map" {
			for _, item := range v {
				if obj, ok := item.(map[string]any); ok {
					block.redact(obj)
				}
			}
		} else {
			block.redact(v)
		}
	}
}
