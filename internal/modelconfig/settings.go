package modelconfig

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/model-manager/internal/backend"
)

// settingsBlock says where kagent's ModelConfig keeps a provider's settings:
// the key of its spec block, whether that block has promptCaching and
// cacheTTL, and maxTokens, its field for a custom endpoint's address, and
// whether it has the projectID and location of Vertex AI.
type settingsBlock struct {
	Key       string
	Caching   bool
	MaxTokens bool
	Endpoint  string
	VertexAI  bool
}

func writeModelSettings(object *unstructured.Unstructured, changes ModelChanges) error {
	provider, _, _ := unstructured.NestedString(object.Object, "spec", "provider")
	block := settingsBlocks[strings.ToLower(provider)]
	if changes.MaxTokens != nil {
		switch {
		case !block.MaxTokens || *changes.MaxTokens < 0:
			return fmt.Errorf("%w: maxTokens requires a supported provider and a non-negative value", backend.ErrInvalid)
		case *changes.MaxTokens == 0:
			unstructured.RemoveNestedField(object.Object, "spec", block.Key, "maxTokens")
		default:
			if err := unstructured.SetNestedField(object.Object, *changes.MaxTokens, "spec", block.Key, "maxTokens"); err != nil {
				return err
			}
		}
	}
	if changes.PromptCaching != nil || changes.CacheTTL != nil {
		if !block.Caching {
			return fmt.Errorf("%w: the provider does not support prompt caching settings", backend.ErrInvalid)
		}
	}
	if changes.PromptCaching != nil {
		if err := unstructured.SetNestedField(object.Object, *changes.PromptCaching, "spec", block.Key, "promptCaching"); err != nil {
			return err
		}
	}
	if changes.CacheTTL != nil {
		if *changes.CacheTTL == "" {
			unstructured.RemoveNestedField(object.Object, "spec", block.Key, "cacheTTL")
		} else {
			return unstructured.SetNestedField(object.Object, *changes.CacheTTL, "spec", block.Key, "cacheTTL")
		}
	}
	return nil
}

var settingsBlocks = map[string]settingsBlock{
	"anthropic":         {Key: "anthropic", Caching: true, MaxTokens: true, Endpoint: "baseUrl"},
	"bedrock":           {Key: "bedrock", Caching: true},
	"anthropicvertexai": {Key: "anthropicVertexAI", MaxTokens: true, VertexAI: true},
	"geminivertexai":    {Key: "geminiVertexAI", VertexAI: true},
	"azureopenai":       {Key: "azureOpenAI", MaxTokens: true},
	"ollama":            {Key: "ollama", Endpoint: "host"},
	"mistral":           {Key: "mistral", MaxTokens: true},
	"openai":            {Key: "openAI", MaxTokens: true, Endpoint: "baseUrl"},
}

// settings reads the token limit and the prompt caching of a ModelConfig.
// PromptCaching stays nil for a provider whose block has no such field;
// unset on one that has it, it is false, kagent's default.
func settings(item *unstructured.Unstructured, mc *ModelConfig) {
	block, ok := settingsBlocks[strings.ToLower(mc.Provider)]
	if !ok {
		return
	}
	spec, _, _ := unstructured.NestedMap(item.Object, "spec", block.Key)
	if block.MaxTokens {
		mc.MaxTokens = intValue(spec["maxTokens"])
	}
	if block.Caching {
		caching, _ := spec["promptCaching"].(bool)
		mc.PromptCaching = &caching
		if caching {
			mc.CacheTTL, _ = spec["cacheTTL"].(string)
		}
	}
}

// intValue is a JSON number of an unstructured object: the API server's
// decoder gives int64, a YAML or test object may give another type.
func intValue(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}
