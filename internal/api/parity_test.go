package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

// restNames are the REST spellings of tool arguments that differ: a path
// segment or query parameter named for the URL.
var restNames = map[string]map[string]string{
	ToolGetDownloadedModel:    {"name": "model"},
	ToolDeleteDownloadedModel: {"name": "model"},
	ToolSearchModelCatalog:    {"q": "query"},
}

// jsonSchema is the part of a JSON Schema both transports' documents are
// compared on.
type jsonSchema struct {
	Ref         string                `json:"$ref"`
	Type        any                   `json:"type"` // "array", or ["array", "null"] from huma
	Description string                `json:"description"`
	Enum        []any                 `json:"enum"`
	Required    []string              `json:"required"`
	Properties  map[string]jsonSchema `json:"properties"`
}

type openAPIMedia struct {
	Content map[string]struct {
		Schema jsonSchema `json:"schema"`
	} `json:"content"`
}

type openAPIOperation struct {
	Tool       string `json:"x-mcp-tool"`
	Parameters []struct {
		Name        string     `json:"name"`
		In          string     `json:"in"`
		Required    bool       `json:"required"`
		Description string     `json:"description"`
		Schema      jsonSchema `json:"schema"`
	} `json:"parameters"`
	RequestBody *openAPIMedia           `json:"requestBody"`
	Responses   map[string]openAPIMedia `json:"responses"`
}

type openAPIDocument struct {
	Paths      map[string]map[string]openAPIOperation `json:"paths"`
	Components struct {
		Schemas map[string]jsonSchema `json:"schemas"`
	} `json:"components"`
}

// UnmarshalJSON takes a boolean schema (true: any value) as the empty one.
func (s *jsonSchema) UnmarshalJSON(data []byte) error {
	if string(data) == "true" || string(data) == "false" {
		*s = jsonSchema{}
		return nil
	}
	type plain jsonSchema
	return json.Unmarshal(data, (*plain)(s))
}

func (d openAPIDocument) resolve(s jsonSchema) jsonSchema {
	if s.Ref != "" {
		return d.Components.Schemas[strings.TrimPrefix(s.Ref, "#/components/schemas/")]
	}
	return s
}

// member is one input member as a transport's schema states it.
type member struct {
	Description string
	Enum        []any
	Type        string
	Required    bool
}

func memberOf(s jsonSchema, required bool) member {
	m := member{Description: s.Description, Enum: s.Enum, Required: required}
	if s.Ref != "" {
		m.Type = "object" // REST refers to a nested object's schema; MCP inlines it
	}
	switch typ := s.Type.(type) {
	case string:
		m.Type = typ
	case []any:
		for _, each := range typ {
			if each != "null" {
				m.Type = each.(string)
			}
		}
	}
	return m
}

func members(s jsonSchema) map[string]member {
	out := map[string]member{}
	for name, property := range s.Properties {
		out[name] = memberOf(property, slices.Contains(s.Required, name))
	}
	return out
}

// Every operation is a tool and a REST operation naming it in x-mcp-tool,
// and both state the same inputs (names, descriptions, enums, types,
// required) and the same output members, as the generated schemas give them.
func TestOperationsAreTheSameOnBothTransports(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	build := buildinfo.Info{Version: "test"}
	rendered, err := NewREST(svc, build, nil).mount(http.NewServeMux()).OpenAPI().YAML()
	require.NoError(t, err)
	var doc openAPIDocument
	require.NoError(t, yaml.Unmarshal(rendered, &doc))

	operations := map[string]openAPIOperation{}
	for path, item := range doc.Paths {
		if !strings.HasPrefix(path, Prefix+"/") {
			continue // the probes
		}
		for _, op := range item {
			operations[op.Tool] = op
		}
	}
	tools := NewMCPServer(svc, build).ListTools()
	for name := range deprecatedTools {
		delete(tools, name)
	}
	require.ElementsMatch(t, slices.Collect(maps.Keys(tools)), slices.Collect(maps.Keys(operations)), "every operation on both transports")
	require.ElementsMatch(t, ToolNames(), slices.Collect(maps.Keys(tools)))

	for name, op := range operations {
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(tools[name].Tool)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), `"$ref"`, "the tool's schemas are self-contained")
			var listed struct {
				Input  jsonSchema `json:"inputSchema"`
				Output jsonSchema `json:"outputSchema"`
			}
			require.NoError(t, json.Unmarshal(encoded, &listed))

			overMCP, overREST := members(listed.Input), map[string]member{}
			for _, param := range op.Parameters {
				key := param.Name
				if renamed, ok := restNames[name][key]; ok {
					key = renamed
				}
				m := memberOf(param.Schema, param.Required)
				if m.Description == "" {
					m.Description = param.Description
				}
				overREST[key] = m
				if mcp, ok := overMCP[key]; ok && param.In == "path" {
					// A path segment is always required on REST.
					mcp.Required = true
					overMCP[key] = mcp
				}
			}
			if op.RequestBody != nil {
				maps.Copy(overREST, members(doc.resolve(op.RequestBody.Content["application/json"].Schema)))
			}
			require.Equal(t, overMCP, overREST, "inputs")

			var answer jsonSchema
			for _, status := range []string{"200", "202"} {
				if response, ok := op.Responses[status]; ok {
					answer = doc.resolve(response.Content["application/json"].Schema)
					break
				}
			}
			require.ElementsMatch(t, slices.Collect(maps.Keys(listed.Output.Properties)), slices.Collect(maps.Keys(answer.Properties)), "output members")
			require.ElementsMatch(t, listed.Output.Required, answer.Required, "required output members")
		})
	}
}
