package organizations

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// settingsBlock says where kagent's ModelConfig keeps a provider's settings:
// the key of its spec block, and whether that block has promptCaching and
// cacheTTL, and maxTokens.
type settingsBlock struct {
	Key       string
	Caching   bool
	MaxTokens bool
}

var settingsBlocks = map[string]settingsBlock{
	"anthropic":         {Key: "anthropic", Caching: true, MaxTokens: true},
	"bedrock":           {Key: "bedrock", Caching: true},
	"anthropicvertexai": {Key: "anthropicVertexAI", MaxTokens: true},
	"azureopenai":       {Key: "azureOpenAI", MaxTokens: true},
	"mistral":           {Key: "mistral", MaxTokens: true},
	"openai":            {Key: "openAI", MaxTokens: true},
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
