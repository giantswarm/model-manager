package modelconfig

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/gitops-commit/dryrun/dryruntest"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/backend"
)

func TestCreateAndUpdateModelWithAnExistingCredential(t *testing.T) {
	s := service(t, everything, acmeOrganization())
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	dryruntest.Answer(caller)
	caller.PrependReactor("create", "modelconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		if len(create.CreateOptions.DryRun) == 0 {
			return false, nil, nil
		}
		require.Equal(t, []string{metav1.DryRunAll}, create.CreateOptions.DryRun)
		return true, create.GetObject(), nil
	})
	objects := caller.Resource(mcGVR).Namespace(acmeNS)
	request := CreateModel{
		Name: "example", Provider: "Anthropic",
		ModelChanges: ModelChanges{
			Model: ptr.To("first-model"), MaxTokens: ptr.To(int64(8000)),
			Credential: &ModelSecretRef{Name: "tenant-credential-model-example", Key: "apiKey"},
		},
	}

	_, err = s.CreateModel(t.Context(), place, request, ModelWriteOptions{DryRun: true})
	require.NoError(t, err)
	_, err = objects.Get(t.Context(), request.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))

	result, err := s.CreateModel(t.Context(), place, request, ModelWriteOptions{})
	require.NoError(t, err)
	require.Equal(t, acmeNS, result.Model.Namespace)
	require.Equal(t, "model-manager", result.Model.ManagedBy)
	require.EqualValues(t, 8000, result.Model.MaxTokens)
	serialized, err := json.Marshal(result)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), request.Credential.Name)
	_, err = s.CreateModel(t.Context(), place, request, ModelWriteOptions{})
	require.True(t, apierrors.IsAlreadyExists(err), err)

	updated, err := s.UpdateModel(t.Context(), place, request.Name, ModelChanges{
		Model: ptr.To("second-model"), DisplayName: ptr.To("New display name"),
	}, "", ModelWriteOptions{})
	require.NoError(t, err)
	require.Equal(t, "second-model", updated.Model.Model)
	require.Equal(t, "New display name", updated.Model.DisplayName)
	require.EqualValues(t, 8000, updated.Model.MaxTokens)
	live, err := objects.Get(t.Context(), request.Name, metav1.GetOptions{})
	require.NoError(t, err)
	secret, _, err := unstructured.NestedString(live.Object, "spec", "apiKeySecret")
	require.NoError(t, err)
	require.Equal(t, request.Credential.Name, secret)
}

func TestCreateSubscriptionModelAndRejectAKey(t *testing.T) {
	s := service(t, everything, acmeOrganization())
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)
	result, err := s.CreateModel(t.Context(), place, CreateModel{
		Name: "subscription", Provider: "OpenAI", Subscription: true,
		ModelChanges: ModelChanges{Model: ptr.To("subscription-model")},
	}, ModelWriteOptions{})
	require.NoError(t, err)
	require.True(t, result.Model.Subscription)
	require.Equal(t, "not_required", result.Model.KeyState)

	_, err = s.UpdateModel(t.Context(), place, "subscription", ModelChanges{
		Credential: &ModelSecretRef{Name: "tenant-credential-model-example", Key: "apiKey"},
	}, "", ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrInvalid)
}

// TestCreateSubscriptionModelFollowsTheServedSchema: a subscription model is
// written with credentialType chatgptOAuth where the served ModelConfig
// schema admits it, else keyless on the Codex backend; it is a subscription
// in both shapes and takes no key. Without the served schema it is refused.
func TestCreateSubscriptionModelFollowsTheServedSchema(t *testing.T) {
	create := CreateModel{
		Name: "subscription", Provider: "OpenAI", Subscription: true,
		ModelChanges: ModelChanges{Model: ptr.To("subscription-model")},
	}
	for _, tt := range []struct {
		name  string
		login bool
		want  map[string]any
	}{
		{name: "schema admits the ChatGPT login", login: true, want: map[string]any{"credentialType": "chatgptOAuth", "apiFormat": "responses"}}, // #nosec G101 -- a credential type name
		{name: "schema without the ChatGPT login", want: map[string]any{"apiFormat": "responses", "baseUrl": "https://chatgpt.com/backend-api/codex"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := service(t, everything, acmeOrganization())
			s.cfg.ChatGPTLogin = func(context.Context) (bool, error) { return tt.login, nil }
			place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
			require.NoError(t, err)
			result, err := s.CreateModel(t.Context(), place, create, ModelWriteOptions{})
			require.NoError(t, err)
			require.True(t, result.Model.Subscription)

			live, err := s.cfg.Own.Dynamic.Resource(mcGVR).Namespace(acmeNS).Get(t.Context(), "subscription", metav1.GetOptions{})
			require.NoError(t, err)
			openAI, _, err := unstructured.NestedMap(live.Object, "spec", "openAI")
			require.NoError(t, err)
			require.Equal(t, tt.want, openAI)

			_, err = s.UpdateModel(t.Context(), place, "subscription", ModelChanges{
				Credential: &ModelSecretRef{Name: "tenant-credential-model-example", Key: "apiKey"},
			}, "", ModelWriteOptions{})
			require.ErrorIs(t, err, backend.ErrInvalid)
		})
	}

	for name, login := range map[string]func(context.Context) (bool, error){
		"schema unreadable": func(context.Context) (bool, error) { return false, errors.New("openapi down") },
		"schema not read":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			s := service(t, everything, acmeOrganization())
			s.cfg.ChatGPTLogin = login
			place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
			require.NoError(t, err)
			_, err = s.CreateModel(t.Context(), place, create, ModelWriteOptions{})
			require.ErrorIs(t, err, backend.ErrUnavailable)
		})
	}
}

func TestUpdateModelRefusesHelmOwnership(t *testing.T) {
	model := modelConfig(installation, "example", nil, map[string]string{
		"meta.helm.sh/release-name": "platform-models", "meta.helm.sh/release-namespace": "flux-system",
	})
	s := service(t, everything, model)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)

	for _, mode := range []string{"apply", "commit"} {
		_, err = s.UpdateModel(t.Context(), place, "example", ModelChanges{Model: ptr.To("other-model")}, "", ModelWriteOptions{Mode: mode})
		require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	}
}
