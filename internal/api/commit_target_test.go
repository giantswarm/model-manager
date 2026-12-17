package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/dryrun/dryruntest"
	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/registry"
	"github.com/giantswarm/model-manager/internal/service"
	"github.com/giantswarm/model-manager/internal/wiring"
)

var (
	labGitops      = forge.Repository{Owner: "giantswarm", Name: "lab-gitops"}
	elsewhereRepo  = forge.Repository{Owner: "giantswarm", Name: "elsewhere"}
	modelConfigGVR = schema.GroupVersionResource{Group: wiring.KagentGroup, Version: "v1alpha3", Resource: wiring.ModelConfigResource}
)

// The inventory ids Flux records (namespace_name_group_kind) for the kagent
// Namespace and for the ModelConfig wire_model writes for qwen3:0.6b.
const (
	kagentNamespaceID = "_kagent__Namespace"
	modelConfigID     = "kagent_qwen3-0-6b_" + wiring.KagentGroup + "_ModelConfig"
)

// fluxKustomization is the Kustomization flux-giantswarm/name, which applies
// ./name of the GitRepository repo, with prune, and lists ids in its
// inventory.
func fluxKustomization(name, repo string, ids ...string) *unstructured.Unstructured {
	entries := make([]any, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"path": "./" + name, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": repo}},
		"status":   map[string]any{"inventory": map[string]any{"entries": entries}},
	}}
}

func gitRepository(repo forge.Repository) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
		"metadata": map[string]any{"name": repo.Name, "namespace": "flux-giantswarm"},
		"spec":     map[string]any{"url": "https://github.com/" + repo.String(), "ref": map[string]any{"branch": "main"}},
	}}
}

// fluxServer is the MCP server of a model-manager whose wirer (kagent) and
// commit mode read fluxClient's client. The caller holds a GitHub grant whose
// remote is fake; giantswarm/elsewhere carries the ModelConfig's file in
// model-manager's directory.
func fluxServer(t *testing.T, flux *unstructured.Unstructured, b backend.Backend) (*mcpserver.MCPServer, *forgetest.Remote, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	client := fluxClient(t, flux)
	fake := forgetest.NewRemote()
	fake.AddBranch(labGitops, "main", map[string][]byte{"flux/kustomization.yaml": []byte("resources: []\n")})
	fake.AddBranch(elsewhereRepo, "main", map[string][]byte{
		"other/kustomization.yaml":                          []byte("resources:\n- model-manager\n"),
		"other/model-manager/kustomization.yaml":            []byte("resources:\n- qwen3-0-6b.yaml\n"),
		"other/model-manager/qwen3-0-6b.yaml":               []byte("kind: ModelConfig\n"),
		"other/model-manager/tiny-llminferenceservice.yaml": []byte("kind: LLMInferenceService\n"),
	})
	if b == nil {
		fb := newFakeBackend()
		fb.models["qwen3:0.6b"] = backend.Model{Name: "qwen3:0.6b"}
		b = fb
	}
	wirer := wiring.NewKagent(client, nil, "kagent", wiring.DefaultAPIVersion, "", "kagent-model-manager")
	svc := service.New([]backend.Backend{b}, jobs.NewManager(jobs.WithAnonymousAccess(true)), wirer, &service.WiringInfo{Namespace: "kagent"}, service.Config{}, nil).
		WithCommitter(gitops.NewCommitter(func(string) (gitops.Remote, error) { return fake, nil }, func(context.Context) (dynamic.Interface, error) { return client, nil }, gitopstest.DiscoveryFor).
			WithGitHubUser("model-manager", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
				return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_x"}, nil
			}))
	return NewMCPServer(svc, buildinfo.Info{Version: "test"}), fake, client
}

// fluxClient is the cluster that kagent's ModelConfigs are written to, with
// the Flux objects that apply them: the kagent namespace, whose labels name
// the Kustomization flux-giantswarm/flux (flux, which applies ./flux of
// giantswarm/lab-gitops), the Kustomization flux-giantswarm/other, which
// applies ./other of giantswarm/elsewhere and lists none of kagent's objects,
// and the Kustomization flux-giantswarm/pending, which has recorded no
// inventory yet.
func fluxClient(t *testing.T, flux *unstructured.Unstructured) *dynamicfake.FakeDynamicClient {
	t.Helper()
	pending := fluxKustomization("pending", labGitops.Name)
	delete(pending.Object, "status")
	objs := []runtime.Object{
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": "kagent", "labels": map[string]any{gitops.LabelKustomizeName: "flux", gitops.LabelKustomizeNamespace: "flux-giantswarm"}},
		}},
		flux,
		fluxKustomization("other", elsewhereRepo.Name, "kagent_unrelated__Secret"),
		pending,
		gitRepository(labGitops),
		gitRepository(elsewhereRepo),
	}
	client := gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{
		modelConfigGVR: "ModelConfigList",
		{Group: wiring.LegacyKagentGroup, Version: "v1alpha3", Resource: wiring.ModelConfigResource}: "ModelConfigList",
		{Version: "v1", Resource: "secrets"}:                         "SecretList",
		modelConfigGVR.GroupVersion().WithResource("agents"):         "AgentList",
		modelConfigGVR.GroupVersion().WithResource("agenttemplates"): "AgentTemplateList",
		modelConfigGVR.GroupVersion().WithResource("harnesses"):      "HarnessList",
	}, objs...)
	return client
}

// labelModelConfig gives the ModelConfig kagent/qwen3-0-6b the Flux labels
// of the Kustomization flux-giantswarm/name.
func labelModelConfig(t *testing.T, client dynamic.Interface, name string) {
	t.Helper()
	res := client.Resource(modelConfigGVR).Namespace("kagent")
	mc, err := res.Get(t.Context(), "qwen3-0-6b", metav1.GetOptions{})
	require.NoError(t, err)
	labels := mc.GetLabels()
	labels[gitops.LabelKustomizeName], labels[gitops.LabelKustomizeNamespace] = name, "flux-giantswarm"
	mc.SetLabels(labels)
	_, err = res.Update(t.Context(), mc, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// A ModelConfig's Flux labels count, as applied from git and as its commit
// target, only when the Kustomization they name lists it in its inventory.
// Labels that name another Kustomization (forged), a Kustomization that does
// not list the ModelConfig, or one that is gone are written and removed live
// in mode apply, and mode commit opens no pull request, not even where the
// labels lead and git carries the file. Labels an existing Kustomization
// cannot confirm, because it has recorded no inventory yet or the caller may
// not read it, refuse the live write and name the cause.
func TestAModelConfigsFluxLabelsCountOnlyWhenItsKustomizationListsIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// labels is the Kustomization of flux-giantswarm the ModelConfig's
		// labels name; listed: flux lists it; unreadable: the caller may not
		// read Kustomizations.
		labels             string
		listed, unreadable bool
		// commit is how wire_model and unwire_model answer in mode commit,
		// empty for a pull request in giantswarm/lab-gitops; apply how they
		// answer in mode apply, empty for a live write.
		commit, apply string
		// cause is in the refusal of mode apply.
		cause string
	}{
		{name: "listed in its Kustomization's inventory", labels: "flux", listed: true, apply: "gitops_owned: ", cause: "applied from git by Kustomization flux-giantswarm/flux"},
		{name: "forged labels name another Kustomization", labels: "other", commit: "conflict: "},
		{name: "its Kustomization does not list it", labels: "flux", commit: "conflict: "},
		{name: "its Kustomization is gone", labels: "gone", commit: "conflict: "},
		{name: "its Kustomization has recorded no inventory yet", labels: "pending", commit: "invalid_request: ", apply: "gitops_owned: ", cause: "has recorded no inventory"},
		{name: "the caller may not read its Kustomization", labels: "flux", listed: true, unreadable: true, commit: "forbidden: ", apply: "forbidden: ", cause: "you may not read Kustomization flux-giantswarm/flux"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listed := []string{kagentNamespaceID}
			if tc.listed {
				listed = append(listed, modelConfigID)
			}
			srv, fake, client := fluxServer(t, fluxKustomization("flux", labGitops.Name, listed...), nil)
			text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
			require.False(t, isErr, text)
			labelModelConfig(t, client, tc.labels)
			if tc.listed {
				fake.AddBranch(labGitops, "main", map[string][]byte{
					"flux/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
					"flux/model-manager/kustomization.yaml": []byte("resources:\n- qwen3-0-6b.yaml\n"),
					"flux/model-manager/qwen3-0-6b.yaml":    []byte("kind: ModelConfig\n"),
				})
			}
			if tc.unreadable {
				client.PrependReactor("get", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(gitops.KustomizationGVR.GroupResource(), "flux", errors.New("RBAC: access denied"))
				})
			}

			for _, tool := range []string{ToolWireModel, ToolUnwireModel} {
				text, isErr := callTool(t, srv, tool, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
				if tc.commit == "" {
					require.False(t, isErr, "%s: %s", tool, text)
					continue
				}
				require.True(t, isErr, "%s: %s", tool, text)
				assert.Contains(t, text, tc.commit, tool)
			}
			for _, pr := range fake.PullRequests() {
				assert.Equal(t, labGitops, pr.Repository, "a pull request goes where the listing Kustomization's files live, never where the labels alone lead")
			}
			if tc.commit == "" {
				assert.Len(t, fake.PullRequests(), 2, "wire_model and unwire_model each open one")
			} else {
				assert.Empty(t, fake.PullRequests())
			}

			wired, wireErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
			unwired, unwireErr := callTool(t, srv, ToolUnwireModel, map[string]any{"model": "qwen3:0.6b"})
			_, getErr := client.Resource(modelConfigGVR).Namespace("kagent").Get(t.Context(), "qwen3-0-6b", metav1.GetOptions{})
			if tc.apply == "" {
				require.False(t, wireErr, wired)
				require.False(t, unwireErr, unwired)
				assert.True(t, apierrors.IsNotFound(getErr), "the ModelConfig is removed live: %v", getErr)
				return
			}
			for _, text := range []string{wired, unwired} {
				assert.Contains(t, text, tc.apply)
				assert.Contains(t, text, tc.cause)
			}
			require.NoError(t, getErr, "nothing is removed live")
		})
	}
}

// A new ModelConfig's commit target is the directory of the Kustomization
// that lists the kagent Namespace in its inventory. A Namespace whose labels
// name a Kustomization that does not list it, or one that moves its objects
// to another namespace (spec.targetNamespace), gives no target.
func TestANewModelConfigGoesWhereTheKustomizationListingItsNamespaceBuilds(t *testing.T) {
	moving := fluxKustomization("flux", labGitops.Name, kagentNamespaceID)
	require.NoError(t, unstructured.SetNestedField(moving.Object, "default", "spec", "targetNamespace"))
	for _, tc := range []struct {
		name    string
		flux    *unstructured.Unstructured
		refusal string
	}{
		{name: "its Kustomization lists the Namespace", flux: fluxKustomization("flux", labGitops.Name, kagentNamespaceID)},
		{name: "its Kustomization does not list the Namespace", flux: fluxKustomization("flux", labGitops.Name), refusal: "pass repository, branch and path"},
		{name: "its Kustomization moves objects to another namespace", flux: moving, refusal: "spec.targetNamespace default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, fake, _ := fluxServer(t, tc.flux, nil)
			text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit", "dryRun": true})
			if tc.refusal != "" {
				require.True(t, isErr, text)
				assert.Contains(t, text, "invalid_request: ")
				assert.Contains(t, text, tc.refusal)
				return
			}
			require.False(t, isErr, text)
			var plan struct {
				Commit gitops.Result `json:"commit"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &plan))
			assert.Equal(t, labGitops.String(), plan.Commit.Repository)
			assert.Equal(t, "flux/model-manager", plan.Commit.Directory)
			assert.Equal(t, "flux-giantswarm/flux", plan.Commit.Kustomization)
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// A target the caller names (repository, branch, path) is taken only where
// model-manager finds none of its own. Where it finds one, another target is
// refused with a conflict that names the one found, and the same target,
// however it is written, gets the found target with its Kustomization. A read
// that fails is an error, with a named target too.
func TestACallerNamedTargetIsTakenOnlyWhereModelManagerFindsNone(t *testing.T) {
	elsewhere := map[string]any{"repository": "giantswarm/elsewhere", "branch": "main", "path": "other"}
	found := `model-manager finds the commit target of this write itself: repository giantswarm/lab-gitops, branch main, path "flux", which the Flux Kustomization flux-giantswarm/flux applies. It takes a target that you name only where it finds none, and yours (repository giantswarm/elsewhere, branch main, path "other") is another`
	const nonGitNamespace = "Namespace kagent is applied by the Flux Kustomization flux-giantswarm/flux from the OCIRepository flux-giantswarm/models, which is not a git source: Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written"
	for _, tc := range []struct {
		name string
		// listed are the ids the Kustomization flux lists, which the kagent
		// Namespace's labels name; source, when set, the OCIRepository or
		// the missing GitRepository flux builds from; existing: the
		// ModelConfig exists, labelled as flux's, and git holds its file
		// there; forbidden: the caller may not get that resource.
		listed             []string
		source, sourceKind string
		existing           bool
		forbidden          schema.GroupResource
		target             map[string]any
		// refusal is the answer's code and text, empty for a plan in repo,
		// dir and kustomization.
		refusal, text            string
		repo, dir, kustomization string
	}{
		{name: "another target for a ModelConfig its Kustomization lists", listed: []string{kagentNamespaceID, modelConfigID}, existing: true, target: elsewhere, refusal: "conflict: ", text: found},
		{name: "another target for a new ModelConfig in a namespace its Kustomization lists", listed: []string{kagentNamespaceID}, target: elsewhere, refusal: "conflict: ", text: found},
		{name: "the found target for a ModelConfig its Kustomization lists", listed: []string{kagentNamespaceID, modelConfigID}, existing: true, target: map[string]any{"repository": "giantswarm/lab-gitops", "branch": "main", "path": "flux"}, repo: labGitops.String(), dir: "flux/model-manager", kustomization: "flux-giantswarm/flux"},
		{name: "the found target written otherwise for a new ModelConfig", listed: []string{kagentNamespaceID}, target: map[string]any{"repository": "GiantSwarm/Lab-GitOps", "branch": "main", "path": "./flux/"}, repo: labGitops.String(), dir: "flux/model-manager", kustomization: "flux-giantswarm/flux"},
		{name: "a namespace its Kustomization does not list", target: elsewhere, repo: elsewhereRepo.String(), dir: "other/model-manager"},
		{name: "a namespace the caller cannot read", listed: []string{kagentNamespaceID}, forbidden: schema.GroupResource{Resource: "namespaces"}, target: elsewhere, repo: elsewhereRepo.String(), dir: "other/model-manager"},
		{name: "a namespace whose Kustomization the caller cannot read", listed: []string{kagentNamespaceID}, forbidden: gitops.KustomizationGVR.GroupResource(), target: elsewhere, refusal: "forbidden: ", text: "you may not read Kustomization flux-giantswarm/flux"},
		{name: "a namespace whose GitRepository the caller cannot read", listed: []string{kagentNamespaceID}, forbidden: gitops.GitRepositoryGVR.GroupResource(), target: elsewhere, refusal: "forbidden: ", text: "you may not read the GitRepository that Kustomization flux-giantswarm/flux builds from"},
		{name: "a namespace its Kustomization applies from a GitRepository that is gone", listed: []string{kagentNamespaceID}, source: "gone", refusal: "invalid_request: ", text: "no commit target: flux object not found: gitrepository flux-giantswarm/gone"},
		{name: "a namespace its Kustomization applies from a GitRepository that is gone, to a target the caller names", listed: []string{kagentNamespaceID}, source: "gone", target: elsewhere, repo: elsewhereRepo.String(), dir: "other/model-manager"},
		{name: "a namespace its Kustomization applies from an OCIRepository", listed: []string{kagentNamespaceID}, source: "models", sourceKind: "OCIRepository", refusal: "invalid_request: ", text: nonGitNamespace},
		{name: "a namespace its Kustomization applies from an OCIRepository, to a target the caller names", listed: []string{kagentNamespaceID}, source: "models", sourceKind: "OCIRepository", target: elsewhere, repo: elsewhereRepo.String(), dir: "other/model-manager"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flux := fluxKustomization("flux", cmp.Or(tc.source, labGitops.Name), tc.listed...)
			if tc.sourceKind != "" {
				require.NoError(t, unstructured.SetNestedField(flux.Object, tc.sourceKind, "spec", "sourceRef", "kind"))
			}
			srv, fake, client := fluxServer(t, flux, nil)
			if tc.existing {
				text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
				require.False(t, isErr, text)
				labelModelConfig(t, client, "flux")
				fake.AddBranch(labGitops, "main", map[string][]byte{
					"flux/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
					"flux/model-manager/kustomization.yaml": []byte("resources:\n- qwen3-0-6b.yaml\n"),
					"flux/model-manager/qwen3-0-6b.yaml":    []byte("kind: ModelConfig\n"),
				})
			}
			if tc.forbidden.Resource != "" {
				client.PrependReactor("get", tc.forbidden.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(tc.forbidden, "", errors.New("RBAC: access denied"))
				})
			}
			args := map[string]any{"model": "qwen3:0.6b", "mode": "commit", "dryRun": true}
			maps.Copy(args, tc.target)
			text, isErr := callTool(t, srv, ToolWireModel, args)
			if tc.refusal != "" {
				require.True(t, isErr, text)
				assert.Contains(t, text, tc.refusal)
				assert.Contains(t, text, tc.text)
				return
			}
			require.False(t, isErr, text)
			var plan struct {
				Commit gitops.Result `json:"commit"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &plan))
			assert.Equal(t, tc.repo, plan.Commit.Repository)
			assert.Equal(t, tc.dir, plan.Commit.Directory)
			assert.Equal(t, tc.kustomization, plan.Commit.Kustomization)
		})
	}
}

// A ModelConfig that a Kustomization lists and applies from a source that is
// not git (an OCIRepository) has no file in a GitHub repository: mode commit
// refuses it, also to a target the caller names, and mode apply's refusal
// names that source instead of pointing to mode commit.
func TestAModelConfigAppliedFromANonGitSourceIsChangedInThatSource(t *testing.T) {
	const source = "ModelConfig kagent/qwen3-0-6b is applied by the Flux Kustomization flux-giantswarm/oci from the OCIRepository flux-giantswarm/models, which is not a git source"
	srv, fake, client := fluxServer(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID), nil)
	oci := fluxKustomization("oci", "models", modelConfigID)
	require.NoError(t, unstructured.SetNestedField(oci.Object, "OCIRepository", "spec", "sourceRef", "kind"))
	_, err := client.Resource(gitops.KustomizationGVR).Namespace("flux-giantswarm").Create(t.Context(), oci, metav1.CreateOptions{})
	require.NoError(t, err)
	text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
	require.False(t, isErr, text)
	labelModelConfig(t, client, "oci")

	for _, tool := range []string{ToolWireModel, ToolUnwireModel} {
		for name, target := range map[string]map[string]any{
			"no target":         {},
			"a target it names": {"repository": "giantswarm/elsewhere", "branch": "main", "path": "other"},
		} {
			args := map[string]any{"model": "qwen3:0.6b", "mode": "commit"}
			maps.Copy(args, target)
			text, isErr := callTool(t, srv, tool, args)
			require.True(t, isErr, "%s, %s: %s", tool, name, text)
			assert.Contains(t, text, "invalid_request: ", "%s, %s", tool, name)
			assert.Contains(t, text, source+": Flux applies it from there, so a file in a GitHub repository would not be applied. Change it in that source; nothing was written", "%s, %s", tool, name)
		}
		text, isErr := callTool(t, srv, tool, map[string]any{"model": "qwen3:0.6b"})
		require.True(t, isErr, "%s: %s", tool, text)
		assert.Contains(t, text, "gitops_owned: ", tool)
		assert.Contains(t, text, source+": a live write would be undone on the next reconciliation. Change it in that source", tool)
		assert.NotContains(t, text, "mode commit", tool)
	}
	text, isErr = callTool(t, srv, ToolDeleteDownloadedModel, map[string]any{"model": "qwen3:0.6b"})
	require.True(t, isErr, text)
	assert.Contains(t, text, "gitops_owned: ")
	assert.Contains(t, text, source+": a live write would be undone on the next reconciliation. Change it in that source; nothing was deleted — repeat with deleteModelConfig=false to delete the weights alone")
	assert.NotContains(t, text, "mode commit")
	assert.Empty(t, fake.PullRequests())
	_, err = client.Resource(modelConfigGVR).Namespace("kagent").Get(t.Context(), "qwen3-0-6b", metav1.GetOptions{})
	require.NoError(t, err, "nothing is removed live")
}

// remove_serving_backend's reason for a ModelConfig Flux applies is mode commit's own
// answer: "unwire it in mode commit" only where unwire_model in mode commit
// goes ahead, else the refusal unwire_model in mode commit gives, quoted as
// its, so the reason never sends the caller to a call that refuses.
func TestRemoveBackendNamesWhereAModelConfigFluxAppliesIsRemoved(t *testing.T) {
	for _, tc := range []struct {
		name   string
		owner  func(*testing.T, *dynamicfake.FakeDynamicClient)
		reason string
		// target is the commit target that the refusal asks for, with
		// which unwire_model in mode commit goes ahead; nil where none helps.
		target map[string]any
	}{
		{name: "a Kustomization from a GitRepository", owner: ownedBy("GitRepository", labGitops.Name),
			reason: "Kustomization flux-giantswarm/owner applies it from git; unwire it in mode commit first"},
		{name: "a Kustomization from an OCIRepository", owner: ownedBy("OCIRepository", "models"),
			reason: "ModelConfig kagent/qwen3-0-6b is applied by the Flux Kustomization flux-giantswarm/owner from the OCIRepository flux-giantswarm/models, which is not a git source"},
		{name: "a Kustomization from a Bucket", owner: ownedBy("Bucket", "models"),
			reason: "ModelConfig kagent/qwen3-0-6b is applied by the Flux Kustomization flux-giantswarm/owner from the Bucket flux-giantswarm/models, which is not a git source"},
		{name: "a Kustomization whose GitRepository is gone", owner: ownedBy("GitRepository", "gone"),
			reason: "no commit target: "},
		{name: "a Kustomization that has recorded no inventory", owner: func(t *testing.T, client *dynamicfake.FakeDynamicClient) { labelModelConfig(t, client, "pending") },
			reason: "pass repository, branch and path", target: map[string]any{"repository": labGitops.String(), "branch": "main", "path": "owner"}},
		{name: "a HelmRelease", owner: renderedByHelmRelease,
			reason: "the object is rendered by HelmRelease flux-giantswarm/models: change the release's values in git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fluxClient(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID))
			fake := forgetest.NewRemote()
			fake.AddBranch(labGitops, "main", map[string][]byte{
				"owner/model-manager/kustomization.yaml": []byte("resources:\n- qwen3-0-6b.yaml\n"),
				"owner/model-manager/qwen3-0-6b.yaml":    []byte("kind: ModelConfig\n"),
			})
			srv := documentBackendServer(t, client, gitops.NewCommitter(func(string) (gitops.Remote, error) { return fake, nil }, func(context.Context) (dynamic.Interface, error) { return client, nil }, gitopstest.DiscoveryFor).
				WithGitHubUser("model-manager", func(context.Context) (*gitops.GitHubUserAccessToken, error) {
					return &gitops.GitHubUserAccessToken{Login: "jane", Token: "ghu_x"}, nil
				}))
			tc.owner(t, client)

			text, isErr := callTool(t, srv, ToolRemoveServingBackend, map[string]any{"kind": "ollama", "dryRun": true})
			require.False(t, isErr, text)
			var dry struct {
				ModelConfigs []string                      `json:"modelConfigs"`
				BlockedBy    []service.BlockingModelConfig `json:"blockedBy"`
				Error        string                        `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &dry))
			assert.Empty(t, dry.ModelConfigs)
			require.Len(t, dry.BlockedBy, 1)
			blocking := dry.BlockedBy[0]
			assert.Equal(t, service.BlockingModelConfig{Model: "qwen3:0.6b", Namespace: "kagent", Name: "qwen3-0-6b", Reason: blocking.Reason}, blocking)
			assert.Contains(t, blocking.Reason, tc.reason)
			assert.Contains(t, dry.Error, "qwen3:0.6b (ModelConfig kagent/qwen3-0-6b: "+blocking.Reason+"); nothing was removed")

			unwired, unwireErr := callTool(t, srv, ToolUnwireModel, map[string]any{"model": "qwen3:0.6b", "mode": "commit", "dryRun": true})
			refusal, refused := strings.CutPrefix(blocking.Reason, "unwire_model in mode commit refuses it: ")
			if !refused {
				assert.Contains(t, blocking.Reason, "; unwire it in mode commit first")
				assert.False(t, unwireErr, "the reason sends the caller to mode commit, which goes ahead: %s", unwired)
				return
			}
			assert.True(t, unwireErr, "mode commit refuses: %s", unwired)
			assert.Contains(t, unwired, refusal, "the reason is mode commit's own refusal")
			if tc.target != nil {
				args := map[string]any{"model": "qwen3:0.6b", "mode": "commit", "dryRun": true}
				maps.Copy(args, tc.target)
				unwired, unwireErr = callTool(t, srv, ToolUnwireModel, args)
				assert.False(t, unwireErr, "the target the refusal asks for is taken: %s", unwired)
			}
		})
	}
}

// Without mode commit, remove_serving_backend's reason for a ModelConfig Flux applies
// names no mode, and names where it is removed where that is not a file in
// git that a Kustomization applies: the release's values of a HelmRelease,
// a source that is not git.
func TestRemoveBackendWithoutCommitModeNamesNoMode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		owner  func(*testing.T, *dynamicfake.FakeDynamicClient)
		reason string
	}{
		{name: "a Kustomization from a GitRepository", owner: ownedBy("GitRepository", labGitops.Name),
			reason: "Kustomization flux-giantswarm/owner applies it; remove it where Flux applies it from first (this server offers no mode commit)"},
		{name: "a Kustomization from an OCIRepository", owner: ownedBy("OCIRepository", "models"),
			reason: "Kustomization flux-giantswarm/owner applies it from the OCIRepository flux-giantswarm/models, which is not a git source; remove it from that source first"},
		{name: "a HelmRelease", owner: renderedByHelmRelease,
			reason: "HelmRelease flux-giantswarm/models renders it; change the release's values in git first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fluxClient(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID))
			srv := documentBackendServer(t, client, nil)
			tc.owner(t, client)

			text, isErr := callTool(t, srv, ToolRemoveServingBackend, map[string]any{"kind": "ollama", "dryRun": true})
			require.False(t, isErr, text)
			var dry struct {
				BlockedBy []service.BlockingModelConfig `json:"blockedBy"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &dry))
			require.Len(t, dry.BlockedBy, 1)
			assert.Equal(t, tc.reason, dry.BlockedBy[0].Reason)
			assert.NotContains(t, dry.BlockedBy[0].Reason, "mode commit first")
		})
	}
}

// ownedBy makes the Kustomization flux-giantswarm/owner, which lists the
// ModelConfig kagent/qwen3-0-6b and builds from the kind source, the owner
// that the ModelConfig's labels name.
func ownedBy(kind, source string) func(*testing.T, *dynamicfake.FakeDynamicClient) {
	return func(t *testing.T, client *dynamicfake.FakeDynamicClient) {
		t.Helper()
		owner := fluxKustomization("owner", source, modelConfigID)
		require.NoError(t, unstructured.SetNestedField(owner.Object, kind, "spec", "sourceRef", "kind"))
		_, err := client.Resource(gitops.KustomizationGVR).Namespace("flux-giantswarm").Create(t.Context(), owner, metav1.CreateOptions{})
		require.NoError(t, err)
		labelModelConfig(t, client, "owner")
	}
}

// renderedByHelmRelease gives the ModelConfig kagent/qwen3-0-6b the labels
// of the HelmRelease flux-giantswarm/models.
func renderedByHelmRelease(t *testing.T, client *dynamicfake.FakeDynamicClient) {
	t.Helper()
	res := client.Resource(modelConfigGVR).Namespace("kagent")
	mc, err := res.Get(t.Context(), "qwen3-0-6b", metav1.GetOptions{})
	require.NoError(t, err)
	labels := mc.GetLabels()
	labels[gitops.LabelHelmName], labels[gitops.LabelHelmNamespace] = "models", "flux-giantswarm"
	mc.SetLabels(labels)
	_, err = res.Update(t.Context(), mc, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// documentBackendServer is the MCP server of a model-manager whose wirer
// (kagent) reads client, with mode commit through committer (nil: not
// offered), and the backend ollama registered from its document, which
// remove_serving_backend reads (a static one is never removed), with qwen3:0.6b wired.
func documentBackendServer(t *testing.T, client dynamic.Interface, committer *gitops.Committer) *mcpserver.MCPServer {
	t.Helper()
	fb := newFakeBackend()
	fb.models["qwen3:0.6b"] = backend.Model{Name: "qwen3:0.6b"}
	wirer := wiring.NewKagent(client, nil, "kagent", wiring.DefaultAPIVersion, "", "kagent-model-manager")
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), wirer, &service.WiringInfo{Namespace: "kagent"}, service.Config{}, nil)
	if committer != nil {
		svc.WithCommitter(committer)
	}
	require.NoError(t, svc.RegisterDocument(fb, backend.SourcePerson, "model-backend-ollama"))
	documents := kubefake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "model-backend-ollama", Namespace: testNamespace, Labels: map[string]string{backend.DocumentLabel: "true"}},
		Data:       map[string]string{backend.DocumentKey: goodOllamaDocument},
	})
	store := registry.NewStore(func(context.Context) (kubernetes.Interface, error) { return documents, nil }, testNamespace)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"}, WithBackendStore(store))
	text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
	require.False(t, isErr, text)
	return srv
}

// servingBackend is the fake backend with a serving object an unload
// removes, as kserve plans it (backend.StopPlanner).
type servingBackend struct {
	*fakeBackend
	serving *unstructured.Unstructured
}

func (s servingBackend) StopPlan(context.Context, string) (*backend.StopPlan, error) {
	return &backend.StopPlan{Model: s.serving.GetName(), Objects: []*unstructured.Unstructured{s.serving}}, nil
}

// remoteServingBackend is servingBackend on a remote target, whose
// namespaces the caller's client of it reads.
type remoteServingBackend struct {
	servingBackend
	target backend.Target
	client dynamic.Interface
}

func (r remoteServingBackend) Target() *backend.Target { return r.target.Identity() }

func (r remoteServingBackend) TargetDynamic(context.Context) (dynamic.Interface, error) {
	return r.client, nil
}

func (r remoteServingBackend) TargetDiscovery(ctx context.Context) (discovery.DiscoveryInterface, error) {
	return gitopstest.DiscoveryFor(ctx)
}

// labFleet is the fleet repository of the remote target wc.
var labFleet = forge.Repository{Owner: "giantswarm", Name: "lab-fleet"}

// wcKustomization is the Kustomization org-lab/name, which applies
// ./clusters/wc/name of giantswarm/lab-fleet through the kubeconfig Secret
// secret (empty: to model-manager's own cluster), with prune, and lists ids
// in its inventory.
func wcKustomization(t *testing.T, name, secret string, ids ...string) *unstructured.Unstructured {
	t.Helper()
	ks := fluxKustomization(name, labFleet.Name, ids...)
	ks.SetNamespace("org-lab")
	require.NoError(t, unstructured.SetNestedField(ks.Object, "./clusters/wc/"+name, "spec", "path"))
	if secret != "" {
		require.NoError(t, unstructured.SetNestedField(ks.Object, secret, "spec", "kubeConfig", "secretRef", "name"))
	}
	return ks
}

// stop_serving_model in mode commit on a remote target removes the serving
// object's file where a Kustomization that applies through the target's
// kubeconfig Secret (org-<organization>/<cluster>-kubeconfig) lists it.
// Labels that name a Kustomization applying through another Secret or to
// model-manager's own cluster, or one that does not list the object, open no
// pull request, not even where they lead and git carries the file: the object
// was written live. They find no target of the object's own, so a target the
// caller names is taken; where the Kustomization lists the object, another one
// is refused. A target that names no organization finds no target, and a
// labelled object that a target the caller names does not hold is sent to
// set the organization, not to mode apply, which refuses it there.
func TestUnloadModelOnARemoteTargetCommitsWhereTheTargetsKustomizationListsIt(t *testing.T) {
	const servingID = "model-serving_tiny_serving.kserve.io_LLMInferenceService"
	elsewhere := map[string]any{"repository": elsewhereRepo.String(), "branch": "main", "path": "other"}
	for _, tc := range []struct {
		name, labels string
		// listed: the Kustomization wc-models lists the serving object.
		listed       bool
		organization string
		target       map[string]any
		// refusal is the answer's code and text, empty for a plan in repo
		// and dir, applied by kustomization.
		refusal, text            string
		repo, dir, kustomization string
	}{
		{name: "a Kustomization through the target's Secret lists it", labels: "wc-models", listed: true, organization: "lab", repo: labFleet.String(), dir: "clusters/wc/wc-models/model-manager", kustomization: "org-lab/wc-models"},
		{name: "forged labels name a Kustomization through another Secret", labels: "other-wc", organization: "lab", refusal: "conflict: ", text: "written live"},
		{name: "forged labels name a Kustomization that applies to model-manager's own cluster", labels: "mc-apps", organization: "lab", refusal: "conflict: ", text: "written live"},
		{name: "its Kustomization does not list it", labels: "wc-models", organization: "lab", refusal: "conflict: ", text: "written live"},
		{name: "its Kustomization does not list it, to a target the caller names", labels: "wc-models", organization: "lab", target: elsewhere, repo: elsewhereRepo.String(), dir: "other/model-manager"},
		{name: "a Kustomization through the target's Secret lists it, to another target the caller names", labels: "wc-models", listed: true, organization: "lab", target: elsewhere, refusal: "conflict: ",
			text: `repository giantswarm/lab-fleet, branch main, path "clusters/wc/wc-models", which the Flux Kustomization org-lab/wc-models applies`},
		{name: "the target names no organization", labels: "wc-models", listed: true, refusal: "invalid_request: ", text: "pass repository, branch and path"},
		{name: "the target names no organization, to a target the caller names that does not hold it", labels: "wc-models", listed: true, target: map[string]any{"repository": elsewhereRepo.String(), "branch": "main", "path": "missing"}, refusal: "conflict: ",
			text: "so it cannot tell whether Flux applies the object — set the target's organization: mode apply refuses an object with Flux Kustomization labels there"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serving := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "serving.kserve.io/v1alpha1", "kind": "LLMInferenceService",
				"metadata": map[string]any{"name": "tiny", "namespace": "model-serving", "labels": map[string]any{gitops.LabelKustomizeName: tc.labels, gitops.LabelKustomizeNamespace: "org-lab"}},
			}}
			target := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Namespace",
				"metadata": map[string]any{"name": "model-serving", "labels": map[string]any{gitops.LabelKustomizeName: "wc-apps", gitops.LabelKustomizeNamespace: "org-lab"}},
			}})
			dryruntest.Answer(target)
			b := remoteServingBackend{
				servingBackend: servingBackend{fakeBackend: newFakeBackend(), serving: serving},
				target:         backend.Target{Cluster: "wc", Organization: tc.organization, ServingNamespace: "model-serving"},
				client:         target,
			}
			srv, fake, client := fluxServer(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID), b)
			var models []string
			if tc.listed {
				models = append(models, servingID)
			}
			lab := gitRepository(labFleet)
			lab.SetNamespace("org-lab")
			for _, obj := range []*unstructured.Unstructured{
				lab,
				wcKustomization(t, "wc-apps", "wc-kubeconfig", "_model-serving__Namespace"),
				wcKustomization(t, "wc-models", "wc-kubeconfig", models...),
				wcKustomization(t, "other-wc", "other-kubeconfig", servingID),
				wcKustomization(t, "mc-apps", "", servingID),
			} {
				gvr := gitops.KustomizationGVR
				if obj.GetKind() == "GitRepository" {
					gvr = gitops.GitRepositoryGVR
				}
				_, err := client.Resource(gvr).Namespace("org-lab").Create(t.Context(), obj, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			files := map[string][]byte{"clusters/wc/wc-apps/kustomization.yaml": []byte("resources: []\n")}
			for _, dir := range []string{"wc-models", "other-wc", "mc-apps"} {
				files["clusters/wc/"+dir+"/kustomization.yaml"] = []byte("resources:\n- model-manager\n")
				files["clusters/wc/"+dir+"/model-manager/kustomization.yaml"] = []byte("resources:\n- tiny-llminferenceservice.yaml\n")
				files["clusters/wc/"+dir+"/model-manager/tiny-llminferenceservice.yaml"] = []byte("kind: LLMInferenceService\n")
			}
			fake.AddBranch(labFleet, "main", files)

			args := map[string]any{"model": "tiny", "mode": "commit", "dryRun": true}
			maps.Copy(args, tc.target)
			text, isErr := callTool(t, srv, ToolStopServingModel, args)
			assert.Empty(t, fake.PullRequests())
			if tc.refusal != "" {
				require.True(t, isErr, text)
				assert.Contains(t, text, tc.refusal)
				assert.Contains(t, text, tc.text)
				return
			}
			require.False(t, isErr, text)
			var plan struct {
				Commit gitops.Result `json:"commit"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &plan))
			assert.Equal(t, tc.repo, plan.Commit.Repository)
			assert.Equal(t, tc.dir, plan.Commit.Directory)
			assert.Equal(t, tc.kustomization, plan.Commit.Kustomization)
			assert.Equal(t, "wc", plan.Commit.Cluster)
		})
	}
}

// stop_serving_model in mode commit removes a serving object's file only where the
// Kustomization that lists it builds. Labels that name another Kustomization
// (forged), or one that does not list the object, open no pull request, not
// even where they lead and git carries the file: the removal follows the
// namespace's target, which holds no file, so the object was written live.
// Such labels find no target of the object's own, so a target the caller
// names is taken, as on a remote target.
func TestUnloadModelCommitsNothingWhereForgedLabelsLead(t *testing.T) {
	for _, tc := range []struct {
		name, labels string
		// target is the target the caller names, nil for none.
		target map[string]any
	}{
		{name: "forged labels name another Kustomization", labels: "other"},
		{name: "its Kustomization does not list it", labels: "flux"},
		{name: "its Kustomization does not list it, to a target the caller names", labels: "flux", target: map[string]any{"repository": elsewhereRepo.String(), "branch": "main", "path": "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serving := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "serving.kserve.io/v1alpha1", "kind": "LLMInferenceService",
				"metadata": map[string]any{"name": "tiny", "namespace": "kagent", "labels": map[string]any{gitops.LabelKustomizeName: tc.labels, gitops.LabelKustomizeNamespace: "flux-giantswarm"}},
			}}
			srv, fake, _ := fluxServer(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID), servingBackend{fakeBackend: newFakeBackend(), serving: serving})
			args := map[string]any{"model": "tiny", "mode": "commit"}
			maps.Copy(args, tc.target)
			text, isErr := callTool(t, srv, ToolStopServingModel, args)
			if tc.target != nil {
				require.False(t, isErr, text)
				var plan struct {
					Mode   string          `json:"mode"`
					Plan   *service.OpPlan `json:"plan"`
					Commit gitops.Result   `json:"commit"`
					Next   string          `json:"next"`
				}
				require.NoError(t, json.Unmarshal([]byte(text), &plan))
				assert.Equal(t, ModeCommit, plan.Mode)
				require.NotNil(t, plan.Plan, "the plan beside the pull request")
				assert.Nil(t, plan.Plan.Commit, "the pull request is answered once, beside the plan")
				assert.Equal(t, elsewhereRepo.String(), plan.Commit.Repository)
				assert.Equal(t, "other/model-manager", plan.Commit.Directory)
				assert.Equal(t, "review and merge "+plan.Commit.PullRequest+"; Flux applies it after the merge", plan.Next)
				require.Len(t, fake.PullRequests(), 1)
				assert.Equal(t, elsewhereRepo, fake.PullRequests()[0].Repository, "the pull request goes to the target the caller names")
				return
			}
			require.True(t, isErr, text)
			assert.Contains(t, text, "conflict: ")
			assert.Contains(t, text, "is not in giantswarm/lab-gitops", "the namespace's target")
			assert.Contains(t, text, "written live")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// wire_model and unwire_model in mode commit answer forbidden, name the
// refused object and open no pull request when the cluster would refuse the
// caller what Flux does with the merge: the write of the updated ModelConfig,
// and its prune.
func TestCommitModeOpensNoPullRequestForAChangeTheClusterRefusesTheCaller(t *testing.T) {
	srv, fake, client := fluxServer(t, fluxKustomization("flux", labGitops.Name, kagentNamespaceID, modelConfigID), nil)
	text, isErr := callTool(t, srv, ToolWireModel, map[string]any{"model": "qwen3:0.6b"})
	require.False(t, isErr, text)
	labelModelConfig(t, client, "flux")
	fake.AddBranch(labGitops, "main", map[string][]byte{
		"flux/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
		"flux/model-manager/kustomization.yaml": []byte("resources:\n- qwen3-0-6b.yaml\n"),
		"flux/model-manager/qwen3-0-6b.yaml":    []byte("kind: ModelConfig\n"),
	})
	dryruntest.Refuse(client, "patch", modelConfigGVR)
	dryruntest.Refuse(client, "delete", modelConfigGVR)

	for tool, refused := range map[string]string{ToolWireModel: "apply ModelConfig kagent/qwen3-0-6b", ToolUnwireModel: "prune ModelConfig kagent/qwen3-0-6b"} {
		text, isErr := callTool(t, srv, tool, map[string]any{"model": "qwen3:0.6b", "mode": "commit"})
		require.True(t, isErr, "%s: %s", tool, text)
		assert.Contains(t, text, "forbidden: ", tool)
		assert.Contains(t, text, refused, tool)
	}
	assert.Empty(t, fake.PullRequests())
}
