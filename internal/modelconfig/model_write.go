package modelconfig

import (
	"context"
	"fmt"
	"strings"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/wiring"
)

type ModelSecretRef struct {
	Name string `json:"name" doc:"Name of an existing credential Secret in the model's namespace"`
	Key  string `json:"key" doc:"Key in the existing Secret"`
}

type ModelChanges struct {
	// First: the requestId credential-api gets for a key form is a digest of
	// CreateModel's JSON, so the order of its fields is part of it.
	Location      *string         `json:"location,omitempty" doc:"Vertex AI only: a region such as europe-west1, the us or eu multi-region, or global, with no guarantee of where requests run. Checked for syntax only"`
	Model         *string         `json:"model,omitempty" doc:"Provider's model identifier"`
	DisplayName   *string         `json:"displayName,omitempty" doc:"Display name, trimmed. Empty or blank removes it"`
	MaxTokens     *int64          `json:"maxTokens,omitempty" minimum:"0" doc:"Maximum output tokens. Zero uses the provider default"`
	PromptCaching *bool           `json:"promptCaching,omitempty" doc:"Enable prompt caching on a provider that supports it"`
	CacheTTL      *string         `json:"cacheTTL,omitempty" doc:"Prompt cache lifetime. Empty removes the override"`
	Credential    *ModelSecretRef `json:"credential,omitempty" doc:"Existing Secret reference. Omit to keep the current reference on update"`
	BaseURL       *string         `json:"baseUrl,omitempty" doc:"Custom endpoint of an installation model (OpenAI, Anthropic, Ollama). Empty removes it. With a stored key, change it through replace_model_key"`
	NoCredential  bool            `json:"noCredential,omitempty" doc:"The endpoint takes no key: an installation model of Ollama, or of OpenAI with a baseUrl. Removes the reference to a stored key"`
}

type CreateModel struct {
	RequestID    string `json:"requestId,omitempty" maxLength:"128" doc:"Request a secure form to enter a new key. Repeat the same model request with this ID after saving the key"`
	Name         string `json:"name" doc:"ModelConfig name"`
	Provider     string `json:"provider" doc:"Kagent ModelConfig provider, such as Anthropic or OpenAI"`
	Subscription bool   `json:"subscription,omitempty" doc:"Use the session owner's ChatGPT subscription with OpenAI"`
	ProjectID    string `json:"projectID,omitempty" doc:"Google Cloud project ID, required with location for Vertex AI. For the Anthropic Vertex AI Claude harness, service-account project_id must match"`
	ModelChanges
}

type ModelWriteOptions struct {
	Mode       string `json:"mode,omitempty" enum:"apply,commit" default:"apply" doc:"Apply directly or propose the change in Git"`
	DryRun     bool   `json:"dryRun,omitempty" doc:"Check the change without writing"`
	Repository string `json:"repository,omitempty" doc:"mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found"`
	Branch     string `json:"branch,omitempty" doc:"mode commit: the base branch of repository"`
	Path       string `json:"path,omitempty" doc:"mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/"`
}

// target is the explicit commit target of the write.
func (o ModelWriteOptions) target() gitops.Target {
	return gitops.Target{Repository: o.Repository, Branch: o.Branch, Path: o.Path}
}

type ModelCreationResult struct {
	Model    *AgentModel    `json:"model,omitempty"`
	KeyInput *ModelKeyInput `json:"keyInput,omitempty"`
	Mode     string         `json:"mode"`
	DryRun   bool           `json:"dryRun"`
	Commit   *gitops.Result `json:"commit,omitempty"`
}

// KeyInputPage is the key form the creation waits on, nil when none.
func (r *ModelCreationResult) KeyInputPage() *ModelKeyInput { return r.KeyInput }

type ModelWriteResult struct {
	Model  AgentModel     `json:"model"`
	Mode   string         `json:"mode"`
	DryRun bool           `json:"dryRun"`
	Commit *gitops.Result `json:"commit,omitempty"`
}

const (
	modelModeApply  = "apply"
	modelModeCommit = "commit"
)

func modelWriteMode(mode string) (string, error) {
	switch mode {
	case "", modelModeApply:
		return modelModeApply, nil
	case modelModeCommit:
		return mode, nil
	default:
		return "", fmt.Errorf("%w: mode must be apply or commit", backend.ErrInvalid)
	}
}

func (s *Service) CreateModel(ctx context.Context, place *Place, request CreateModel, options ModelWriteOptions) (*ModelCreationResult, error) {
	mode, err := modelWriteMode(options.Mode)
	if err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Subdomain(request.Name)) != 0 || strings.TrimSpace(request.Provider) == "" || request.Model == nil || strings.TrimSpace(*request.Model) == "" {
		return nil, fmt.Errorf("%w: a valid name, provider and model identifier are required", backend.ErrInvalid)
	}
	if ptr.Deref(request.Location, "") == "" {
		request.Location = nil
	}
	if request.RequestID != "" {
		if request.Subscription || request.Credential != nil || request.NoCredential {
			return nil, fmt.Errorf("%w: new key entry requires a model without a subscription, existing credential reference or noCredential", backend.ErrInvalid)
		}
		return s.createModelWithNewKey(ctx, place, request, options, mode)
	}
	return s.createModel(ctx, place, request, options, mode, nil)
}

func (s *Service) createModel(ctx context.Context, place *Place, request CreateModel, options ModelWriteOptions, mode string, encryptedKey *gitops.EncryptedModelKey) (*ModelCreationResult, error) {
	if request.Subscription {
		if request.Provider != "OpenAI" || request.Credential != nil || request.NoCredential {
			return nil, fmt.Errorf("%w: a subscription model uses OpenAI without a credential reference or noCredential", backend.ErrInvalid)
		}
	} else if request.Credential == nil && !request.NoCredential {
		return nil, fmt.Errorf("%w: give an existing credential reference, or noCredential for an endpoint that takes no key", backend.ErrInvalid)
	}

	spec := map[string]any{"provider": request.Provider}
	if request.Subscription {
		openAI, err := s.subscriptionOpenAI(ctx)
		if err != nil {
			return nil, err
		}
		spec["openAI"] = openAI
	}
	object := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	object.SetAPIVersion(s.cfg.APIVersion())
	object.SetKind("ModelConfig")
	object.SetNamespace(place.Namespace)
	object.SetName(request.Name)
	object.SetLabels(map[string]string{ManagedByLabel: wiring.ManagedByValue})
	if err := applyModelChanges(object, place.Owner, request.ModelChanges); err != nil {
		return nil, err
	}
	if err := setVertexAIProjectID(object, request.ProjectID); err != nil {
		return nil, err
	}

	resource := place.caller.Dynamic.Resource(s.gvr()).Namespace(place.Namespace)
	create := metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict}
	if options.DryRun || mode == modelModeCommit {
		create.DryRun = []string{metav1.DryRunAll}
	}
	admitted, err := resource.Create(ctx, object, create)
	if err != nil {
		return nil, kubeError(err, "create ModelConfig "+place.Namespace+"/"+request.Name)
	}
	result := &ModelCreationResult{Mode: mode, DryRun: options.DryRun, Model: ptr.To(agentModel(view(admitted)))}
	if create.DryRun != nil {
		result.Model.ETag = ""
	}
	if mode == modelModeCommit {
		result.Commit, err = s.commitModelWrite(ctx, options, object, nil, nil, encryptedKey)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// UpdateModel changes the fields changes sends. A nonempty etag that is not
// the stored ModelConfig's (ETag) refuses the update as a conflict.
func (s *Service) UpdateModel(ctx context.Context, place *Place, name string, changes ModelChanges, etag string, options ModelWriteOptions) (*ModelWriteResult, error) {
	mode, err := modelWriteMode(options.Mode)
	if err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, fmt.Errorf("%w: invalid model name", backend.ErrInvalid)
	}
	resource := place.caller.Dynamic.Resource(s.gvr()).Namespace(place.Namespace)
	existing, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, kubeError(err, "get ModelConfig "+place.Namespace+"/"+name)
	}
	if err := requireEditableModel(existing); err != nil {
		return nil, err
	}
	if err := s.checkETag(place, existing, etag); err != nil {
		return nil, err
	}
	transform := func(object *unstructured.Unstructured) error {
		return applyModelChanges(object, place.Owner, changes)
	}
	desired := existing.DeepCopy()
	if err := transform(desired); err != nil {
		return nil, err
	}
	result := &ModelWriteResult{Mode: mode, DryRun: options.DryRun, Model: agentModel(view(desired))}
	if mode == modelModeCommit {
		result.Commit, err = s.commitModelWrite(ctx, options, desired, existing, func(source *unstructured.Unstructured) error {
			if err := transform(source); err != nil {
				return err
			}
			result.Model = agentModel(view(source))
			return nil
		}, nil)
		if err != nil {
			return nil, err
		}
		result.Model.ETag = ""
		return result, nil
	}

	owner, err := gitops.Applying(ctx, place.caller.Dynamic, existing)
	if err != nil {
		return nil, err
	}
	if err := gitops.RefuseSourced("ModelConfig", place.Namespace, name, owner); err != nil {
		return nil, err
	}
	update := metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict}
	if options.DryRun {
		update.DryRun = []string{metav1.DryRunAll}
	}
	admitted, err := resource.Update(ctx, desired, update)
	if err != nil {
		return nil, kubeError(err, "update ModelConfig "+place.Namespace+"/"+name)
	}
	result.Model = agentModel(view(admitted))
	if options.DryRun {
		result.Model.ETag = ""
	}
	return result, nil
}

func (s *Service) commitModelWrite(ctx context.Context, options ModelWriteOptions, desired, existing *unstructured.Unstructured, transform func(*unstructured.Unstructured) error, encryptedKey *gitops.EncryptedModelKey) (*gitops.Result, error) {
	if s.committer == nil {
		return nil, fmt.Errorf("%w: GitOps commit mode is not configured", backend.ErrUnsupported)
	}
	verb := "create"
	if existing != nil {
		verb = "update"
	}
	return s.committer.Commit(ctx, gitops.Request{
		Namespace: desired.GetNamespace(), Write: []*unstructured.Unstructured{desired}, Existing: existing,
		Target: options.target(), Verb: verb, Subject: desired.GetName(), Tool: verb + "_model", DryRun: options.DryRun,
		Summary:    fmt.Sprintf("Changes ModelConfig %s/%s", desired.GetNamespace(), desired.GetName()),
		ModelWrite: &gitops.ModelWrite{Transform: transform, EncryptedKey: encryptedKey},
	})
}

func requireEditableModel(object *unstructured.Unstructured) error {
	if modelManagedBy(object) == "Helm" {
		return fmt.Errorf("%w: ModelConfig %s/%s is managed by Helm. Change its owning Helm values", backend.ErrGitOpsOwned, object.GetNamespace(), object.GetName())
	}
	if object.GetLabels()[wiring.ManagedByLabel] == wiring.ManagedByValue && object.GetLabels()[wiring.BackendLabel] != "" {
		return fmt.Errorf("%w: ModelConfig %s/%s belongs to a serving backend. Use the model hosting tools", backend.ErrConflict, object.GetNamespace(), object.GetName())
	}
	return nil
}

func applyModelChanges(object *unstructured.Unstructured, owner organization.Owner, changes ModelChanges) error {
	if changes.Model != nil {
		if strings.TrimSpace(*changes.Model) == "" {
			return fmt.Errorf("%w: model identifier cannot be empty", backend.ErrInvalid)
		}
		if err := unstructured.SetNestedField(object.Object, *changes.Model, "spec", "model"); err != nil {
			return err
		}
	}
	toolkitk8s.SetDisplayName(object, changes.DisplayName)
	if err := setModelEndpoint(object, owner, changes); err != nil {
		return err
	}
	if err := setVertexAILocation(object, changes.Location); err != nil {
		return err
	}
	return writeModelSettings(object, changes)
}

// subscriptionOpenAI is the openAI block of a subscription model in the
// shape the served ModelConfig schema takes: credentialType chatgptOAuth
// where it admits it, else ChatGPTCodexBaseURL, whose origin's EgressPolicy
// carries the person's ChatGPT login.
func (s *Service) subscriptionOpenAI(ctx context.Context) (map[string]any, error) {
	if s.cfg.ChatGPTLogin == nil {
		return nil, fmt.Errorf("%w: subscription models need the served ModelConfig schema, which this model-manager does not read", backend.ErrUnavailable)
	}
	login, err := s.cfg.ChatGPTLogin(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: the shape of a subscription model depends on the served ModelConfig schema: %v", backend.ErrUnavailable, err)
	}
	if login {
		return map[string]any{"credentialType": wiring.ChatGPTLoginCredentialType, "apiFormat": "responses"}, nil
	}
	return map[string]any{"apiFormat": "responses", "baseUrl": ChatGPTCodexBaseURL}, nil
}

func setModelSecret(object *unstructured.Unstructured, owner organization.Owner, ref ModelSecretRef) error {
	if IsSubscription(object) {
		return fmt.Errorf("%w: a subscription model uses the session owner's ChatGPT connection", backend.ErrInvalid)
	}
	if len(validation.IsDNS1123Subdomain(ref.Name)) != 0 || len(validation.IsConfigMapKey(ref.Key)) != 0 {
		return fmt.Errorf("%w: give a valid credential Secret name and key", backend.ErrInvalid)
	}
	if owner.Organization != "" && !strings.HasPrefix(ref.Name, "tenant-credential-") {
		return fmt.Errorf("%w: an organization credential must name a tenant-credential- Secret", backend.ErrInvalid)
	}
	if err := unstructured.SetNestedField(object.Object, ref.Name, "spec", "apiKeySecret"); err != nil {
		return err
	}
	return unstructured.SetNestedField(object.Object, ref.Key, "spec", "apiKeySecretKey")
}
