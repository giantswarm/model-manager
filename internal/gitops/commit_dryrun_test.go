package gitops

import (
	"testing"

	"github.com/giantswarm/gitops-commit/dryrun/dryruntest"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/giantswarm/model-manager/internal/backend"
)

const refusedForYou = "commit mode opens the pull request only for a change the cluster accepts from you"

var (
	modelConfigGVR = schema.GroupVersionResource{Group: "kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"}
	servingGVR     = schema.GroupVersionResource{Group: "serving.kserve.io", Version: "v1alpha2", Resource: "llminferenceservices"}
)

func refuse(t *testing.T, dyn dynamic.Interface, verb string, gvr schema.GroupVersionResource) {
	t.Helper()
	fake, ok := dyn.(*dynamicfake.FakeDynamicClient)
	require.True(t, ok, "a fake dynamic client")
	dryruntest.Refuse(fake, verb, gvr)
}

// TestCommitRefusesAWriteTheClusterRefusesTheCaller: Flux applies the merge
// with its own identity, so a caller the cluster would not let write the
// object gets no pull request, in a dry run or not.
func TestCommitRefusesAWriteTheClusterRefusesTheCaller(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		fake := forgetest.NewRemote()
		fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
		dyn := cluster()
		refuse(t, dyn, "patch", modelConfigGVR)
		req := Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b", Tool: "wire_model", Summary: "Wires qwen3:0.6b", DryRun: dryRun}
		_, err := committer(dyn, fake).Commit(asPerson(), req)
		require.ErrorIs(t, err, backend.ErrForbidden)
		assert.Contains(t, err.Error(), "apply ModelConfig kagent/qwen3-0-6b")
		assert.Contains(t, err.Error(), refusedForYou)
		assert.Empty(t, fake.PullRequests())
	}
}

// TestCommitChecksARemovalWhereTheKustomizationPrunes: where the
// Kustomization prunes, the merge deletes the object, so a caller the
// cluster would not let delete it gets no pull request; where it does not,
// the merge deletes nothing and the pull request opens.
func TestCommitChecksARemovalWhereTheKustomizationPrunes(t *testing.T) {
	for _, prune := range []bool{true, false} {
		fake := forgetest.NewRemote()
		fake.AddBranch(repo, "main", map[string][]byte{
			"platform/model-manager/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- x.yaml\n"),
			"platform/model-manager/x.yaml":             []byte("kind: ModelConfig\n"),
		})
		dyn := cluster()
		setFluxPrune(t, dyn, prune)
		refuse(t, dyn, "delete", modelConfigGVR)
		res, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{modelConfig("x")}, Verb: "unwire", Subject: "x"})
		if !prune {
			require.NoError(t, err)
			assert.NotEmpty(t, res.PullRequest)
			continue
		}
		require.ErrorIs(t, err, backend.ErrForbidden)
		assert.Contains(t, err.Error(), "prune ModelConfig kagent/x")
		assert.Empty(t, fake.PullRequests())
	}
}

// TestCommitChecksARemotePartOnItsCluster: the serving part of a remote
// target is checked with the caller's client of that cluster; a refusal
// there opens no pull request in either repository.
func TestCommitChecksARemotePartOnItsCluster(t *testing.T) {
	local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
	refuse(t, target, "patch", servingGVR)
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
	fake.AddBranch(fleet, "main", map[string][]byte{"clusters/wc/wc-out-of-band/kustomization.yaml": []byte("resources: []\n")})
	_, err := committer(local, fake).Commit(asPerson(), servingRequest(target))
	require.ErrorIs(t, err, backend.ErrForbidden)
	assert.Contains(t, err.Error(), "apply LLMInferenceService model-serving/qwen3")
	assert.Empty(t, fake.PullRequests())
}

func setFluxPrune(t *testing.T, dyn dynamic.Interface, prune bool) {
	t.Helper()
	res := dyn.Resource(KustomizationGVR).Namespace("flux-giantswarm")
	ks, err := res.Get(t.Context(), "flux", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(ks.Object, prune, "spec", "prune"))
	_, err = res.Update(t.Context(), ks, metav1.UpdateOptions{})
	require.NoError(t, err)
}
