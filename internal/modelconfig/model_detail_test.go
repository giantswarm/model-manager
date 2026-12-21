package modelconfig

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/wiring"
)

type lookupServingFunc func(ctx context.Context, backendName, name, model, endpoint string) string

func (lookup lookupServingFunc) ServingStatus(ctx context.Context, backendName, name, model, endpoint string) string {
	return lookup(ctx, backendName, name, model, endpoint)
}

func TestGetModelSeparatesAcceptanceFromServing(t *testing.T) {
	const endpoint = "https://models.example.invalid/v1"
	m := modelConfig(acmeNS, "local-model", map[string]any{ // #nosec G101 -- a Secret reference
		"provider": "OpenAI", "model": "model-id", "apiKeySecret": "model-secret",
		"openAI": map[string]any{"baseUrl": endpoint},
	}, nil, map[string]any{"type": "Accepted", "status": "True"})
	m.SetLabels(map[string]string{wiring.BackendLabel: "kserve"})
	s := service(t, everything, acmeOrganization(), m)
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)

	lookup := lookupServingFunc(func(_ context.Context, backendName, name, model, address string) string {
		require.Equal(t, "kserve", backendName)
		require.Equal(t, m.GetName(), name)
		require.Equal(t, "model-id", model)
		require.Equal(t, endpoint, address)
		return "NotReady"
	})
	got, err := s.GetModel(t.Context(), place, m.GetName(), lookup)
	require.NoError(t, err)
	require.NotNil(t, got.Accepted)
	require.True(t, *got.Accepted)
	require.True(t, got.Ready)
	require.Equal(t, "NotReady", got.ServingStatus)
	require.Equal(t, "configured", got.KeyState)
	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "model-secret")
}

func TestSubscriptionRequiresItsCredentialShape(t *testing.T) {
	for _, tt := range []struct {
		name, format, endpoint, secret string
		want                           bool
	}{
		{name: "subscription", format: "responses", want: true},
		{name: "wrong API format", format: "completions"},
		{name: "custom endpoint", format: "responses", endpoint: "https://models.example.invalid/v1"},
		{name: "static key", format: "responses", secret: "model-secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := modelConfig(acmeNS, "test-model", map[string]any{
				"provider": "OpenAI", "apiKeySecret": tt.secret,
				"openAI": map[string]any{"credentialType": "chatgptOAuth", "apiFormat": tt.format, "baseUrl": tt.endpoint}, // #nosec G101 -- a credential type name
			}, nil)
			require.Equal(t, tt.want, IsSubscription(model))
		})
	}
}

func TestGetModelPreservesCallerDenial(t *testing.T) {
	s := service(t, everything)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	caller.PrependReactor("get", "modelconfigs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(mcGVR.GroupResource(), "private-model", nil)
	})

	_, err = s.GetModel(t.Context(), place, "private-model", nil)
	require.ErrorIs(t, err, backend.ErrForbidden)
}

func TestAgentModelsReportHelmAndFluxOwnership(t *testing.T) {
	fluxLabels := map[string]string{
		"kustomize.toolkit.fluxcd.io/name":      "models",
		"kustomize.toolkit.fluxcd.io/namespace": "flux-system",
	}
	model := modelConfig(acmeNS, "helm-model", map[string]any{"provider": "OpenAI", "model": "model-id"}, map[string]string{
		"meta.helm.sh/release-name":      "installed-models",
		"meta.helm.sh/release-namespace": "platform",
	})
	model.SetLabels(fluxLabels)
	fluxModel := modelConfig(acmeNS, "flux-model", map[string]any{"provider": "OpenAI", "model": "model-id"}, nil)
	fluxModel.SetLabels(fluxLabels)
	s := service(t, everything, acmeOrganization(), model, fluxModel)
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)

	list, err := s.ListAgentModels(t.Context(), place)
	require.NoError(t, err)
	require.Len(t, list.Models, 2)
	require.Equal(t, "flux-model", list.Models[0].Name)
	require.Equal(t, "Flux", list.Models[0].ManagedBy)
	require.Equal(t, "helm-model", list.Models[1].Name)
	require.Equal(t, "Helm", list.Models[1].ManagedBy)

	detail, err := s.GetModel(t.Context(), place, model.GetName(), nil)
	require.NoError(t, err)
	require.Equal(t, "Helm", detail.ManagedBy)
}
