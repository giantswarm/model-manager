package modelconfig

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/idtoken"
)

func TestReplaceModelKeyLeavesOtherConsumersOnTheOriginalSecret(t *testing.T) {
	requests := make(chan client.Request, 2)
	statuses := make(chan client.Status, 2)
	statuses <- client.Status{ID: "rotation", URL: "https://credentials.example/rotation"}
	statuses <- client.Status{
		ID: "rotation", Mode: client.ModeApply, Name: "tenant-credential-model-abcde",
		Conditions: []client.Condition{{Type: client.ConditionComplete, Status: client.ConditionTrue}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		var operation client.Request
		if err := json.NewDecoder(request.Body).Decode(&operation); err != nil {
			http.Error(response, "invalid request", http.StatusBadRequest)
			return
		}
		requests <- operation
		_ = json.NewEncoder(response).Encode(<-statuses)
	}))
	t.Cleanup(server.Close)

	spec := map[string]any{"provider": "OpenAI", "model": "example", "apiKeySecret": "shared-key", "apiKeySecretKey": "apiKey"}
	s := service(t, everything,
		modelConfig(installation, "first", spec, nil),
		modelConfig(installation, "second", spec, nil),
	)
	var err error
	s.cfg.CredentialAPI, err = client.New(server.URL, func(context.Context) (string, error) { return "test-service-token", nil }, nil)
	require.NoError(t, err)
	const issuer = "https://identity.example"
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "person", "iss": issuer}).SignedString([]byte("test-signing-key"))
	require.NoError(t, err)
	ctx := idtoken.ContextWith(handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{Issuer: issuer, ID: "person", ClientID: "client"}), token)
	place, err := s.Place(ctx, organization.Owner{})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	caller.PrependReactor("update", "modelconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		update := action.(k8stesting.UpdateActionImpl)
		return len(update.UpdateOptions.DryRun) != 0, update.GetObject(), nil
	})
	models := caller.Resource(mcGVR).Namespace(installation)
	pending, err := s.ReplaceModelKey(ctx, place, "first", "request", "", ModelWriteOptions{})
	require.NoError(t, err)
	require.NotNil(t, pending.KeyInput)
	first := <-requests
	require.Equal(t, client.VerbCreate, first.Verb)
	require.Equal(t, []client.Consumer{{Kind: "ModelConfig", Name: "first"}}, first.Consumers)
	before, err := models.Get(ctx, "first", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "shared-key", view(before).CredentialSecret)

	replaced, err := s.ReplaceModelKey(ctx, place, "first", "request", "", ModelWriteOptions{})
	require.NoError(t, err)
	require.Nil(t, replaced.KeyInput)
	require.Equal(t, first, <-requests)
	after, err := models.Get(ctx, "first", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "tenant-credential-model-abcde", view(after).CredentialSecret)
	sibling, err := models.Get(ctx, "second", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "shared-key", view(sibling).CredentialSecret)
}
