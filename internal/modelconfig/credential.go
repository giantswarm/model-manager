package modelconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/golang-jwt/jwt/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/idtoken"
)

type ModelKeyInput struct {
	OperationID string `json:"operationId"`
	URL         string `json:"url" doc:"Open this page to enter the key, then repeat the same model request"`
}

// ErrModelKeyInputRequired is a write whose key waits on credential-api's
// form, Page. Its text leaves the page's URL out.
type ErrModelKeyInputRequired struct {
	Page *ModelKeyInput
}

func (e *ErrModelKeyInputRequired) Error() string {
	return "the model key waits on credential-api's form"
}

const modelKeyGenerateName = "tenant-credential-model-"

func (s *Service) createModelWithNewKey(ctx context.Context, place *Place, request CreateModel, options ModelWriteOptions, mode string) (*ModelCreationResult, error) {
	if s.cfg.CredentialAPI == nil {
		return nil, fmt.Errorf("%w: new key entry requires credential-api", backend.ErrUnsupported)
	}
	if len(request.NewKeyRequestID) > 128 || strings.TrimSpace(request.NewKeyRequestID) == "" {
		return nil, fmt.Errorf("%w: give a nonempty newKeyRequestId of at most 128 bytes", backend.ErrInvalid)
	}
	person, clientID, err := credentialPerson(ctx)
	if err != nil {
		return nil, err
	}
	var target gitops.ModelKeyTarget
	if mode == modelModeCommit {
		if s.committer == nil {
			return nil, fmt.Errorf("%w: GitOps commit mode is not configured", backend.ErrUnsupported)
		}
		target, err = s.committer.ModelKeyTarget(ctx, place.Namespace, modelKeyGenerateName+"aaaaa", nil, options.target())
		if err != nil {
			return nil, err
		}
		slices.Sort(target.Recipients)
	}
	intent, err := json.Marshal(struct {
		Model  CreateModel
		Mode   string
		Target gitops.ModelKeyTarget
	}{request, mode, target})
	if err != nil {
		return nil, fmt.Errorf("%w: invalid model request", backend.ErrInvalid)
	}
	bound, err := json.Marshal([]string{person.Issuer, person.Subject, clientID, place.Namespace, string(intent)})
	if err != nil {
		return nil, fmt.Errorf("%w: invalid credential request", backend.ErrInvalid)
	}
	digest := sha256.Sum256(bound)

	key, field := modelKeyField(request.Provider)

	request.NewKeyRequestID = ""
	request.Credential = &ModelSecretRef{Name: modelKeyGenerateName + "pending", Key: key}
	previewOptions := options
	previewOptions.DryRun = true
	preview, err := s.createModel(ctx, place, request, previewOptions, mode, nil)
	if err != nil {
		return nil, err
	}
	if options.DryRun {
		return preview, nil
	}
	if preview.Commit != nil && preview.Commit.Unavailable != "" {
		return nil, fmt.Errorf("%w: %s", gitops.ErrRepositoryUnavailable, preview.Commit.Unavailable)
	}

	status, input, err := s.openModelKey(ctx, client.Request{
		RequestID: hex.EncodeToString(digest[:24]), Person: person, Namespace: place.Namespace,
		GenerateName: modelKeyGenerateName, Mode: mode, Verb: client.VerbCreate, Recipients: target.Recipients,
		Consumers:   []client.Consumer{{Kind: "ModelConfig", Name: request.Name}},
		Fields:      client.Fields{Type: "object", Required: []string{key}, Properties: map[string]client.Field{key: field}},
		Description: "Enter a key for model " + request.Name + keyDestination(ptr.Deref(request.BaseURL, "")),
	})
	if err != nil {
		return nil, err
	}
	if input != nil {
		return &ModelCreationResult{Mode: mode, KeyInput: input}, nil
	}
	request.Credential.Name = status.Name
	if mode == modelModeCommit {
		encrypted, err := s.encryptedModelKey(ctx, place, *request.Credential, target, status)
		if err != nil {
			return nil, err
		}
		return s.createModel(ctx, place, request, options, mode, encrypted)
	}
	return s.CreateModel(ctx, place, request, options)
}

func credentialPerson(ctx context.Context) (client.Person, string, error) {
	user, hasUser := handler.UserInfoFromContext(ctx)
	raw, hasToken := idtoken.FromContext(ctx)
	if !hasUser || user == nil || user.IsOBO() || user.ClientID == "" || !hasToken {
		return client.Person{}, "", fmt.Errorf("%w: key entry requires the person's own OAuth session", backend.ErrForbidden)
	}
	// The server supplies the ID token for downstream Kubernetes requests.
	// Use its provider identity and bind it to the validated OAuth caller.
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return client.Person{}, "", fmt.Errorf("%w: invalid provider identity for key entry", backend.ErrForbidden)
	}
	issuer, _ := claims.GetIssuer()
	subject, _ := claims.GetSubject()
	if issuer == "" || subject == "" || subject != user.ID || claims["act"] != nil || (issuer != user.Issuer && !user.IsOAuth()) {
		return client.Person{}, "", fmt.Errorf("%w: invalid provider identity for key entry", backend.ErrForbidden)
	}
	return client.Person{Issuer: issuer, Subject: subject}, user.ClientID, nil
}

func (s *Service) encryptedModelKey(ctx context.Context, place *Place, reference ModelSecretRef, target gitops.ModelKeyTarget, opened client.Status) (*gitops.EncryptedModelKey, error) {
	if opened.ID == "" {
		return nil, fmt.Errorf("%w: credential-api did not identify the key operation", backend.ErrConflict)
	}
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": reference.Name, "namespace": place.Namespace},
	}}
	resource := place.caller.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "secrets"}).Namespace(place.Namespace)
	if _, err := resource.Create(ctx, secret, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
		return nil, kubeError(err, "check new credential Secret "+place.Namespace+"/"+reference.Name)
	}
	file, err := s.cfg.CredentialAPI.Status(ctx, opened.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: could not retrieve the encrypted model key from credential-api", backend.ErrUnavailable)
	}
	saved := file.Condition(client.ConditionComplete)
	if file.ID != opened.ID || file.Name != opened.Name || file.Mode != client.ModeCommit || saved == nil || saved.Status != client.ConditionTrue || file.File == "" {
		return nil, fmt.Errorf("%w: credential-api did not return the encrypted model key", backend.ErrConflict)
	}
	return &gitops.EncryptedModelKey{
		Target: target, Name: reference.Name, Key: reference.Key, File: []byte(file.File),
	}, nil
}

func (s *Service) openModelKey(ctx context.Context, request client.Request) (client.Status, *ModelKeyInput, error) {
	status, err := s.cfg.CredentialAPI.Open(ctx, request)
	if err != nil {
		var refusal *client.Error
		if errors.As(err, &refusal) {
			switch refusal.Status {
			case http.StatusForbidden:
				return status, nil, fmt.Errorf("%w: credential-api refused opening the key entry form", backend.ErrForbidden)
			case http.StatusConflict:
				return status, nil, fmt.Errorf("%w: credential-api could not reopen this request", backend.ErrConflict)
			}
		}
		return status, nil, fmt.Errorf("%w: could not open credential-api's key entry form", backend.ErrUnavailable)
	}
	if denied := status.Condition(client.ConditionDenied); denied != nil && denied.Status == client.ConditionTrue {
		return status, nil, fmt.Errorf("%w: key entry was cancelled. Use a new request ID to start over", backend.ErrConflict)
	}
	if complete := status.Condition(client.ConditionComplete); complete != nil {
		switch complete.Status {
		case client.ConditionTrue:
			if status.Mode != request.Mode || !strings.HasPrefix(status.Name, modelKeyGenerateName) ||
				len(status.Name) != len(modelKeyGenerateName)+5 || len(validation.IsDNS1123Subdomain(status.Name)) != 0 {
				return status, nil, fmt.Errorf("%w: credential-api returned an unexpected Secret", backend.ErrConflict)
			}
			return status, nil, nil
		case client.ConditionUnknown:
			return status, nil, fmt.Errorf("%w: credential-api could not confirm the key was saved", backend.ErrConflict)
		}
	}
	form, err := url.Parse(status.URL)
	if err != nil || status.ID == "" || form.Scheme != "https" || form.Host == "" || form.User != nil {
		return status, nil, fmt.Errorf("%w: credential-api did not return an HTTPS key entry page", backend.ErrUnavailable)
	}
	return status, &ModelKeyInput{OperationID: status.ID, URL: form.String()}, nil
}

func modelKeyField(provider string) (string, client.Field) {
	if provider == "AnthropicVertexAI" || provider == "GeminiVertexAI" {
		return "GOOGLE_APPLICATION_CREDENTIALS", client.GoogleServiceAccountKey()
	}
	return "apiKey", client.Field{Type: "string", Title: "Model API key", WriteOnly: true, MinLength: 1}
}
