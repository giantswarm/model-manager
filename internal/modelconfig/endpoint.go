package modelconfig

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/k8s/organization"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/wiring"
)

// identityFields are the spec fields with which kagent sends the identity of
// the person or the agent to the endpoint instead of a stored key.
var identityFields = []string{"apiKeyPassthrough", "tokenPassthrough", "actorJwt"}

// setModelEndpoint applies the credential and the address of changes. A stored
// key never follows the model to another address: whoever may edit a
// ModelConfig need not be able to read its Secret.
func setModelEndpoint(object *unstructured.Unstructured, owner organization.Owner, changes ModelChanges) error {
	if owner.Organization != "" && (changes.BaseURL != nil || changes.NoCredential) {
		return fmt.Errorf("%w: baseUrl and noCredential are for installation models: an organization's models go through the platform's gateway", backend.ErrInvalid)
	}
	if changes.Credential != nil && changes.NoCredential {
		return fmt.Errorf("%w: give a credential or noCredential, not both", backend.ErrInvalid)
	}
	storedKey, storedURL := secretRef(object), endpointURL(object)

	if changes.Credential != nil {
		if err := setModelSecret(object, owner, *changes.Credential); err != nil {
			return err
		}
	}
	if changes.BaseURL != nil {
		if err := setEndpointURL(object, *changes.BaseURL); err != nil {
			return err
		}
	}
	if changes.NoCredential {
		unstructured.RemoveNestedField(object.Object, "spec", "apiKeySecret")
		unstructured.RemoveNestedField(object.Object, "spec", "apiKeySecretKey")
	}

	key, address := secretRef(object), endpointURL(object)
	if address != storedURL {
		if sendsIdentity(object) {
			return fmt.Errorf("%w: this model sends the caller's identity to its endpoint, so its baseUrl cannot be changed", backend.ErrInvalid)
		}
		if storedKey.Name != "" && key == storedKey {
			return fmt.Errorf("%w: a new baseUrl needs a new key, or the stored one is sent to the new address: use replace_model_key with baseUrl, or give another credential", backend.ErrInvalid)
		}
	}
	if address != storedURL && key.Name != "" && strings.HasPrefix(strings.ToLower(address), "http:") {
		return fmt.Errorf("%w: a model with a key needs an https baseUrl, or the key is sent unencrypted", backend.ErrInvalid)
	}
	if (changes.NoCredential || changes.BaseURL != nil) && key.Name == "" && !worksWithoutKey(provider(object), address) {
		return fmt.Errorf("%w: only Ollama, or OpenAI with a baseUrl, works without a key", backend.ErrInvalid)
	}
	return nil
}

func setEndpointURL(object *unstructured.Unstructured, raw string) error {
	if credentialType, _, _ := unstructured.NestedString(object.Object, "spec", "openAI", "credentialType"); credentialType == wiring.ChatGPTLoginCredentialType || IsSubscription(object) {
		return fmt.Errorf("%w: a subscription model takes no baseUrl: it would receive the person's ChatGPT login", backend.ErrInvalid)
	}
	block := settingsBlocks[strings.ToLower(provider(object))]
	if block.Endpoint == "" {
		return fmt.Errorf("%w: baseUrl is for OpenAI, Anthropic and Ollama", backend.ErrInvalid)
	}
	if raw == "" {
		unstructured.RemoveNestedField(object.Object, "spec", block.Key, block.Endpoint)
		return nil
	}
	if err := httpx.ValidateEndpointURL(raw); err != nil {
		return fmt.Errorf("%w: baseUrl %w", backend.ErrInvalid, err)
	}
	return unstructured.SetNestedField(object.Object, raw, "spec", block.Key, block.Endpoint)
}

// worksWithoutKey reports whether kagent calls the provider without a key.
// Its other providers fail to start, or fall back to the identity of the node.
func worksWithoutKey(provider, address string) bool {
	return strings.EqualFold(provider, "Ollama") || strings.EqualFold(provider, "OpenAI") && address != ""
}

func sendsIdentity(object *unstructured.Unstructured) bool {
	for _, field := range identityFields {
		value, found, _ := unstructured.NestedFieldNoCopy(object.Object, "spec", field)
		if found && value != nil && value != false {
			return true
		}
	}
	return false
}

func provider(object *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(object.Object, "spec", "provider")
	return name
}

func secretRef(object *unstructured.Unstructured) ModelSecretRef {
	name, _, _ := unstructured.NestedString(object.Object, "spec", "apiKeySecret")
	key, _, _ := unstructured.NestedString(object.Object, "spec", "apiKeySecretKey")
	return ModelSecretRef{Name: name, Key: key}
}

// endpointURL is the address the ModelConfig stores, "" for the provider's own.
func endpointURL(object *unstructured.Unstructured) string {
	block := settingsBlocks[strings.ToLower(provider(object))]
	if block.Endpoint == "" {
		return ""
	}
	address, _, _ := unstructured.NestedString(object.Object, "spec", block.Key, block.Endpoint)
	return address
}

// keyDestination names the host a key is sent to, for the text of the form
// the person enters it in; "" for the provider's own address.
func keyDestination(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return ", which is sent to " + parsed.Host
}
