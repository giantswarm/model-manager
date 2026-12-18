package modelconfig

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/giantswarm/credential-api/client"
	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/giantswarm/model-manager/internal/idtoken"
)

func TestCreateModelWithNewKeyUsesTheSameCredentialOperation(t *testing.T) {
	requests := make(chan client.Request, 2)
	statuses := make(chan client.Status, 2)
	statuses <- client.Status{ID: "operation", URL: "https://credentials.example/operation"}
	statuses <- client.Status{
		ID: "operation", Mode: client.ModeApply, Name: "tenant-credential-model-abcde",
		Conditions: []client.Condition{{Type: client.ConditionComplete, Status: client.ConditionTrue}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		var operation client.Request
		if err := json.NewDecoder(request.Body).Decode(&operation); err != nil {
			http.Error(response, "invalid request", http.StatusBadRequest)
			return
		}
		requests <- operation
		status := <-statuses
		_ = json.NewEncoder(response).Encode(status)
	}))
	t.Cleanup(server.Close)

	s := service(t, everything)
	var err error
	s.cfg.CredentialAPI, err = client.New(server.URL, func(_ context.Context) (string, error) { return "test-service-token", nil }, nil)
	require.NoError(t, err)
	const issuer = "https://identity.example"
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "person", "iss": issuer}).SignedString([]byte("test-signing-key"))
	require.NoError(t, err)
	ctx := idtoken.ContextWith(handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{Issuer: issuer, ID: "person", ClientID: "client"}), token)
	place, err := s.Place(ctx, Owner{})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	caller.PrependReactor("create", "modelconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		return len(create.CreateOptions.DryRun) != 0, create.GetObject(), nil
	})
	models := caller.Resource(mcGVR).Namespace(installation)
	input := CreateModel{Name: "example", Provider: "OpenAI", NewKeyRequestID: "request", ModelChanges: ModelChanges{Model: ptr.To("test-model")}}

	pending, err := s.CreateModel(ctx, place, input, ModelWriteOptions{})
	require.NoError(t, err)
	require.Equal(t, "https://credentials.example/operation", pending.KeyInput.URL)
	_, err = models.Get(ctx, "example", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	first := <-requests
	require.Equal(t, client.Person{Issuer: issuer, Subject: "person"}, first.Person)
	require.True(t, first.Fields.Properties["apiKey"].WriteOnly)

	complete, err := s.CreateModel(ctx, place, input, ModelWriteOptions{})
	require.NoError(t, err)
	require.Nil(t, complete.KeyInput)
	require.Equal(t, "example", complete.Model.Name)
	require.Equal(t, first, <-requests)
	model, err := models.Get(ctx, "example", metav1.GetOptions{})
	require.NoError(t, err)
	secret, _, err := unstructured.NestedString(model.Object, "spec", "apiKeySecret")
	require.NoError(t, err)
	require.Equal(t, "tenant-credential-model-abcde", secret)
}
