package gitops

import (
	"fmt"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/model-manager/internal/backend"
)

func TestCommitCreatesModelAndEncryptedKeyInOnePullRequest(t *testing.T) {
	const recipient = "age1paesmz4xmxqzl2yjdrvz782r94grfrn56l4pxu9ec4hr9dd0p9fq7ppm2l"
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		".sops.yaml": []byte(fmt.Sprintf("creation_rules:\n- path_regex: platform/model-manager/.*-secret[.]enc[.]yaml$\n  age: %s\n", recipient)),
	})
	manager := committer(cluster(), fake)
	const generatedName = "tenant-credential-model-abcde"
	target, err := manager.ModelKeyTarget(asPerson(), "kagent", "tenant-credential-model-aaaaa", nil, Target{})
	require.NoError(t, err)
	require.Equal(t, []string{recipient}, target.Recipients)
	encrypted, err := sopsenc.EncryptSecret(sopsenc.Secret{
		Name: generatedName, Namespace: "kagent", Data: map[string][]byte{"apiKey": []byte("fixture-key")},
	}, target.Recipients)
	require.NoError(t, err)
	model := modelConfig("example")
	require.NoError(t, unstructured.SetNestedField(model.Object, generatedName, "spec", "apiKeySecret"))
	key := &EncryptedModelKey{Target: target, Name: generatedName, Key: "apiKey", File: []byte("cleartext")}
	request := Request{
		Namespace: "kagent", Write: []*unstructured.Unstructured{model},
		Verb: "create", Subject: "example", Tool: "create_model",
		ModelWrite: &ModelWrite{EncryptedKey: key},
	}
	_, err = manager.Commit(asPerson(), request)
	require.ErrorIs(t, err, backend.ErrConflict)
	require.Empty(t, fake.PullRequests())

	key.File = encrypted
	result, err := manager.Commit(asPerson(), request)
	require.NoError(t, err)
	require.NotEmpty(t, result.PullRequest)
	require.Len(t, fake.PullRequests(), 1)
	files := fake.Files(repo, "model-manager/create-example")
	require.Contains(t, string(files["platform/model-manager/example.yaml"]), generatedName)
	require.Equal(t, encrypted, files["platform/model-manager/"+generatedName+"-secret.enc.yaml"])
}

func TestCommitReplacesModelKeyWithOnePullRequest(t *testing.T) {
	const recipient = "age1paesmz4xmxqzl2yjdrvz782r94grfrn56l4pxu9ec4hr9dd0p9fq7ppm2l"
	const generatedName = "tenant-credential-model-abcde"
	const modelPath = "platform/model-manager/example.yaml"
	model := modelConfig("example")
	model.SetLabels(map[string]string{LabelKustomizeName: "flux", LabelKustomizeNamespace: "flux-giantswarm"})
	dyn := cluster(model)
	kustomizations := dyn.Resource(KustomizationGVR).Namespace("flux-giantswarm")
	kustomization, err := kustomizations.Get(t.Context(), "flux", metav1.GetOptions{})
	require.NoError(t, err)
	kustomization.Object["status"] = inventory("_kagent__Namespace", "kagent_example_kagent.dev_ModelConfig")
	_, err = kustomizations.Update(t.Context(), kustomization, metav1.UpdateOptions{})
	require.NoError(t, err)
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		".sops.yaml": []byte(fmt.Sprintf("creation_rules:\n- path_regex: platform/model-manager/.*-secret[.]enc[.]yaml$\n  age: %s\n", recipient)),
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- example.yaml\n"),
		modelPath: []byte("apiVersion: kagent.dev/v1alpha3\nkind: ModelConfig\nmetadata:\n  name: example\n  namespace: kagent\nspec:\n  apiKeySecret: original-key\n"),
	})
	manager := committer(dyn, fake)
	target, err := manager.ModelKeyTarget(asPerson(), "kagent", "tenant-credential-model-aaaaa", model, Target{})
	require.NoError(t, err)
	file, err := sopsenc.EncryptSecret(sopsenc.Secret{
		Name: generatedName, Namespace: "kagent", Data: map[string][]byte{"apiKey": []byte("fixture-key")},
	}, target.Recipients)
	require.NoError(t, err)
	result, err := manager.Commit(asPerson(), Request{
		Namespace: "kagent", Existing: model, Write: []*unstructured.Unstructured{model},
		Verb: "replace-key", Subject: "example", Tool: "replace_model_key",
		ModelWrite: &ModelWrite{
			EncryptedKey: &EncryptedModelKey{Target: target, Name: generatedName, Key: "apiKey", File: file},
			Transform: func(source *unstructured.Unstructured) error {
				return unstructured.SetNestedField(source.Object, generatedName, "spec", "apiKeySecret")
			},
		},
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.PullRequest)
	require.Len(t, fake.PullRequests(), 1)
	files := fake.Files(repo, "model-manager/replace-key-example")
	require.Contains(t, string(files[modelPath]), generatedName)
	require.Equal(t, file, files["platform/model-manager/"+generatedName+"-secret.enc.yaml"])
}

// A namespace Flux does not apply has no commit target of its own: the model
// key's target is refused without one and taken from the caller's.
func TestModelKeyTargetTakesTheCallersTargetWhereFluxGivesNone(t *testing.T) {
	const recipient = "age1paesmz4xmxqzl2yjdrvz782r94grfrn56l4pxu9ec4hr9dd0p9fq7ppm2l"
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		".sops.yaml": []byte(fmt.Sprintf("creation_rules:\n- path_regex: models/model-manager/.*-secret[.]enc[.]yaml$\n  age: %s\n", recipient)),
	})
	manager := committer(cluster(obj("v1", "Namespace", "", "public-agents", nil, nil)), fake)

	_, err := manager.ModelKeyTarget(asPerson(), "public-agents", "tenant-credential-model-aaaaa", nil, Target{})
	require.ErrorIs(t, err, backend.ErrInvalid)
	require.ErrorContains(t, err, "pass repository, branch and path")

	target, err := manager.ModelKeyTarget(asPerson(), "public-agents", "tenant-credential-model-aaaaa", nil, Target{Repository: repo.String(), Branch: "main", Path: "models"})
	require.NoError(t, err)
	require.Equal(t, []string{recipient}, target.Recipients)
	require.Equal(t, repo, target.Location.Repository)
}
