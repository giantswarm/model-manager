package gitops

import (
	"context"
	"fmt"
	"testing"

	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
)

// servingObject is an LLMInferenceService the Kustomization
// flux-giantswarm/models applied from git.
func servingObject() *unstructured.Unstructured {
	return obj("serving.kserve.io/v1alpha1", "LLMInferenceService", "model-serving", "tiny",
		map[string]any{LabelKustomizeName: "models", LabelKustomizeNamespace: "flux-giantswarm"}, nil)
}

// servingID is how the inventory names servingObject.
const servingID = "model-serving_tiny_serving.kserve.io_LLMInferenceService"

// kustomization is flux-giantswarm/models with the given inventory; no ids
// is an inventory recorded empty, inventory nil is none recorded.
func kustomization(inventory []string) *unstructured.Unstructured {
	ks := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-giantswarm", "models", nil, map[string]any{"path": "./models", "prune": false})
	if inventory == nil {
		return ks
	}
	entries := make([]any, 0, len(inventory))
	for _, id := range inventory {
		entries = append(entries, map[string]any{"id": id, "v": "v1alpha1"})
	}
	ks.Object["status"] = map[string]any{"inventory": map[string]any{"entries": entries}}
	return ks
}

func fluxCluster(objs ...runtime.Object) dynamic.Interface {
	return gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{KustomizationGVR: "KustomizationList"}, objs...)
}

func TestApplyingHoldsAKustomizationToItsInventory(t *testing.T) {
	models := &Owner{Kind: KindKustomization, Namespace: "flux-giantswarm", Name: "models"}
	for name, tc := range map[string]struct {
		cluster dynamic.Interface
		object  *unstructured.Unstructured
		owner   *Owner
		// unconfirmed is in the owner's Unconfirmed: why the labels stand.
		unconfirmed string
	}{
		"listed in the inventory":    {cluster: fluxCluster(kustomization([]string{"model-serving_other__Secret", servingID})), object: servingObject(), owner: models},
		"dropped from the inventory": {cluster: fluxCluster(kustomization([]string{"model-serving_other__Secret"})), object: servingObject()},
		"inventory recorded empty":   {cluster: fluxCluster(kustomization([]string{})), object: servingObject()},
		"no inventory recorded yet":  {cluster: fluxCluster(kustomization(nil)), object: servingObject(), owner: models, unconfirmed: "has recorded no inventory"},
		"kustomization gone":         {cluster: fluxCluster(), object: servingObject()},
		"rendered by a helm release": {cluster: fluxCluster(), object: obj("v1", "Secret", "kagent", "key", map[string]any{LabelHelmName: "agent-platform", LabelHelmNamespace: "giantswarm"}, nil), owner: &Owner{Kind: KindHelmRelease, Namespace: "giantswarm", Name: "agent-platform"}},
		"written live":               {cluster: fluxCluster(), object: obj("v1", "Secret", "kagent", "key", nil, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			owner, err := Applying(context.Background(), tc.cluster, tc.object)
			require.NoError(t, err)
			if owner != nil {
				if tc.unconfirmed == "" {
					assert.Empty(t, owner.Unconfirmed)
				} else {
					assert.Contains(t, owner.Unconfirmed, tc.unconfirmed)
				}
				owner.Unconfirmed = ""
			}
			assert.Equal(t, tc.owner, owner)
		})
	}
}

func TestKeptIsANonPruningKustomizationThatDroppedTheObject(t *testing.T) {
	models := &Owner{Kind: KindKustomization, Namespace: "flux-giantswarm", Name: "models"}
	pruning := kustomization([]string{})
	pruning.Object["spec"].(map[string]any)["prune"] = true
	// remote applies to another cluster (spec.kubeConfig): it never applied
	// an object of model-manager's own cluster.
	remote := func(kubeConfig map[string]any, inventory []string) runtime.Object {
		ks := kustomization(inventory)
		ks.Object["spec"].(map[string]any)["kubeConfig"] = kubeConfig
		return ks
	}
	for name, tc := range map[string]struct {
		cluster dynamic.Interface
		object  *unstructured.Unstructured
		kept    *Owner
	}{
		"dropped from the inventory":                   {fluxCluster(kustomization([]string{"model-serving_other__Secret"})), servingObject(), models},
		"inventory recorded empty":                     {fluxCluster(kustomization([]string{})), servingObject(), models},
		"listed in the inventory":                      {fluxCluster(kustomization([]string{servingID})), servingObject(), nil},
		"no inventory recorded yet":                    {fluxCluster(kustomization(nil)), servingObject(), nil},
		"the kustomization prunes":                     {fluxCluster(pruning), servingObject(), nil},
		"the object's label opts out of pruning":       {fluxCluster(pruning), pruneDisabled(servingObject(), false), models},
		"the object's annotation opts out of pruning":  {fluxCluster(pruning), pruneDisabled(servingObject(), true), models},
		"kustomization gone":                           {fluxCluster(), servingObject(), nil},
		"written live":                                 {fluxCluster(), obj("v1", "Secret", "kagent", "key", nil, nil), nil},
		"dropped by one through a kubeconfig Secret":   {fluxCluster(remote(map[string]any{"secretRef": map[string]any{"name": "wc-kubeconfig"}}, []string{"model-serving_other__Secret"})), servingObject(), nil},
		"listed by one through a kubeconfig ConfigMap": {fluxCluster(remote(map[string]any{"configMapRef": map[string]any{"name": "wc-kubeconfig"}}, []string{servingID})), servingObject(), nil},
	} {
		t.Run(name, func(t *testing.T) {
			left, err := kept(context.Background(), localReader(tc.cluster), tc.object)
			require.NoError(t, err)
			assert.Equal(t, tc.kept, left)
		})
	}
}

// pruneDisabled sets Flux's kustomize.toolkit.fluxcd.io/prune: disabled on
// obj, as an annotation or as a label.
func pruneDisabled(obj *unstructured.Unstructured, annotation bool) *unstructured.Unstructured {
	const key = "kustomize.toolkit.fluxcd.io/prune"
	if annotation {
		obj.SetAnnotations(map[string]string{key: "disabled"})
		return obj
	}
	labels := obj.GetLabels()
	labels[key] = "disabled"
	obj.SetLabels(labels)
	return obj
}

// TestKeptReadsTheKustomizationOnce: the resolver's answer tells a
// Kustomization that is gone and one that keeps the object, so kept reads
// the Kustomization once.
func TestKeptReadsTheKustomizationOnce(t *testing.T) {
	for name, cluster := range map[string]dynamic.Interface{
		"kept":               fluxCluster(kustomization([]string{})),
		"kustomization gone": fluxCluster(),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := kept(t.Context(), localReader(cluster), servingObject())
			require.NoError(t, err)
			gets := 0
			for _, action := range cluster.(*dynamicfake.FakeDynamicClient).Actions() {
				if action.GetVerb() == "get" && action.GetResource() == KustomizationGVR {
					gets++
				}
			}
			assert.Equal(t, 1, gets)
		})
	}
}

func TestApplyingReportsAKustomizationItCannotRead(t *testing.T) {
	cluster := fluxCluster(kustomization([]string{servingID}))
	cluster.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(KustomizationGVR.GroupResource(), "models", fmt.Errorf("no"))
	})
	_, err := Applying(context.Background(), cluster, servingObject())
	require.ErrorIs(t, err, backend.ErrForbidden)
	assert.Contains(t, err.Error(), "you may not read Kustomization flux-giantswarm/models, which the labels of LLMInferenceService model-serving/tiny name", "the answer names the read, not the API server's text")
}

// A Kustomization that lists the object applies it, also when the caller may
// not read the GitRepository it builds from: that read only says where the
// object's file lives.
func TestApplyingNeedsNoReadOfTheGitRepository(t *testing.T) {
	ks := kustomization([]string{servingID})
	ks.Object["spec"].(map[string]any)["sourceRef"] = map[string]any{"kind": "GitRepository", "name": "models"}
	cluster := fluxCluster(ks)
	cluster.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "gitrepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(GitRepositoryGVR.GroupResource(), "models", fmt.Errorf("no"))
	})
	owner, err := Applying(context.Background(), cluster, servingObject())
	require.NoError(t, err)
	assert.Equal(t, &Owner{Kind: KindKustomization, Namespace: "flux-giantswarm", Name: "models"}, owner)
}

// A GitRepository read that fails on the way (a connection reset, a 504)
// does not fail the views and live writes of an object its Kustomization
// lists: they ask who applies it, not where its file lives. Mode commit,
// which needs the file, still gets the error.
func TestApplyingAnswersWhenTheGitRepositoryReadFails(t *testing.T) {
	for name, readErr := range map[string]error{
		"connection reset": fmt.Errorf("connection reset by peer"),
		"504":              apierrors.NewTimeoutError("upstream", 0),
	} {
		t.Run(name, func(t *testing.T) {
			ks := kustomization([]string{servingID})
			ks.Object["spec"].(map[string]any)["sourceRef"] = map[string]any{"kind": "GitRepository", "name": "models"}
			cluster := fluxCluster(ks)
			cluster.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "gitrepositories", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, readErr
			})
			owner, err := Applying(t.Context(), cluster, servingObject())
			require.NoError(t, err)
			assert.Equal(t, &Owner{Kind: KindKustomization, Namespace: "flux-giantswarm", Name: "models"}, owner)

			err = Refuse(t.Context(), cluster, servingObject())
			require.ErrorIs(t, err, backend.ErrGitOpsOwned)
			assert.Contains(t, err.Error(), "applied from git by Kustomization flux-giantswarm/models")

			_, err = resolve(t.Context(), localReader(cluster), servingObject())
			require.ErrorContains(t, err, "read the Flux provenance of LLMInferenceService model-serving/tiny", "mode commit needs the file's location")
		})
	}
}

// The source that is not git is read from the Kustomization that confirmed
// the owner: one read of the Kustomization names it.
func TestApplyingNamesASourceThatIsNotGitFromOneRead(t *testing.T) {
	ks := kustomization([]string{servingID})
	ks.Object["spec"].(map[string]any)["sourceRef"] = map[string]any{"kind": "OCIRepository", "name": "models"}
	cluster := fluxCluster(ks)
	err := Refuse(t.Context(), cluster, servingObject())
	require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	assert.Contains(t, err.Error(), "from the OCIRepository flux-giantswarm/models, which is not a git source")
	gets := 0
	for _, action := range cluster.(*dynamicfake.FakeDynamicClient).Actions() {
		if action.GetVerb() == "get" && action.GetResource() == KustomizationGVR {
			gets++
		}
	}
	assert.Equal(t, 1, gets)
}

func TestRefuseNamesTheKustomizationStillApplying(t *testing.T) {
	ctx := context.Background()
	err := Refuse(ctx, fluxCluster(kustomization([]string{servingID})), servingObject())
	require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	assert.Contains(t, err.Error(), "LLMInferenceService model-serving/tiny is applied from git by Kustomization flux-giantswarm/models")
	assert.Contains(t, err.Error(), "mode commit")

	assert.NoError(t, Refuse(ctx, fluxCluster(kustomization([]string{})), servingObject()), "left behind by a Kustomization that does not prune: removed live")
	assert.NoError(t, Refuse(ctx, fluxCluster(), obj("v1", "Secret", "kagent", "key", nil, nil)))
}
