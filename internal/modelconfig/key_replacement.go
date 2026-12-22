package modelconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/credential-api/client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

type ModelKeyReplacementResult struct {
	Model    *AgentModel    `json:"model,omitempty"`
	KeyInput *ModelKeyInput `json:"keyInput,omitempty"`
	Mode     string         `json:"mode"`
	DryRun   bool           `json:"dryRun"`
	Commit   *gitops.Result `json:"commit,omitempty"`
}

// KeyInputPage is the key form the replacement waits on, nil when none.
func (r *ModelKeyReplacementResult) KeyInputPage() *ModelKeyInput { return r.KeyInput }

// ReplaceKey asks for a new key for one model.
type ReplaceKey struct {
	Name            string  `json:"name" doc:"Name of the existing ModelConfig whose key to replace"`
	NewKeyRequestID string  `json:"newKeyRequestId" maxLength:"128" doc:"Request ID for the key entry form. Repeat the same ID after saving the key"`
	BaseURL         *string `json:"baseUrl,omitempty" doc:"New address of an installation model's custom endpoint, changed together with the key. Empty returns to the provider's own. Omit to keep the address"`
	ETag            string  `json:"etag,omitempty" doc:"The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model"`
}

// ReplaceModelKey enters a new key for a model. A BaseURL moves the model to
// that address in the same write, so no key reaches an address it was not
// entered for.
func (s *Service) ReplaceModelKey(ctx context.Context, place *Place, request ReplaceKey, options ModelWriteOptions) (*ModelKeyReplacementResult, error) {
	name, requestID, baseURL := request.Name, request.NewKeyRequestID, request.BaseURL
	mode, err := modelWriteMode(options.Mode)
	if err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Subdomain(name)) != 0 || len(requestID) > 128 || strings.TrimSpace(requestID) == "" {
		return nil, fmt.Errorf("%w: give a valid model name and a nonempty newKeyRequestId of at most 128 bytes", backend.ErrInvalid)
	}
	if s.cfg.CredentialAPI == nil {
		return nil, fmt.Errorf("%w: model key replacement requires credential-api", backend.ErrUnsupported)
	}
	person, clientID, err := credentialPerson(ctx)
	if err != nil {
		return nil, err
	}
	resource := place.caller.Dynamic.Resource(s.gvr()).Namespace(place.Namespace)
	existing, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, kubeError(err, "get ModelConfig "+place.Namespace+"/"+name)
	}
	if err := requireEditableModel(existing); err != nil {
		return nil, err
	}
	if err := s.checkETag(place, existing, request.ETag); err != nil {
		return nil, err
	}
	current := view(existing)
	if current.Subscription || current.CredentialSecret == "" {
		return nil, fmt.Errorf("%w: this model has no API key reference to replace", backend.ErrInvalid)
	}

	var target gitops.ModelKeyTarget
	if mode == modelModeCommit {
		if s.committer == nil {
			return nil, fmt.Errorf("%w: GitOps commit mode is not configured", backend.ErrUnsupported)
		}
		target, err = s.committer.ModelKeyTarget(ctx, place.Namespace, modelKeyGenerateName+"aaaaa", existing, options.target())
		if err != nil {
			return nil, err
		}
		slices.Sort(target.Recipients)
	} else {
		owner, err := gitops.Applying(ctx, place.caller.Dynamic, existing)
		if err != nil {
			return nil, err
		}
		if err := gitops.RefuseSourced("ModelConfig", place.Namespace, name, owner); err != nil {
			return nil, err
		}
	}

	key, field := modelKeyField(current.Provider)
	reference := ModelSecretRef{Name: modelKeyGenerateName + "pending", Key: key}
	result := &ModelKeyReplacementResult{Mode: mode, DryRun: options.DryRun}
	write := func(reference ModelSecretRef, dryRun bool, encrypted *gitops.EncryptedModelKey) error {
		change := func(object *unstructured.Unstructured) error {
			config := view(object)
			if config.Provider != current.Provider || config.CredentialSecret != current.CredentialSecret || config.CredentialKey != current.CredentialKey {
				return fmt.Errorf("%w: the model's credential reference changed", backend.ErrConflict)
			}
			// A manifest without an address is one admission fills in.
			if source := endpointURL(object); baseURL == nil && source != "" && source != endpointURL(existing) {
				return fmt.Errorf("%w: the model's baseUrl in Git differs from the running one", backend.ErrConflict)
			}
			return setModelEndpoint(object, place.Owner, ModelChanges{Credential: &reference, BaseURL: baseURL})
		}
		desired := existing.DeepCopy()
		if err := change(desired); err != nil {
			return err
		}
		if mode == modelModeCommit {
			commit, err := s.committer.Commit(ctx, gitops.Request{
				Namespace: place.Namespace, Existing: existing, Write: []*unstructured.Unstructured{desired},
				Target: options.target(), Verb: "replace-key", Subject: name, Tool: "replace_model_key", DryRun: dryRun,
				Summary:    fmt.Sprintf("Replaces the key for ModelConfig %s/%s", place.Namespace, name),
				ModelWrite: &gitops.ModelWrite{Transform: change, EncryptedKey: encrypted},
			})
			if err != nil {
				return err
			}
			if commit.Unavailable != "" && !options.DryRun {
				return fmt.Errorf("%w: %s", gitops.ErrRepositoryUnavailable, commit.Unavailable)
			}
			result.Commit = commit
		} else {
			update := metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict}
			if dryRun {
				update.DryRun = []string{metav1.DryRunAll}
			}
			admitted, err := resource.Update(ctx, desired, update)
			if err != nil {
				return kubeError(err, "update ModelConfig "+place.Namespace+"/"+name)
			}
			desired = admitted
		}
		result.Model = ptr.To(agentModel(view(desired)))
		if dryRun || mode == modelModeCommit {
			result.Model.ETag = ""
		}
		return nil
	}
	if err := write(reference, true, nil); err != nil {
		return nil, err
	}
	if options.DryRun {
		return result, nil
	}

	// The key is bound to the address it is entered for: the requested one, or
	// the one stored now.
	address := ptr.Deref(baseURL, endpointURL(existing))
	intent, err := json.Marshal(struct {
		Identity []string
		Target   gitops.ModelKeyTarget
	}{[]string{"replace_model_key", person.Issuer, person.Subject, clientID, place.Namespace, name, string(existing.GetUID()), current.Provider, address, mode, requestID}, target})
	if err != nil {
		return nil, fmt.Errorf("%w: invalid credential request", backend.ErrInvalid)
	}
	digest := sha256.Sum256(intent)
	status, input, err := s.openModelKey(ctx, client.Request{
		RequestID: hex.EncodeToString(digest[:24]), Person: person, Namespace: place.Namespace,
		GenerateName: modelKeyGenerateName, Mode: mode, Verb: client.VerbCreate, Recipients: target.Recipients,
		Consumers:   []client.Consumer{{Kind: "ModelConfig", Name: name}},
		Fields:      client.Fields{Type: "object", Required: []string{key}, Properties: map[string]client.Field{key: field}},
		Description: "Replace the key for model " + name + keyDestination(address),
	})
	if err != nil {
		return nil, err
	}
	if input != nil {
		return &ModelKeyReplacementResult{Mode: mode, KeyInput: input}, nil
	}
	if current.CredentialSecret == status.Name && current.CredentialKey == key {
		return &ModelKeyReplacementResult{Mode: mode, Model: ptr.To(agentModel(current))}, nil
	}
	reference.Name = status.Name
	var encrypted *gitops.EncryptedModelKey
	if mode == modelModeCommit {
		encrypted, err = s.encryptedModelKey(ctx, place, reference, target, status)
		if err != nil {
			return nil, err
		}
	}
	if err := write(reference, false, encrypted); err != nil {
		return nil, err
	}
	return result, nil
}
