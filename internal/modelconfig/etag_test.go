package modelconfig

import (
	"context"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/idtoken"
)

func TestETagOfAModelWithoutDisplayNameIsToolkitsPlainETag(t *testing.T) {
	model := modelConfig(installation, "example", map[string]any{"provider": "Anthropic"}, nil)
	model.SetUID(types.UID("uid-1"))
	model.SetGeneration(2)
	require.Equal(t, toolkitk8s.ETag(model), ETag(model))
}

func TestETagChangesWithTheDisplayNameOnly(t *testing.T) {
	model := modelConfig(installation, "example", map[string]any{"provider": "Anthropic"}, map[string]string{toolkitk8s.DisplayNameAnnotation: "Sonnet"})
	model.SetUID(types.UID("uid-1"))
	named := ETag(model)
	require.NotEqual(t, toolkitk8s.ETag(model), named)

	model.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: " Sonnet ", "unrelated": "x"})
	require.Equal(t, named, ETag(model), "spelling people do not see and other annotations leave the etag")

	model.SetAnnotations(map[string]string{toolkitk8s.DisplayNameAnnotation: "Opus"})
	require.NotEqual(t, named, ETag(model), "a rename changes the etag")
}

func TestUpdateModelChecksTheETag(t *testing.T) {
	model := modelConfig(installation, "example", map[string]any{"provider": "Anthropic", "model": "first-model"}, map[string]string{toolkitk8s.DisplayNameAnnotation: "Sonnet"})
	s := service(t, everything, model)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)

	read, err := s.GetModel(t.Context(), place, "example", servingUnknown{})
	require.NoError(t, err)
	require.NotEmpty(t, read.ETag)
	listed, err := s.ListAgentModels(t.Context(), place)
	require.NoError(t, err)
	require.Len(t, listed.Models, 1)
	require.Equal(t, read.ETag, listed.Models[0].ETag, "get and list answer the same etag")

	renamed, err := s.UpdateModel(t.Context(), place, "example", ModelChanges{DisplayName: ptr.To("Their name")}, read.ETag, ModelWriteOptions{})
	require.NoError(t, err)
	require.NotEqual(t, read.ETag, renamed.Model.ETag, "a rename changes the etag, though not the generation")

	_, err = s.UpdateModel(t.Context(), place, "example", ModelChanges{DisplayName: ptr.To("My name")}, read.ETag, ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrConflict)
	require.ErrorContains(t, err, "changed since you read it")
	now, err := s.GetModel(t.Context(), place, "example", servingUnknown{})
	require.NoError(t, err)
	require.Equal(t, "Their name", now.DisplayName, "a refused update writes nothing")

	_, err = s.UpdateModel(t.Context(), place, "example", ModelChanges{Model: ptr.To("second-model")}, now.ETag, ModelWriteOptions{})
	require.NoError(t, err)
	_, err = s.UpdateModel(t.Context(), place, "example", ModelChanges{Model: ptr.To("third-model")}, "", ModelWriteOptions{})
	require.NoError(t, err, "without etag the update is not checked")
}

func TestUpdateModelTrimsTheDisplayNameAndRemovesABlankOne(t *testing.T) {
	model := modelConfig(installation, "example", map[string]any{"provider": "Anthropic", "model": "first-model"}, map[string]string{toolkitk8s.DisplayNameAnnotation: "Sonnet"})
	s := service(t, everything, model)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)

	updated, err := s.UpdateModel(t.Context(), place, "example", ModelChanges{DisplayName: ptr.To("  Opus ")}, "", ModelWriteOptions{})
	require.NoError(t, err)
	require.Equal(t, "Opus", updated.Model.DisplayName)

	updated, err = s.UpdateModel(t.Context(), place, "example", ModelChanges{DisplayName: ptr.To("  ")}, "", ModelWriteOptions{})
	require.NoError(t, err)
	require.Empty(t, updated.Model.DisplayName)
}

func TestADryRunUpdateAnswersNoETag(t *testing.T) {
	model := modelConfig(installation, "example", map[string]any{"provider": "Anthropic", "model": "first-model"}, nil)
	s := service(t, everything, model)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)

	updated, err := s.UpdateModel(t.Context(), place, "example", ModelChanges{DisplayName: ptr.To("Opus")}, "", ModelWriteOptions{DryRun: true})
	require.NoError(t, err)
	require.Empty(t, updated.Model.ETag)
}

type servingUnknown struct{}

func (servingUnknown) ServingStatus(_ context.Context, _, _, _, _ string) string {
	return backend.ServingUnknown
}

func TestETagChangesWithTheDefaultMark(t *testing.T) {
	model := modelConfig(installation, "example", map[string]any{"provider": "Anthropic"}, nil)
	model.SetUID(types.UID("uid-1"))
	unmarked := ETag(model)
	model.SetAnnotations(map[string]string{DefaultAnnotation: "true"})
	marked := ETag(model)
	require.NotEqual(t, unmarked, marked)
	model.SetAnnotations(map[string]string{DefaultAnnotation: "true", toolkitk8s.DisplayNameAnnotation: "Sonnet"})
	require.NotEqual(t, marked, ETag(model))
}

func TestSetDefaultModelChecksTheETagAndMovesBothEtags(t *testing.T) {
	s := service(t, everything,
		modelConfig(installation, "old", nil, map[string]string{DefaultAnnotation: "true"}),
		modelConfig(installation, "new", nil, nil),
	)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	oldRead, err := s.GetModel(t.Context(), place, "old", servingUnknown{})
	require.NoError(t, err)
	newRead, err := s.GetModel(t.Context(), place, "new", servingUnknown{})
	require.NoError(t, err)

	_, err = s.UpdateModel(t.Context(), place, "new", ModelChanges{DisplayName: new("Renamed")}, "", ModelWriteOptions{})
	require.NoError(t, err)
	_, err = s.SetDefaultModel(t.Context(), place, "new", newRead.ETag, ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrConflict, "a model renamed since the read is not made the default")
	models := place.caller.Dynamic.Resource(mcGVR).Namespace(installation)
	list, err := models.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, markedDefaults(list.Items), "a refused move writes nothing")

	current, err := s.GetModel(t.Context(), place, "new", servingUnknown{})
	require.NoError(t, err)
	_, err = s.SetDefaultModel(t.Context(), place, "new", current.ETag, ModelWriteOptions{})
	require.NoError(t, err)
	oldNow, err := s.GetModel(t.Context(), place, "old", servingUnknown{})
	require.NoError(t, err)
	newNow, err := s.GetModel(t.Context(), place, "new", servingUnknown{})
	require.NoError(t, err)
	require.NotEqual(t, oldRead.ETag, oldNow.ETag, "losing the mark changes the etag")
	require.NotEqual(t, current.ETag, newNow.ETag, "gaining the mark changes the etag")
}

func TestReplaceModelKeyRefusesAStaleETagBeforeAskingForAKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("credential-api was asked for a key despite a stale etag")
	}))
	t.Cleanup(server.Close)
	spec := map[string]any{"provider": "OpenAI", "model": "example", "apiKeySecret": "shared-key", "apiKeySecretKey": "apiKey"}
	s := service(t, everything, modelConfig(installation, "first", spec, nil))
	var err error
	s.cfg.CredentialAPI, err = client.New(server.URL, func(context.Context) (string, error) { return "test-service-token", nil }, nil)
	require.NoError(t, err)
	const issuer = "https://identity.example"
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "person", "iss": issuer}).SignedString([]byte("test-signing-key"))
	require.NoError(t, err)
	ctx := idtoken.ContextWith(handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{Issuer: issuer, ID: "person", ClientID: "client"}), token)
	place, err := s.Place(ctx, organization.Owner{})
	require.NoError(t, err)
	read, err := s.GetModel(ctx, place, "first", servingUnknown{})
	require.NoError(t, err)
	_, err = s.UpdateModel(ctx, place, "first", ModelChanges{DisplayName: new("Renamed")}, "", ModelWriteOptions{})
	require.NoError(t, err)

	_, err = s.ReplaceModelKey(ctx, place, ReplaceKey{Name: "first", NewKeyRequestID: "request", ETag: read.ETag}, ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrConflict)
}
