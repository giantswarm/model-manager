package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/mark3labs/mcp-go/mcp"
)

// schemaRefs prefixes the references huma's registry gives the types it
// names; toolSchema inlines them.
const schemaRefs = "#/$defs/"

// toolSchema is the JSON Schema of an operation's input or output type as
// huma generates it for the REST document: an MCP tool states the same
// schema, from the same doc, enum, default and required tags, and its
// arguments are validated by huma's validator, so a refusal reads the same
// on both transports.
type toolSchema struct {
	registry huma.Registry
	schema   *huma.Schema
	// raw is the schema with every type huma names inlined: one
	// self-contained object, which MCP clients read without resolving
	// references.
	raw json.RawMessage
}

func schemaOf[T any]() toolSchema {
	registry := huma.NewMapRegistry(schemaRefs, huma.DefaultSchemaNamer)
	schema := huma.SchemaFromType(registry, reflect.TypeFor[T]())
	raw, err := inlined(registry, schema)
	if err != nil {
		panic(fmt.Sprintf("schema of %s: %v", reflect.TypeFor[T](), err))
	}
	return toolSchema{registry: registry, schema: schema, raw: raw}
}

// inlined is schema as JSON with each reference replaced by the schema it
// names, the reference's sibling members kept.
func inlined(registry huma.Registry, schema *huma.Schema) (json.RawMessage, error) {
	var defs map[string]any
	if err := remarshal(registry.Map(), &defs); err != nil {
		return nil, err
	}
	var tree any
	if err := remarshal(schema, &tree); err != nil {
		return nil, err
	}
	resolved, err := resolveRefs(tree, defs, map[string]bool{})
	if err != nil {
		return nil, err
	}
	return json.Marshal(resolved)
}

func resolveRefs(node any, defs map[string]any, expanding map[string]bool) (any, error) {
	switch n := node.(type) {
	case []any:
		out := make([]any, len(n))
		for i, item := range n {
			var err error
			if out[i], err = resolveRefs(item, defs, expanding); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := map[string]any{}
		if ref, ok := n["$ref"].(string); ok {
			name := strings.TrimPrefix(ref, schemaRefs)
			def, known := defs[name].(map[string]any)
			if !known || expanding[name] {
				return nil, fmt.Errorf("reference %s cannot be inlined", ref)
			}
			expanding[name] = true
			expanded, err := resolveRefs(def, defs, expanding)
			delete(expanding, name)
			if err != nil {
				return nil, err
			}
			out = expanded.(map[string]any)
		}
		for key, value := range n {
			if key == "$ref" {
				continue
			}
			var err error
			if out[key], err = resolveRefs(value, defs, expanding); err != nil {
				return nil, err
			}
		}
		return out, nil
	default:
		return node, nil
	}
}

func remarshal(in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// bind validates a call's arguments against the schema and decodes them
// into T; no arguments are the empty object. A refusal is huma's, as REST
// gives it for a body, located under arguments and without the values the
// call carried.
func bind[T any](s toolSchema, request mcp.CallToolRequest) (T, error) {
	var in T
	var value any
	if err := request.BindArguments(&value); err != nil {
		return in, refused(&huma.ErrorDetail{Location: "arguments", Message: err.Error()})
	}
	if value == nil {
		value = map[string]any{}
	}
	res := &huma.ValidateResult{}
	path := huma.NewPathBuffer([]byte{}, 0)
	path.Push("arguments")
	huma.Validate(s.registry, s.schema, path, huma.ModeWriteToServer, value, res)
	if len(res.Errors) > 0 {
		details := make([]*huma.ErrorDetail, 0, len(res.Errors))
		for _, err := range res.Errors {
			detail := &huma.ErrorDetail{Message: err.Error()}
			if located, ok := err.(huma.ErrorDetailer); ok {
				detail = located.ErrorDetail()
			}
			details = append(details, detail)
		}
		return in, refused(details...)
	}
	if err := remarshal(value, &in); err != nil {
		return in, refused(&huma.ErrorDetail{Location: "arguments", Message: err.Error()})
	}
	return in, nil
}

func refused(details ...*huma.ErrorDetail) *huma.ErrorModel {
	refusal := &huma.ErrorModel{Status: http.StatusUnprocessableEntity, Title: http.StatusText(http.StatusUnprocessableEntity), Detail: "validation failed"}
	for _, detail := range details {
		refusal.Errors = append(refusal.Errors, &huma.ErrorDetail{Message: detail.Message, Location: detail.Location})
	}
	return refusal
}
