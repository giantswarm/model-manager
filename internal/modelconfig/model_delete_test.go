package modelconfig

import (
	"context"
	"testing"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/gitops-commit/dryrun/dryruntest"
	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
)

func TestDeleteModelAppliesOnlyInTheResolvedNamespace(t *testing.T) {
	model := modelConfig(acmeNS, "example", nil, nil)
	model.SetUID("model-uid")
	model.SetResourceVersion("27")
	s := service(t, everything, acmeOrganization(), model, modelConfig(installation, model.GetName(), nil, nil))
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	dryruntest.Answer(caller)
	objects := caller.Resource(mcGVR).Namespace(acmeNS)

	preview, err := s.DeleteModel(t.Context(), place, model.GetName(), "", true)
	require.NoError(t, err)
	require.Equal(t, "apply", preview.Mode)
	require.True(t, preview.DryRun)
	require.False(t, preview.Deleted)
	_, err = objects.Get(t.Context(), model.GetName(), metav1.GetOptions{})
	require.NoError(t, err)

	result, err := s.DeleteModel(t.Context(), place, model.GetName(), "apply", false)
	require.NoError(t, err)
	require.True(t, result.Deleted)
	require.Equal(t, acmeNS, result.Namespace)
	_, err = objects.Get(t.Context(), model.GetName(), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = caller.Resource(mcGVR).Namespace(installation).Get(t.Context(), model.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	for _, action := range caller.Actions() {
		if deletion, ok := action.(k8stesting.DeleteAction); ok {
			preconditions := deletion.GetDeleteOptions().Preconditions
			require.NotNil(t, preconditions)
			require.Equal(t, model.GetUID(), *preconditions.UID)
			require.Equal(t, model.GetResourceVersion(), *preconditions.ResourceVersion)
		}
	}
}

func TestDeleteModelRefusesHelmOwnershipInBothModes(t *testing.T) {
	model := modelConfig(installation, "example", nil, map[string]string{
		"meta.helm.sh/release-name": "platform-models", "meta.helm.sh/release-namespace": "flux-system",
	})
	s := service(t, everything, model)
	place, err := s.Place(t.Context(), organization.Owner{})
	require.NoError(t, err)

	for _, mode := range []string{"apply", "commit"} {
		_, err = s.DeleteModel(t.Context(), place, "example", mode, false)
		require.ErrorIs(t, err, backend.ErrGitOpsOwned)
		require.ErrorContains(t, err, "owning Helm values")
	}
}

func TestDeleteModelProposesFluxRemovalWithoutDeletingLive(t *testing.T) {
	model := modelConfig(acmeNS, "example", nil, nil)
	model.SetLabels(map[string]string{gitops.LabelKustomizeName: "models", gitops.LabelKustomizeNamespace: "flux-system"})
	kustomization := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"namespace": "flux-system", "name": "models"},
		"spec":     map[string]any{"path": "./platform", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "platform"}},
		"status":   map[string]any{"inventory": map[string]any{"entries": []any{map[string]any{"id": acmeNS + "_example_kagent.dev_ModelConfig", "v": "v1alpha2"}}}},
	}}
	source := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"namespace": "flux-system", "name": "platform"},
		"spec":     map[string]any{"url": "https://github.com/example/platform", "ref": map[string]any{"branch": "main"}},
	}}
	s := service(t, everything, acmeOrganization(), model, kustomization, source)
	place, err := s.Place(t.Context(), organization.Owner{Organization: acme})
	require.NoError(t, err)
	caller := place.caller.Dynamic.(*dynamicfake.FakeDynamicClient)
	dryruntest.Answer(caller)
	repository := forge.Repository{Owner: "example", Name: "platform"}
	remote := forgetest.NewRemote()
	remote.AddBranch(repository, "main", map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- example.yaml\n"),
		"platform/model-manager/example.yaml":       []byte("apiVersion: kagent.dev/v1alpha2\nkind: ModelConfig\nmetadata:\n  name: example\n  namespace: agents-acme\n"),
	})
	s.WithCommitter(gitops.NewCommitter(
		func(string) (gitops.Remote, error) { return remote, nil },
		func(context.Context) (dynamic.Interface, error) { return caller, nil },
		gitopstest.DiscoveryFor,
	).WithGitHubUser("model-manager", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
		return &gitops.GitHubUserAccessToken{Login: "test-user", Token: "test-grant"}, nil
	}))

	_, err = s.DeleteModel(t.Context(), place, "example", "apply", false)
	require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	result, err := s.DeleteModel(t.Context(), place, "example", "commit", false)
	require.NoError(t, err)
	require.False(t, result.Deleted)
	require.NotNil(t, result.Commit)
	require.NotEmpty(t, result.Commit.PullRequest)
	require.NotContains(t, remote.Files(repository, "model-manager/delete-example"), "platform/model-manager/example.yaml")
	_, err = caller.Resource(mcGVR).Namespace(acmeNS).Get(t.Context(), "example", metav1.GetOptions{})
	require.NoError(t, err)

	remote.AddBranch(repository, "main", map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- example.yaml\n"),
		"platform/model-manager/example.yaml":       []byte("apiVersion: kagent.dev/v1alpha2\nkind: ModelConfig\nmetadata:\n  name: different\n  namespace: agents-acme\n"),
	})
	_, err = s.DeleteModel(t.Context(), place, "example", "commit", false)
	require.ErrorIs(t, err, backend.ErrConflict)
	require.Len(t, remote.PullRequests(), 1)
}
