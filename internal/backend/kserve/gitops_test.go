package kserve

import (
	"cmp"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

// appliedFromGit serves the tiny preset and labels its serving object as
// applied by the Kustomization flux-giantswarm/models, which records the
// given inventory ids (nil: no Kustomization at all).
func appliedFromGit(t *testing.T, f *fixture, inventory []string) string {
	t.Helper()
	ctx := context.Background()
	f.shareVolume(ctx)
	f.setDiscoveryOpts(ctx, discoveryOpts{gpuPool: poolInput()})
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Preset: "tiny"}))
	return labelFromGit(t, f, "tiny", inventory)
}

// labelFromGit labels the serving object name as applied by the
// Kustomization flux-giantswarm/models, which records the given inventory ids
// (nil: no Kustomization at all).
func labelFromGit(t *testing.T, f *fixture, name string, inventory []string) string {
	t.Helper()
	ctx := context.Background()
	ns := f.b.cfg.settings(ctx).Namespace
	res := f.dyn.Resource(llmisvcGVR).Namespace(ns)
	obj, err := res.Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	labels := obj.GetLabels()
	labels[gitops.LabelKustomizeName], labels[gitops.LabelKustomizeNamespace] = "models", "flux-giantswarm"
	obj.SetLabels(labels)
	_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
	require.NoError(t, err)
	if inventory == nil {
		return ns
	}
	entries := make([]any, 0, len(inventory))
	for _, id := range inventory {
		entries = append(entries, map[string]any{"id": id, "v": "v1alpha1"})
	}
	ks := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "models", "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"path": "./models", "prune": false},
		"status":   map[string]any{"inventory": map[string]any{"entries": entries}},
	}}
	_, err = f.dyn.Resource(gitops.KustomizationGVR).Namespace("flux-giantswarm").Create(ctx, ks, metav1.CreateOptions{})
	require.NoError(t, err)
	return ns
}

func TestStopRefusesAServingObjectFluxApplies(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	ns := appliedFromGit(t, f, []string{ns(t, f) + "_tiny_serving.kserve.io_LLMInferenceService"})

	_, err := f.b.Stop(ctx, "tiny")
	require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	assert.Contains(t, err.Error(), "Kustomization flux-giantswarm/models")
	left, err := f.b.getServing(ctx, ns, "tiny")
	require.NoError(t, err)
	assert.NotNil(t, left, "the serving object stays")

	plan, err := f.b.StopPlan(ctx, "tiny")
	require.NoError(t, err)
	require.Len(t, plan.Objects, 1, "the plan lists the object, for mode commit to remove it in git")
	require.ErrorIs(t, plan.Refusal, backend.ErrGitOpsOwned, "and carries the refusal the live call answers")
	assert.Contains(t, plan.Refusal.Error(), "Kustomization flux-giantswarm/models")
}

// A serving object whose Kustomization applies it from a source that is not
// git is refused naming that source: mode commit would refuse it too.
func TestStopNamesASourceThatIsNotGit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	appliedFromGit(t, f, []string{ns(t, f) + "_tiny_serving.kserve.io_LLMInferenceService"})
	res := f.dyn.Resource(gitops.KustomizationGVR).Namespace("flux-giantswarm")
	ks, err := res.Get(ctx, "models", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedStringMap(ks.Object, map[string]string{"kind": "OCIRepository", "name": "models"}, "spec", "sourceRef"))
	_, err = res.Update(ctx, ks, metav1.UpdateOptions{})
	require.NoError(t, err)
	const source = "is applied by the Flux Kustomization flux-giantswarm/models from the OCIRepository flux-giantswarm/models, which is not a git source: a live write would be undone on the next reconciliation. Change it in that source"

	_, err = f.b.Stop(ctx, "tiny")
	require.ErrorIs(t, err, backend.ErrGitOpsOwned)
	assert.Contains(t, err.Error(), source)

	plan, err := f.b.StopPlan(ctx, "tiny")
	require.NoError(t, err)
	require.ErrorIs(t, plan.Refusal, backend.ErrGitOpsOwned)
	assert.Contains(t, plan.Refusal.Error(), source)
}

// ns is the serving namespace of the fixture.
func ns(t *testing.T, f *fixture) string {
	t.Helper()
	return f.b.cfg.settings(context.Background()).Namespace
}

func TestStopDeletesAServingObjectItsKustomizationNoLongerApplies(t *testing.T) {
	for name, inventory := range map[string][]string{
		"dropped from the inventory": {"model-serving_other_serving.kserve.io_LLMInferenceService"},
		"kustomization gone":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			ns := appliedFromGit(t, f, inventory)

			plan, err := f.b.StopPlan(ctx, "tiny")
			require.NoError(t, err)
			require.Len(t, plan.Objects, 1)
			assert.NoError(t, plan.Refusal, "the dry run plans the deletion the live call does")

			_, err = f.b.Stop(ctx, "tiny")
			require.NoError(t, err, "left behind by a Kustomization that does not prune: model-manager deletes it")
			left, err := f.b.getServing(ctx, ns, "tiny")
			require.NoError(t, err)
			assert.Nil(t, left, "the serving object is gone")
		})
	}
}

// TestTheReadAndTheLoadHoldTheOwnerToTheInventory: list_loaded reports the
// owner stop_serving_model refuses for, and a load adds copies to a serving object
// its Kustomization no longer lists, as to one written live.
func TestTheReadAndTheLoadHoldTheOwnerToTheInventory(t *testing.T) {
	for name, tc := range map[string]struct {
		inventory []string
		owned     bool
	}{
		"listed in the inventory":    {[]string{"model-serving_mid_serving.kserve.io_LLMInferenceService"}, true},
		"dropped from the inventory": {[]string{"model-serving_other_serving.kserve.io_LLMInferenceService"}, false},
		"kustomization gone":         {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := copiesFixture(t)
			_, err := f.b.Serve(ctx, backend.LoadRequest{Preset: "mid", Node: sparkA})
			require.NoError(t, err)
			require.Equal(t, "model-serving", ns(t, f), "the inventory ids name the serving namespace")
			labelFromGit(t, f, "mid", tc.inventory)

			loaded, err := f.b.ListLoaded(ctx)
			require.NoError(t, err)
			require.Len(t, loaded, 1)
			plan, err := f.b.StopPlan(ctx, "mid")
			require.NoError(t, err)
			dry, loadErr := f.b.Serve(ctx, backend.LoadRequest{Preset: "mid", Placement: backend.PlacementCopies, Nodes: []string{sparkB}, DryRun: true})
			if tc.owned {
				require.NotNil(t, loaded[0].GitOps)
				assert.Equal(t, gitops.Owner{Kind: gitops.KindKustomization, Namespace: "flux-giantswarm", Name: "models"}, *loaded[0].GitOps)
				require.ErrorIs(t, plan.Refusal, backend.ErrGitOpsOwned)
				require.ErrorIs(t, loadErr, backend.ErrConflict, "copies are added in git, not live")
				return
			}
			assert.Nil(t, loaded[0].GitOps, "left behind by its Kustomization: written live")
			require.NoError(t, plan.Refusal, "and unloaded live")
			require.NoError(t, loadErr, "and given copies live")
			require.Len(t, dry.Manifests, 1)
			assertCopies(t, dry.Manifests[0], sparkA, sparkB)
		})
	}
}

// remoteKustomization is the Kustomization org-giantswarm/name on
// model-manager's own cluster, which applies to a remote cluster through the
// kubeconfig Secret secret and lists ids in its inventory.
func remoteKustomization(name, secret string, ids ...string) *unstructured.Unstructured {
	entries := make([]any, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1alpha1"})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": "org-giantswarm"},
		"spec":     map[string]any{"path": "./" + name, "prune": true, "kubeConfig": map[string]any{"secretRef": map[string]any{"name": secret}}},
		"status":   map[string]any{"inventory": map[string]any{"entries": entries}},
	}}
}

// ownKustomization is the Kustomization namespace/name that the target's own
// Flux runs, which builds from the source kind/name (none: no sourceRef) and
// lists ids in its inventory.
func ownKustomization(namespace, name, kind, source string, ids ...string) *unstructured.Unstructured {
	ks := remoteKustomization(name, "", ids...)
	ks.SetNamespace(namespace)
	unstructured.RemoveNestedField(ks.Object, "spec", "kubeConfig")
	if kind != "" {
		_ = unstructured.SetNestedStringMap(ks.Object, map[string]string{"kind": kind, "name": source}, "spec", "sourceRef")
	}
	return ks
}

// On a remote target, list_loaded, a load that adds copies and unload in
// mode apply hold a serving object's Kustomization labels to the
// Kustomization on model-manager's own cluster that applies through the
// target's kubeconfig Secret (org-<organization>/<cluster>-kubeconfig) and
// lists the object, as mode commit does, or to one that the target's own Flux
// runs and that lists it, as before: it is reported as the owner, the load
// adds no copies live and the unload is refused. A read that one cluster
// refuses does not hide the owner the other finds. A refusal names the
// source of the Kustomization that confirmed the owner, never one of the same
// name on the other cluster. Forged labels — a Kustomization through another
// Secret, or one that does not list the object — leave the object to be
// changed live. A target without organization cannot name the Secret:
// Kustomization labels that the target's own Flux does not confirm are
// reported unconfirmed and refuse the live writes; an object without Flux
// labels is changed live as before.
func TestARemoteServingObjectsOwnerIsHeldToTheTargetsKubeconfigSecret(t *testing.T) {
	const servingID = testServingNS + "_tiny_serving.kserve.io_LLMInferenceService"
	const noOrganization = "model-manager cannot name the kubeconfig Secret through which Flux applies to cluster gpu01, as the kserve backend's target names no organization (spec.kserve.target.organization)"
	ownOCI := "LLMInferenceService model-serving/tiny is applied by the Flux Kustomization flux-system/gpu01-local from the OCIRepository flux-system/models, which is not a git source"
	for _, tc := range []struct {
		name, organization string
		// labels is the Kustomization that the serving object's labels name,
		// in labelsNamespace (default org-giantswarm); empty: no Flux labels.
		labels, labelsNamespace string
		// forbidden is the cluster whose Kustomizations the caller may not
		// get: flux (model-manager's own) or target.
		forbidden string
		// owner is the owner list_loaded reports, empty for none;
		// unconfirmed is in its Unconfirmed, empty for a confirmed one.
		owner, unconfirmed string
		// refusal is in the unload's gitops_owned refusal; empty: removed live.
		refusal []string
	}{
		{name: "a Kustomization through the target's Secret lists it", organization: "giantswarm", labels: "gpu01-models", owner: "Kustomization org-giantswarm/gpu01-models",
			refusal: []string{"LLMInferenceService model-serving/tiny is applied from git by Kustomization org-giantswarm/gpu01-models"}},
		{name: "a Kustomization that runs on the target itself lists it", organization: "giantswarm", labels: "gpu01-local", labelsNamespace: "flux-system", owner: "Kustomization flux-system/gpu01-local", refusal: []string{ownOCI}},
		{name: "a Kustomization that runs on the target itself lists it, and the target names no organization", labels: "gpu01-local", labelsNamespace: "flux-system", owner: "Kustomization flux-system/gpu01-local", refusal: []string{ownOCI}},
		{name: "a Kustomization on the target itself lists it, and the caller may not read model-manager's own cluster", organization: "giantswarm", labels: "gpu01-own", forbidden: "flux", owner: "Kustomization org-giantswarm/gpu01-own",
			refusal: []string{"LLMInferenceService model-serving/tiny is applied from git by Kustomization org-giantswarm/gpu01-own"}},
		{name: "forged labels name a Kustomization through another Secret", organization: "giantswarm", labels: "other-wc"},
		{name: "its Kustomization does not list it", organization: "giantswarm", labels: "gpu01-apps"},
		{name: "the target names no organization", labels: "gpu01-models", owner: "Kustomization org-giantswarm/gpu01-models", unconfirmed: noOrganization,
			refusal: []string{"the labels of LLMInferenceService model-serving/tiny name Kustomization org-giantswarm/gpu01-models", "use mode commit"}},
		{name: "the target names no organization, and the caller may not read the target's Kustomizations", labels: "gpu01-models", forbidden: "target", owner: "Kustomization org-giantswarm/gpu01-models", unconfirmed: noOrganization,
			refusal: []string{"the labels of LLMInferenceService model-serving/tiny name Kustomization org-giantswarm/gpu01-models", "use mode commit"}},
		{name: "the target names no organization, and the object carries no Flux labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rf := newRemoteFixture(t)
			ctx := callerContext(t)
			for _, o := range []*backend.KServeOptions{&rf.b.opts, &rf.b.cfg.opts} {
				o.Target.Organization = tc.organization
			}
			// model-manager's own cluster; flux-system/gpu01-local there shares
			// the name of the target's own and builds from another source.
			for _, ks := range []*unstructured.Unstructured{
				remoteKustomization("gpu01-models", "gpu01-kubeconfig", servingID),
				remoteKustomization("gpu01-apps", "gpu01-kubeconfig", testServingNS+"_other_serving.kserve.io_LLMInferenceService"),
				remoteKustomization("other-wc", "other-kubeconfig", servingID),
				ownKustomization("flux-system", "gpu01-local", "Bucket", "unrelated"),
			} {
				_, err := rf.flux.Resource(gitops.KustomizationGVR).Namespace(ks.GetNamespace()).Create(ctx, ks, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			// The target's own Flux: gpu01-local applies the object from an
			// OCIRepository, gpu01-own from git; gpu01-models shares the name
			// of the one on model-manager's own cluster and lists nothing.
			for _, ks := range []*unstructured.Unstructured{
				ownKustomization("flux-system", "gpu01-local", "OCIRepository", "models", servingID),
				ownKustomization("org-giantswarm", "gpu01-own", "", "", servingID),
				ownKustomization("org-giantswarm", "gpu01-models", "Bucket", "unrelated"),
			} {
				_, err := rf.dyn.Resource(gitops.KustomizationGVR).Namespace(ks.GetNamespace()).Create(ctx, ks, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			forbidden := map[string]*dynamicfake.FakeDynamicClient{"flux": rf.flux, "target": rf.dyn}
			if client := forbidden[tc.forbidden]; client != nil {
				client.PrependReactor("get", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(gitops.KustomizationGVR.GroupResource(), "", errors.New("RBAC: access denied"))
				})
			}
			require.NoError(t, rf.b.Load(ctx, backend.LoadRequest{Name: tinyRepo, Node: testGPUNode}))
			if tc.labels != "" {
				res := rf.dyn.Resource(llmisvcGVR).Namespace(testServingNS)
				obj, err := res.Get(ctx, "tiny", metav1.GetOptions{})
				require.NoError(t, err)
				labels := obj.GetLabels()
				labels[gitops.LabelKustomizeName], labels[gitops.LabelKustomizeNamespace] = tc.labels, cmp.Or(tc.labelsNamespace, "org-giantswarm")
				obj.SetLabels(labels)
				_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
				require.NoError(t, err)
			}

			loaded, err := rf.b.ListLoaded(ctx)
			require.NoError(t, err)
			require.Len(t, loaded, 1)
			if tc.owner == "" {
				assert.Nil(t, loaded[0].GitOps, "written live")
			} else {
				require.NotNil(t, loaded[0].GitOps)
				assert.Equal(t, tc.owner, loaded[0].GitOps.String())
				if tc.unconfirmed == "" {
					assert.Empty(t, loaded[0].GitOps.Unconfirmed)
				} else {
					assert.Contains(t, loaded[0].GitOps.Unconfirmed, tc.unconfirmed)
				}
			}

			_, loadErr := rf.b.Serve(ctx, backend.LoadRequest{Name: tinyRepo, Placement: backend.PlacementCopies, Nodes: []string{testCacheNode}, DryRun: true})
			if tc.owner == "" {
				require.NoError(t, loadErr, "copies are added live")
			} else {
				require.ErrorIs(t, loadErr, backend.ErrConflict, "copies are added in git, not live")
			}

			_, err = rf.b.Stop(ctx, "tiny")
			left, getErr := rf.b.getServing(ctx, testServingNS, "tiny")
			require.NoError(t, getErr)
			if len(tc.refusal) == 0 {
				require.NoError(t, err, "removed live")
				assert.Nil(t, left, "the serving object is gone")
			} else {
				require.ErrorIs(t, err, backend.ErrGitOpsOwned)
				for _, text := range tc.refusal {
					assert.Contains(t, err.Error(), text)
				}
				assert.NotNil(t, left, "nothing is removed live")
			}
			rf.assertNothingAnonymous(t)
		})
	}
}

func TestServeDryRunCreatesNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.shareVolume(ctx)
	f.setDiscoveryOpts(ctx, discoveryOpts{gpuPool: poolInput()})
	res, err := f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", DryRun: true})
	require.NoError(t, err)
	require.Len(t, res.Manifests, 1)
	assert.Equal(t, kindLLMInferenceService, res.Manifests[0].GetKind())
	assert.Equal(t, "tiny", res.Manifests[0].GetName())
	require.NotNil(t, res.Fit)
	left, err := f.b.getServing(ctx, f.b.cfg.settings(ctx).Namespace, "tiny")
	require.NoError(t, err)
	assert.Nil(t, left, "a dry run creates no serving object")

	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Preset: "tiny"}))
	created, err := f.b.getServing(ctx, f.b.cfg.settings(ctx).Namespace, "tiny")
	require.NoError(t, err)
	assert.Equal(t, res.Manifests[0].Object["spec"], created.Object["spec"], "the dry run shows what the load creates")
}

func TestStopPlanListsWithoutDeleting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.shareVolume(ctx)
	f.setDiscoveryOpts(ctx, discoveryOpts{gpuPool: poolInput()})
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Preset: "tiny"}))
	plan, err := f.b.StopPlan(ctx, "tiny")
	require.NoError(t, err)
	assert.Equal(t, tinyRepo, plan.Model)
	require.Len(t, plan.Objects, 1)
	assert.Equal(t, "tiny", plan.Objects[0].GetName())
	assert.NoError(t, plan.Refusal)
	left, err := f.b.getServing(ctx, f.b.cfg.settings(ctx).Namespace, "tiny")
	require.NoError(t, err)
	assert.NotNil(t, left)

	_, err = f.b.StopPlan(ctx, "nothing-served")
	require.ErrorIs(t, err, backend.ErrNotFound)
}
