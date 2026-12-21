package modelconfig

import (
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
)

func TestSetDefaultModelMovesOnlyTheNamespaceMark(t *testing.T) {
	marked := map[string]string{DefaultAnnotation: "true"}
	s := service(t, everything,
		modelConfig(installation, "old", nil, marked),
		modelConfig(installation, "new", nil, nil),
		modelConfig(acmeNS, "other", nil, marked),
	)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	caller.PrependReactor("update", "modelconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		update := action.(k8stesting.UpdateActionImpl)
		return len(update.UpdateOptions.DryRun) != 0, update.GetObject(), nil
	})

	_, err = s.SetDefaultModel(t.Context(), place, "new", "", ModelWriteOptions{DryRun: true})
	require.NoError(t, err)
	models := caller.Resource(mcGVR).Namespace(installation)
	old, err := models.Get(t.Context(), "old", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "true", old.GetAnnotations()[DefaultAnnotation])

	_, err = s.SetDefaultModel(t.Context(), place, "new", "", ModelWriteOptions{})
	require.NoError(t, err)
	list, err := models.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"new"}, markedDefaults(list.Items))
	other, err := caller.Resource(mcGVR).Namespace(acmeNS).Get(t.Context(), "other", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "true", other.GetAnnotations()[DefaultAnnotation])
}

func TestSetDefaultModelRefusesToClearHelmDefault(t *testing.T) {
	s := service(t, everything,
		modelConfig(installation, "old", nil, map[string]string{
			DefaultAnnotation: "true", "meta.helm.sh/release-name": "platform-models",
			"meta.helm.sh/release-namespace": "flux-system",
		}),
		modelConfig(installation, "new", nil, nil),
	)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)
	_, err = s.SetDefaultModel(t.Context(), place, "new", "", ModelWriteOptions{})
	require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	newModel, err := place.caller.Dynamic.Resource(mcGVR).Namespace(installation).Get(t.Context(), "new", metav1.GetOptions{})
	require.NoError(t, err)
	require.NotContains(t, newModel.GetAnnotations(), DefaultAnnotation)
}
