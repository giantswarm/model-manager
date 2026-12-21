package modelconfig

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	toolkitk8s "github.com/giantswarm/mcp-toolkit/k8s"

	"github.com/giantswarm/model-manager/internal/backend"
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
	place, err := s.Place(t.Context(), Owner{})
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
	place, err := s.Place(t.Context(), Owner{})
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
	place, err := s.Place(t.Context(), Owner{})
	require.NoError(t, err)

	updated, err := s.UpdateModel(t.Context(), place, "example", ModelChanges{DisplayName: ptr.To("Opus")}, "", ModelWriteOptions{DryRun: true})
	require.NoError(t, err)
	require.Empty(t, updated.Model.ETag)
}

type servingUnknown struct{}

func (servingUnknown) ServingStatus(_ context.Context, _, _, _, _ string) string {
	return backend.ServingUnknown
}
