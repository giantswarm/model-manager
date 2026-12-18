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
	"strings"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/golang-jwt/jwt/v5"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/idtoken"
)

type ModelKeyInput struct {
	OperationID string `json:"operationId"`
	URL         string `json:"url" doc:"Open this page to enter the key, then repeat the same model request"`
}

const modelKeyGenerateName = "tenant-credential-model-"

func (s *Service) createModelWithNewKey(ctx context.Context, place *Place, request CreateModel, options ModelWriteOptions, mode string) (*ModelCreationResult, error) {
	if mode != modelModeApply || s.cfg.CredentialAPI == nil {
		return nil, fmt.Errorf("%w: new key entry requires credential-api and apply mode", backend.ErrUnsupported)
	}
	if len(request.NewKeyRequestID) > 128 || strings.TrimSpace(request.NewKeyRequestID) == "" {
		return nil, fmt.Errorf("%w: give a nonempty newKeyRequestId of at most 128 bytes", backend.ErrInvalid)
	}
	person, clientID, err := credentialPerson(ctx)
	if err != nil {
		return nil, err
	}
	intent, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid model request", backend.ErrInvalid)
	}
	bound, err := json.Marshal([]string{person.Issuer, person.Subject, clientID, place.Namespace, string(intent)})
	if err != nil {
		return nil, fmt.Errorf("%w: invalid credential request", backend.ErrInvalid)
	}
	digest := sha256.Sum256(bound)

	key := "apiKey"
	field := client.Field{Type: "string", Title: "Model API key", WriteOnly: true, MinLength: 1}
	if request.Provider == "AnthropicVertexAI" || request.Provider == "GeminiVertexAI" {
		key = "GOOGLE_APPLICATION_CREDENTIALS"
		field = client.GoogleServiceAccountKey()
	}

	request.NewKeyRequestID = ""
	request.Credential = &ModelSecretRef{Name: modelKeyGenerateName + "pending", Key: key}
	preview, err := s.CreateModel(ctx, place, request, ModelWriteOptions{DryRun: true})
	if err != nil {
		return nil, err
	}
	if options.DryRun {
		return preview, nil
	}

	status, err := s.cfg.CredentialAPI.Open(ctx, client.Request{
		RequestID: hex.EncodeToString(digest[:24]), Person: person, Namespace: place.Namespace,
		GenerateName: modelKeyGenerateName, Mode: client.ModeApply, Verb: client.VerbCreate,
		Consumers:   []client.Consumer{{Kind: "ModelConfig", Name: request.Name}},
		Fields:      client.Fields{Type: "object", Required: []string{key}, Properties: map[string]client.Field{key: field}},
		Description: "Enter a key for model " + request.Name,
	})
	if err != nil {
		var refusal *client.Error
		if errors.As(err, &refusal) {
			switch refusal.Status {
			case http.StatusForbidden:
				return nil, fmt.Errorf("%w: credential-api refused opening the key entry form", backend.ErrForbidden)
			case http.StatusConflict:
				return nil, fmt.Errorf("%w: credential-api could not reopen this request", backend.ErrConflict)
			}
		}
		return nil, fmt.Errorf("%w: could not open credential-api's key entry form", backend.ErrUnavailable)
	}
	if denied := status.Condition(client.ConditionDenied); denied != nil && denied.Status == client.ConditionTrue {
		return nil, fmt.Errorf("%w: key entry was cancelled. Use a new request ID to start over", backend.ErrConflict)
	}
	if complete := status.Condition(client.ConditionComplete); complete != nil {
		switch complete.Status {
		case client.ConditionTrue:
			if status.Mode != client.ModeApply || !strings.HasPrefix(status.Name, modelKeyGenerateName) ||
				len(status.Name) != len(modelKeyGenerateName)+5 || len(validation.IsDNS1123Subdomain(status.Name)) != 0 {
				return nil, fmt.Errorf("%w: credential-api returned an unexpected Secret", backend.ErrConflict)
			}
			request.Credential.Name = status.Name
			return s.CreateModel(ctx, place, request, options)
		case client.ConditionUnknown:
			return nil, fmt.Errorf("%w: credential-api could not confirm the key was saved", backend.ErrConflict)
		}
	}
	form, err := url.Parse(status.URL)
	if err != nil || status.ID == "" || form.Scheme != "https" || form.Host == "" || form.User != nil {
		return nil, fmt.Errorf("%w: credential-api did not return an HTTPS key entry page", backend.ErrUnavailable)
	}
	return &ModelCreationResult{Mode: mode, KeyInput: &ModelKeyInput{OperationID: status.ID, URL: form.String()}}, nil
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
