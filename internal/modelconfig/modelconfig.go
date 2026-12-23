package modelconfig

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apiserver/pkg/authorization/authorizer"

	"github.com/giantswarm/mcp-toolkit/httpx"
	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/wiring"
)

// The annotations people and the platform set on a ModelConfig.
const (
	// DefaultAnnotation, set to "true" on exactly one ModelConfig of a
	// namespace, makes it the model an agent created there without one
	// takes (agent-platform-operator's DefaultModelConfigAnnotation).
	DefaultAnnotation = "agent-platform.giantswarm.io/is-default-model-config"
	// ManagedByLabel names the writer of a ModelConfig.
	ManagedByLabel = "app.kubernetes.io/managed-by"
)

// kagent's ModelConfig conditions.
const (
	conditionAccepted     = "Accepted"
	conditionResolvedRefs = "ResolvedRefs"
)

// ModelConfig is a kagent ModelConfig as list_models reports it for a place.
type ModelConfig struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
	// BaseURL is the address of a custom endpoint, without a credential
	// written into it.
	BaseURL string `json:"baseUrl,omitempty"`
	// ProjectID and Location are the Google project and location of a Vertex
	// AI model.
	ProjectID string `json:"projectID,omitempty"`
	Location  string `json:"location,omitempty"`
	// Accepted and ResolvedRefs mirror kagent's conditions, nil while
	// unreported. Message is the Accepted condition's.
	Accepted     *bool  `json:"accepted"`
	ResolvedRefs *bool  `json:"resolvedRefs"`
	Message      string `json:"message,omitempty"`
	ManagedBy    string `json:"managedBy,omitempty"`
	// Default is the namespace's default model: the one ModelConfig carrying
	// DefaultAnnotation; false for all when several carry it.
	Default     bool   `json:"default"`
	DisplayName string `json:"displayName,omitempty"`
	// Subscription: the model runs on the ChatGPT subscription of the
	// person whose agent uses it and has no key (IsSubscription). Read from
	// the spec, never the name.
	Subscription bool `json:"subscription,omitempty"`
	// MaxTokens is the provider block's token limit, 0 when unset.
	MaxTokens int64 `json:"maxTokens,omitempty"`
	// PromptCaching is the provider block's promptCaching, nil for a
	// provider without the setting; CacheTTL is given while it is on.
	PromptCaching *bool  `json:"promptCaching,omitempty"`
	CacheTTL      string `json:"cacheTTL,omitempty"`
	// CredentialSecret and CredentialKey name the Secret and its key holding
	// the model's API key; the Secret is never read.
	CredentialSecret string `json:"credentialSecret,omitempty"`
	CredentialKey    string `json:"credentialKey,omitempty"`
	// Permissions are what the caller may do with this ModelConfig.
	Permissions *ModelConfigPermissions `json:"permissions,omitempty"`
	// ETag is the ModelConfig's etag (ETag), for the etag of the writes that
	// change it.
	ETag string `json:"etag,omitempty"`
}

// ModelConfigPermissions says what the caller may do with a ModelConfig, each
// asked as the caller for the verb on modelconfigs in its namespace. Nil
// means not known: the review failed. A hint only: the write decides.
type ModelConfigPermissions struct {
	UpdateModelConfig *bool `json:"updateModelConfig,omitempty"`
	DeleteModelConfig *bool `json:"deleteModelConfig,omitempty"`
}

// PlacePermissions says what the caller may do in a place.
type PlacePermissions struct {
	CreateModelConfigs *bool `json:"createModelConfigs,omitempty"`
}

// List is a place's ModelConfigs.
type List struct {
	Namespace    string            `json:"namespace"`
	ModelConfigs []ModelConfig     `json:"modelConfigs"`
	Permissions  *PlacePermissions `json:"permissions,omitempty"`
}

// ListModelConfigs lists the ModelConfigs of p as the caller, sorted by
// name, with what the caller may do.
func (s *Service) ListModelConfigs(ctx context.Context, p *Place) (*List, error) {
	list, err := p.caller.Dynamic.Resource(s.gvr()).Namespace(p.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, kubeError(err, "list ModelConfigs in "+p.Namespace)
	}
	marked := markedDefaults(list.Items)
	out := &List{Namespace: p.Namespace, ModelConfigs: make([]ModelConfig, 0, len(list.Items))}
	for i := range list.Items {
		mc := view(&list.Items[i])
		mc.Default = len(marked) == 1 && mc.Name == marked[0]
		out.ModelConfigs = append(out.ModelConfigs, mc)
	}
	sort.Slice(out.ModelConfigs, func(i, j int) bool { return out.ModelConfigs[i].Name < out.ModelConfigs[j].Name })

	// One review per verb for the namespace: RBAC on ModelConfigs is granted
	// per namespace, not per name.
	authz := p.caller.Authorizer()
	create := s.may(ctx, authz, p.Namespace, "create", "")
	out.Permissions = &PlacePermissions{CreateModelConfigs: create}
	if len(out.ModelConfigs) > 0 {
		perms := s.modelPermissions(ctx, authz, p.Namespace, "")
		for i := range out.ModelConfigs {
			out.ModelConfigs[i].Permissions = perms
		}
	}
	return out, nil
}

// may asks the caller's authorizer for verb on modelconfigs in ns; nil when
// the review failed.
func (s *Service) modelPermissions(ctx context.Context, authz authorizer.Authorizer, namespace, name string) *ModelConfigPermissions {
	return &ModelConfigPermissions{
		UpdateModelConfig: s.may(ctx, authz, namespace, "update", name),
		DeleteModelConfig: s.may(ctx, authz, namespace, "delete", name),
	}
}

func (s *Service) may(ctx context.Context, authz authorizer.Authorizer, ns, verb, name string) *bool {
	gvr := s.gvr()
	decision, _, err := authz.Authorize(ctx, authorizer.AttributesRecord{
		Namespace: ns, Verb: verb, Name: name, APIGroup: gvr.Group, Resource: gvr.Resource, ResourceRequest: true,
	})
	allowed := decision == authorizer.DecisionAllow
	if err != nil && !allowed {
		return nil
	}
	return &allowed
}

// view reads a ModelConfig's fields; Default is the caller's to set.
func view(item *unstructured.Unstructured) ModelConfig {
	mc := ModelConfig{Name: item.GetName(), Namespace: item.GetNamespace()}
	mc.Provider, _, _ = unstructured.NestedString(item.Object, "spec", "provider")
	mc.Model, _, _ = unstructured.NestedString(item.Object, "spec", "model")
	if mc.CredentialSecret, _, _ = unstructured.NestedString(item.Object, "spec", "apiKeySecret"); mc.CredentialSecret != "" {
		mc.CredentialKey, _, _ = unstructured.NestedString(item.Object, "spec", "apiKeySecretKey")
	}
	mc.BaseURL = httpx.RedactEndpointURL(endpointURL(item))
	mc.ProjectID, mc.Location = vertexAIFields(item)
	conds, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	mc.Accepted, mc.Message = condition(conds, conditionAccepted)
	mc.ResolvedRefs, _ = condition(conds, conditionResolvedRefs)
	mc.ManagedBy = modelManagedBy(item)
	mc.DisplayName = toolkitk8s.DisplayName(item)
	mc.ETag = ETag(item)
	mc.Subscription = IsSubscription(item)
	settings(item, &mc)
	return mc
}

// ETag is a ModelConfig's etag, as get_model and list_models answer it and
// update_model, set_default_model and replace_model_key check it: its uid
// and generation, which track the spec, and its display name and default
// mark, which do not raise the generation. A ModelConfig with neither has
// k8s.ETag's etag of its uid and generation alone.
func ETag(item *unstructured.Unstructured) string {
	name, marked := toolkitk8s.DisplayName(item), item.GetAnnotations()[DefaultAnnotation] == "true"
	if name == "" && !marked {
		return toolkitk8s.ETag(item)
	}
	return toolkitk8s.ETag(item, name, strconv.FormatBool(marked))
}

// checkETag refuses a write whose etag is not the stored ModelConfig's
// (ETag) as a conflict. An empty etag is no check.
func (s *Service) checkETag(place *Place, stored *unstructured.Unstructured, etag string) error {
	if err := toolkitk8s.CheckETagValue(s.gvr().GroupResource(), stored.GetName(), ETag(stored), etag); err != nil {
		return fmt.Errorf("%w: ModelConfig %s/%s has changed since you read it (etag is not its etag now): read it again with get_model and make your change on what it holds now", backend.ErrConflict, place.Namespace, stored.GetName())
	}
	return nil
}

func modelManagedBy(item *unstructured.Unstructured) string {
	annotations := item.GetAnnotations()
	if annotations["meta.helm.sh/release-name"] != "" && annotations["meta.helm.sh/release-namespace"] != "" {
		return "Helm"
	}
	labels := item.GetLabels()
	if labels["kustomize.toolkit.fluxcd.io/name"] != "" && labels["kustomize.toolkit.fluxcd.io/namespace"] != "" {
		return "Flux"
	}
	return labels[ManagedByLabel]
}

// ChatGPTCodexBaseURL is the ChatGPT Codex backend a subscription model calls,
// the one kagent's chatgptOAuth credential type called without a baseUrl.
const ChatGPTCodexBaseURL = "https://chatgpt.com/backend-api/codex"

// chatGPTOrigin is the origin of ChatGPTCodexBaseURL: a keyless model there
// runs on the ChatGPT login the EgressPolicy of that origin carries.
const chatGPTOrigin = "https://chatgpt.com"

// IsSubscription reports whether a ModelConfig runs on a person's ChatGPT
// subscription, from its shape alone: an OpenAI model on the responses API
// without a key of its own, either with credentialType chatgptOAuth and no
// baseUrl, or with no credentialType and a baseUrl on chatGPTOrigin.
func IsSubscription(item *unstructured.Unstructured) bool {
	spec, _, _ := unstructured.NestedMap(item.Object, "spec")
	provider, _, _ := unstructured.NestedString(spec, "provider")
	apiFormat, _, _ := unstructured.NestedString(spec, "openAI", "apiFormat")
	secret, _, _ := unstructured.NestedString(spec, "apiKeySecret")
	if !strings.EqualFold(provider, "OpenAI") || apiFormat != "responses" || secret != "" {
		return false
	}
	if _, set := spec["actorJwt"]; set {
		return false
	}
	if passthrough, _, _ := unstructured.NestedBool(spec, "tokenPassthrough"); passthrough {
		return false
	}
	baseURL, _, _ := unstructured.NestedString(spec, "openAI", "baseUrl")
	credentialType, hasCredentialType, _ := unstructured.NestedString(spec, "openAI", "credentialType")
	if hasCredentialType {
		return credentialType == wiring.ChatGPTLoginCredentialType && baseURL == ""
	}
	return origin(baseURL) == chatGPTOrigin
}

var defaultPorts = map[string]string{"https": "443", "http": "80"}

// origin is rawURL's scheme and lowercased host, without the scheme's
// default port; empty for a URL without both.
func origin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != defaultPorts[u.Scheme] {
		host = net.JoinHostPort(host, port)
	}
	return u.Scheme + "://" + host
}

// condition is the status and, for a set one, the message of the condition
// of type t; nil while unreported.
func condition(conds []any, t string) (*bool, string) {
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] != t {
			continue
		}
		status, _ := m["status"].(string)
		var v bool
		switch status {
		case "True":
			v = true
		case "False":
		default:
			return nil, ""
		}
		msg, _ := m["message"].(string)
		return &v, msg
	}
	return nil, ""
}

// markedDefaults are the names of the ModelConfigs carrying DefaultAnnotation.
func markedDefaults(items []unstructured.Unstructured) []string {
	var out []string
	for i := range items {
		if items[i].GetAnnotations()[DefaultAnnotation] == "true" {
			out = append(out, items[i].GetName())
		}
	}
	return out
}

func kubeError(err error, what string) error {
	switch {
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%s: %w", what, err)
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: %s: %v", backend.ErrForbidden, what, err)
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%w: %s: %v", backend.ErrNotFound, what, err)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return fmt.Errorf("%w: %s: %v", backend.ErrInvalid, what, err)
	case apierrors.IsAlreadyExists(err):
		return fmt.Errorf("%w: %s: %v", backend.ErrAlreadyExists, what, err)
	case apierrors.IsConflict(err):
		return fmt.Errorf("%w: %s: %v", backend.ErrConflict, what, err)
	default:
		return fmt.Errorf("%w: %s: %v", backend.ErrUnavailable, what, err)
	}
}
