package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/openapi"
)

// schemaTTL is how long an answer about the served ModelConfig schema holds:
// a kagent upgrade that adds a field reaches the ModelConfigs within it,
// without a restart of model-manager.
const schemaTTL = time.Minute

// ChatGPTLoginCredentialType is the spec.openAI.credentialType of a
// ModelConfig on the person's ChatGPT login, on a kagent whose ModelConfig
// schema admits it (ServesChatGPTLogin).
const ChatGPTLoginCredentialType = "chatgptOAuth" // #nosec G101 -- a credential type name, not a credential

// errVersionNotServed is the OpenAPI v3 document's miss of the group version
// in use: the version is no longer served.
var errVersionNotServed = errors.New("version not served")

// servedSchema answers which fields the ModelConfig schema the apiserver
// serves has, from the OpenAPI v3 document it publishes for the ModelConfig
// group version. The apiserver prunes a field its CRD lacks from every write,
// so such a field is left out of the write, and out of the comparison that
// decides a re-wire, which would otherwise re-wire on every pass. The
// document is readable by every authenticated identity (system:discovery),
// so the ServiceAccount reads it in every mode.
type servedSchema struct {
	client openapi.ClientWithContext
	gv     schema.GroupVersion
	now    func() time.Time

	mu      sync.Mutex
	fields  *servedFields
	fetched time.Time
}

// servedFields are the answers read from the served ModelConfig schema.
type servedFields struct {
	// ollama holds the property names of spec.ollama.
	ollama map[string]bool
	// chatGPTLogin: spec.openAI.credentialType admits chatgptOAuth, the
	// person's ChatGPT login of the kagent 1.x line.
	chatGPTLogin bool
}

// schemaNode is the part of an OpenAPI v3 schema the lookup walks.
type schemaNode struct {
	Properties map[string]schemaNode `json:"properties"`
	Enum       []any                 `json:"enum"`
	GVK        []struct {
		Group   string `json:"group"`
		Version string `json:"version"`
		Kind    string `json:"kind"`
	} `json:"x-kubernetes-group-version-kind"`
}

// served returns what the served ModelConfig schema has, read again once
// schemaTTL old.
func (s *servedSchema) served(ctx context.Context) (*servedFields, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fields != nil && s.now().Sub(s.fetched) < schemaTTL {
		return s.fields, nil
	}
	fields, err := s.fetch(ctx)
	if err != nil {
		return nil, err
	}
	s.fields, s.fetched = fields, s.now()
	return fields, nil
}

// ollamaFields returns the property names of spec.ollama in the served
// ModelConfig schema.
func (s *servedSchema) ollamaFields(ctx context.Context) (map[string]bool, error) {
	fields, err := s.served(ctx)
	if err != nil {
		return nil, err
	}
	return fields.ollama, nil
}

// chatGPTLogin reports whether the served ModelConfig schema admits
// spec.openAI.credentialType chatgptOAuth.
func (s *servedSchema) chatGPTLogin(ctx context.Context) (bool, error) {
	fields, err := s.served(ctx)
	if err != nil {
		return false, err
	}
	return fields.chatGPTLogin, nil
}

func (s *servedSchema) fetch(ctx context.Context) (*servedFields, error) {
	gv := s.gv.String()
	paths, err := s.client.PathsWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the apiserver's OpenAPI v3 paths: %w", err)
	}
	p, ok := paths["apis/"+gv]
	if !ok {
		return nil, fmt.Errorf("the apiserver publishes no OpenAPI v3 schema for %s (is kagent installed?): %w", gv, errVersionNotServed)
	}
	raw, err := p.SchemaWithContext(ctx, runtime.ContentTypeJSON)
	if err != nil {
		return nil, fmt.Errorf("read the OpenAPI v3 schema of %s: %w", gv, err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]schemaNode `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode the OpenAPI v3 schema of %s: %w", gv, err)
	}
	for _, sch := range doc.Components.Schemas {
		for _, k := range sch.GVK {
			if k.Group != s.gv.Group || k.Version != s.gv.Version || k.Kind != "ModelConfig" {
				continue
			}
			spec := sch.Properties["spec"]
			fields := &servedFields{ollama: map[string]bool{}}
			for name := range spec.Properties["ollama"].Properties {
				fields.ollama[name] = true
			}
			fields.chatGPTLogin = slices.Contains(spec.Properties["openAI"].Properties["credentialType"].Enum, any(ChatGPTLoginCredentialType))
			return fields, nil
		}
	}
	return nil, fmt.Errorf("the OpenAPI v3 schema of %s has no ModelConfig", gv)
}
