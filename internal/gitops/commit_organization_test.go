package gitops

import (
	"context"
	"errors"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
)

const (
	orgNamespace  = "org-acme"
	orgFluxNS     = "flux-giantswarm"
	orgContentDir = "organizations/acme"
)

// orgKustomization is agent-platform-operator's Kustomization of the
// organization namespace: in orgFluxNS, applying orgContentDir of lab-gitops
// into orgNamespace, listing ids in its inventory.
func orgKustomization(name string, ids ...string) *unstructured.Unstructured {
	ks := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", orgFluxNS, name, nil, map[string]any{
		"path": "./" + orgContentDir, "prune": true, "targetNamespace": orgNamespace,
		"sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
	})
	ks.Object["status"] = inventory(ids...)
	return ks
}

// orgObjects are the organization namespace, which carries no Flux labels,
// the GitRepository and extra.
func orgObjects(extra ...runtime.Object) []runtime.Object {
	return append([]runtime.Object{
		obj("v1", "Namespace", "", orgNamespace, nil, nil),
		obj("source.toolkit.fluxcd.io/v1", "GitRepository", orgFluxNS, "lab-gitops", nil, map[string]any{
			"url": "https://github.com/giantswarm/lab-gitops", "ref": map[string]any{"branch": "main"},
		}),
	}, extra...)
}

func fluxClient(objs ...runtime.Object) dynamic.Interface {
	return gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{
		KustomizationGVR: "KustomizationList", GitRepositoryGVR: "GitRepositoryList", HelmReleaseGVR: "HelmReleaseList", namespaceGVR: "NamespaceList",
	}, objs...)
}

// member is the client of an organization's member on the same objects:
// every read of a Kustomization or a GitRepository is refused.
func member(objs ...runtime.Object) dynamic.Interface {
	dyn := fluxClient(objs...)
	for _, verb := range []string{"get", "list"} {
		for _, resource := range []schema.GroupVersionResource{KustomizationGVR, GitRepositoryGVR} {
			dyn.(*dynamicfake.FakeDynamicClient).PrependReactor(verb, resource.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(resource.GroupResource(), "", errors.New("no"))
			})
		}
	}
	return dyn
}

func orgModelConfig(name string, labels map[string]any) *unstructured.Unstructured {
	return obj("kagent.dev/v1alpha3", "ModelConfig", orgNamespace, name, labels, map[string]any{"provider": "Ollama", "model": "qwen3:0.6b"})
}

func asMember(ctx context.Context) context.Context {
	return context.WithValue(ctx, personKey{}, &GitHubUserAccessToken{Login: "jane", Token: "ghu_x"})
}

func TestCommitOfANewObjectInAnOrganizationNamespace(t *testing.T) {
	tests := []struct {
		name          string
		fluxNamespace string
		kustomization []runtime.Object
		want          error
		wantNone      bool
	}{
		{name: "goes to the directory of the Kustomization that applies into it", fluxNamespace: orgFluxNS, kustomization: []runtime.Object{orgKustomization("agents-acme")}},
		{name: "finds none without the Flux namespace", kustomization: []runtime.Object{orgKustomization("agents-acme")}, want: backend.ErrInvalid, wantNone: true},
		{name: "finds none where no Kustomization applies into it", fluxNamespace: orgFluxNS, want: backend.ErrInvalid, wantNone: true},
		{name: "refuses two Kustomizations that apply into it", fluxNamespace: orgFluxNS, kustomization: []runtime.Object{orgKustomization("agents-acme"), orgKustomization("other")}, want: backend.ErrConflict},
		{name: "finds none through a Flux namespace that holds no such Kustomization", fluxNamespace: "flux-elsewhere", kustomization: []runtime.Object{orgKustomization("agents-acme")}, want: backend.ErrInvalid, wantNone: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objs := orgObjects(tc.kustomization...)
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", map[string][]byte{orgContentDir + "/kustomization.yaml": []byte("resources: []\n")})
			c := committer(member(objs...), fake).WithOrganizationsFluxNamespace(fluxClient(objs...), tc.fluxNamespace)
			req := Request{Namespace: orgNamespace, Write: []*unstructured.Unstructured{orgModelConfig("qwen3-0-6b", nil)}, Verb: "create", Subject: "qwen3-0-6b", Tool: "create_model", Summary: "Creates qwen3:0.6b", DryRun: true}

			res, err := c.Commit(asMember(t.Context()), req)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Equal(t, tc.wantNone, foundNone(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, "giantswarm/lab-gitops", res.Repository)
			require.Equal(t, orgContentDir+"/model-manager", res.Directory)
			require.Equal(t, orgFluxNS+"/agents-acme", res.Kustomization)
		})
	}
}

func TestCommitOfAnExistingObjectInAnOrganizationNamespace(t *testing.T) {
	const id = orgNamespace + "_qwen3-0-6b_kagent.dev_ModelConfig"
	tests := []struct {
		name          string
		fluxNamespace string
		labels        map[string]any
		want          error
	}{
		{name: "reads the Kustomization its labels name in the Flux namespace", fluxNamespace: orgFluxNS, labels: map[string]any{LabelKustomizeName: "agents-acme", LabelKustomizeNamespace: orgFluxNS}},
		{name: "keeps the member's refused read without the Flux namespace", labels: map[string]any{LabelKustomizeName: "agents-acme", LabelKustomizeNamespace: orgFluxNS}, want: backend.ErrForbidden},
		{name: "keeps the member's refused read for labels that name another namespace", fluxNamespace: orgFluxNS, labels: map[string]any{LabelKustomizeName: "agents-acme", LabelKustomizeNamespace: "flux-elsewhere"}, want: backend.ErrForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			existing := orgModelConfig("qwen3-0-6b", tc.labels)
			ks := orgKustomization("agents-acme", id)
			elsewhere := ks.DeepCopy()
			elsewhere.SetNamespace("flux-elsewhere")
			objs := orgObjects(existing, ks, elsewhere)
			const modelPath = orgContentDir + "/model-manager/qwen3-0-6b.yaml"
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", map[string][]byte{
				orgContentDir + "/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
				orgContentDir + "/model-manager/kustomization.yaml": []byte("resources:\n- qwen3-0-6b.yaml\n"),
				modelPath: []byte("apiVersion: kagent.dev/v1alpha3\nkind: ModelConfig\nmetadata:\n  name: qwen3-0-6b\n  namespace: " + orgNamespace + "\nspec:\n  provider: Ollama\n  model: qwen3:0.6b\n"),
			})
			c := committer(member(objs...), fake).WithOrganizationsFluxNamespace(fluxClient(objs...), tc.fluxNamespace)
			desired := existing.DeepCopy()
			desired.Object["spec"] = map[string]any{"provider": "Ollama", "model": "qwen3:1.7b"}
			req := Request{Namespace: orgNamespace, Existing: existing, Write: []*unstructured.Unstructured{desired}, Verb: "update", Subject: "qwen3-0-6b", Tool: "update_model", Summary: "Updates qwen3-0-6b", DryRun: true}

			res, err := c.Commit(asMember(t.Context()), req)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, orgContentDir+"/model-manager", res.Directory)
			require.Equal(t, orgFluxNS+"/agents-acme", res.Kustomization)
		})
	}
}
