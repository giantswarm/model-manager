package gitops

import (
	"fmt"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/gitops-commit/sopsenc"
	"github.com/stretchr/testify/require"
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
	target, err := manager.ModelKeyTarget(asPerson(), "kagent", "tenant-credential-model-aaaaa")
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
