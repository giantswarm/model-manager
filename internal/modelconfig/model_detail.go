package modelconfig

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/wiring"
)

type AgentModel struct {
	Name          string                  `json:"name"`
	Namespace     string                  `json:"namespace"`
	DisplayName   string                  `json:"displayName,omitempty"`
	ManagedBy     string                  `json:"managedBy,omitempty"`
	Provider      string                  `json:"provider,omitempty"`
	Model         string                  `json:"model,omitempty"`
	BaseURL       string                  `json:"baseUrl,omitempty" doc:"Address of a custom endpoint, with any credential in it redacted. Absent for the provider's own"`
	ProjectID     string                  `json:"projectID,omitempty" doc:"Google Cloud project ID used for Vertex AI"`
	Location      string                  `json:"location,omitempty" doc:"Configured Vertex AI endpoint location"`
	Subscription  bool                    `json:"subscription,omitempty"`
	Default       bool                    `json:"default,omitempty"`
	KeyState      string                  `json:"keyState"`
	MaxTokens     int64                   `json:"maxTokens,omitempty"`
	PromptCaching *bool                   `json:"promptCaching,omitempty"`
	CacheTTL      string                  `json:"cacheTTL,omitempty"`
	Accepted      *bool                   `json:"accepted"`
	Ready         bool                    `json:"ready"`
	Message       string                  `json:"message"`
	Permissions   *ModelConfigPermissions `json:"permissions,omitempty"`
	// ETag is the stored ModelConfig's etag, for the etag of update_model,
	// set_default_model and replace_model_key. A
	// write's answer leaves it out unless the write took place: a dry run's or
	// a commit's object is not the stored one.
	ETag string `json:"etag,omitempty" doc:"Send it back as the etag of update_model, set_default_model or replace_model_key to refuse the write when the model changed since; left out of a dry run's or a commit's answer"`
}

type ModelDetail struct {
	AgentModel
	ServingStatus string `json:"servingStatus"`
}

type AgentModels struct {
	Namespace   string            `json:"namespace"`
	Models      []AgentModel      `json:"models"`
	Permissions *PlacePermissions `json:"permissions,omitempty"`
}

func (s *Service) ListAgentModels(ctx context.Context, place *Place) (*AgentModels, error) {
	list, err := s.ListModelConfigs(ctx, place)
	if err != nil {
		return nil, err
	}
	models := make([]AgentModel, 0, len(list.ModelConfigs))
	for _, config := range list.ModelConfigs {
		models = append(models, agentModel(config))
	}
	return &AgentModels{Namespace: list.Namespace, Models: models, Permissions: list.Permissions}, nil
}

type ServingStatus interface {
	ServingStatus(ctx context.Context, backendName, name, model, endpoint string) string
}

func (s *Service) GetModel(ctx context.Context, place *Place, name string, servers ServingStatus) (*ModelDetail, error) {
	if problems := validation.IsDNS1123Subdomain(name); len(problems) != 0 {
		return nil, fmt.Errorf("%w: invalid model name: %s", backend.ErrInvalid, strings.Join(problems, "; "))
	}
	object, err := place.caller.Dynamic.Resource(s.gvr()).Namespace(place.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, kubeError(err, "get ModelConfig "+place.Namespace+"/"+name)
	}

	config := view(object)
	config.Permissions = s.modelPermissions(ctx, place.caller.Authorizer(), place.Namespace, name)
	detail := &ModelDetail{AgentModel: agentModel(config), ServingStatus: backend.ServingUnknown}
	if endpoint, _, _ := unstructured.NestedString(object.Object, "spec", "openAI", "baseUrl"); endpoint != "" {
		detail.ServingStatus = servers.ServingStatus(ctx, object.GetLabels()[wiring.BackendLabel], config.Name, config.Model, endpoint)
	}
	return detail, nil
}

func agentModel(config ModelConfig) AgentModel {
	model := AgentModel{
		Name: config.Name, Namespace: config.Namespace, DisplayName: config.DisplayName,
		ManagedBy: config.ManagedBy,
		Provider:  config.Provider, Model: config.Model, BaseURL: config.BaseURL, Subscription: config.Subscription,
		Default: config.Default, Accepted: config.Accepted, Permissions: config.Permissions, ETag: config.ETag,
		ProjectID: config.ProjectID, Location: config.Location, MaxTokens: config.MaxTokens, PromptCaching: config.PromptCaching, CacheTTL: config.CacheTTL,
	}
	switch {
	case config.Subscription, config.CredentialSecret == "" && worksWithoutKey(config.Provider, config.BaseURL):
		model.KeyState = "not_required"
	case config.CredentialSecret == "":
		model.KeyState = "unknown"
	case config.ResolvedRefs == nil:
		model.KeyState = "configured"
	case *config.ResolvedRefs:
		model.KeyState = "resolved"
	default:
		model.KeyState = "unresolved"
	}
	switch {
	case config.Accepted == nil:
		model.Message = "Configuration acceptance is unknown"
	case !*config.Accepted:
		model.Message = "Configuration was rejected"
	case config.ResolvedRefs != nil && !*config.ResolvedRefs:
		model.Message = "Configuration references are unresolved"
	default:
		model.Ready = true
		model.Message = "Configuration accepted"
	}
	return model
}
