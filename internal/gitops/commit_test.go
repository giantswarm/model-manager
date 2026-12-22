package gitops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops/gitopstest"
)

var repo = forge.Repository{Owner: "giantswarm", Name: "lab-gitops"}

func obj(apiVersion, kind, ns, name string, labels map[string]any, spec map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	if labels != nil {
		meta["labels"] = labels
	}
	o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	if spec != nil {
		o["spec"] = spec
	}
	return &unstructured.Unstructured{Object: o}
}

// cluster holds the kagent namespace applied by the Kustomization flux,
// which builds ./platform from the GitRepository of lab-gitops and lists the
// Namespace in its inventory.
func cluster(extra ...runtime.Object) dynamic.Interface {
	flux := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-giantswarm", "flux", nil, map[string]any{
		"path": "./platform", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
	})
	flux.Object["status"] = inventory("_kagent__Namespace")
	objs := append([]runtime.Object{
		obj("v1", "Namespace", "", "kagent", map[string]any{LabelKustomizeName: "flux", LabelKustomizeNamespace: "flux-giantswarm"}, nil),
		flux,
		obj("source.toolkit.fluxcd.io/v1", "GitRepository", "flux-giantswarm", "lab-gitops", nil, map[string]any{
			"url": "https://github.com/giantswarm/lab-gitops", "ref": map[string]any{"branch": "main"},
		}),
	}, extra...)
	return gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{
		KustomizationGVR: "KustomizationList", GitRepositoryGVR: "GitRepositoryList", HelmReleaseGVR: "HelmReleaseList", namespaceGVR: "NamespaceList",
	}, objs...)
}

// testApp is muster's name for the provider App the committer's refusals
// name.
const testApp = "model-manager"

// personKey carries the person's user access token in a test's context,
// where production fetches it from muster's broker.
type personKey struct{}

// committer commits through fake, whose unreachable repositories the
// person's token does not reach, with the grant asPerson put on the call's
// context (none: the person has not granted the App).
func committer(dyn dynamic.Interface, fake *forgetest.Remote, unreachable ...forge.Repository) *Committer {
	fake.UnreadableRepositories = unreachable
	return NewCommitter(func(string) (Remote, error) { return fake, nil }, func(context.Context) (dynamic.Interface, error) { return dyn, nil }, gitopstest.DiscoveryFor).
		WithGitHubUser(testApp, func(ctx context.Context) (*GitHubUserAccessToken, error) {
			gh, _ := ctx.Value(personKey{}).(*GitHubUserAccessToken)
			return gh, nil
		})
}

func asPerson() context.Context {
	return context.WithValue(context.Background(), personKey{}, &GitHubUserAccessToken{Login: "jane", Token: "ghu_x"})
}

func modelConfig(name string) *unstructured.Unstructured {
	return obj("kagent.dev/v1alpha3", "ModelConfig", "kagent", name, map[string]any{"app.kubernetes.io/managed-by": "model-manager"}, map[string]any{"provider": "Ollama", "model": "qwen3:0.6b"})
}

func TestCommitOpensThePullRequestAsThePerson(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- kagent.yaml\n")})
	c := committer(cluster(), fake)
	req := Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b", Tool: "wire_model", Summary: "Wires qwen3:0.6b"}

	dry := req
	dry.DryRun = true
	plan, err := c.Commit(asPerson(), dry)
	require.NoError(t, err)
	assert.Equal(t, "giantswarm/lab-gitops", plan.Repository)
	assert.Equal(t, "platform/model-manager", plan.Directory)
	assert.Equal(t, "flux-giantswarm/flux", plan.Kustomization)
	assert.Empty(t, plan.PullRequest)
	assert.Empty(t, fake.PullRequests(), "a dry run opens nothing")
	paths := map[string]string{}
	for _, f := range plan.Files {
		paths[f.Path] = f.Action
	}
	assert.Equal(t, map[string]string{
		"platform/model-manager/qwen3-0-6b.yaml":    "add",
		"platform/model-manager/kustomization.yaml": "add",
		"platform/kustomization.yaml":               "update",
	}, paths)

	res, err := c.Commit(asPerson(), req)
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	assert.Equal(t, "jane", res.Author)
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, "model-manager/wire-qwen3-0-6b", prs[0].Head)
	files := fake.Files(repo, "model-manager/wire-qwen3-0-6b")
	assert.Contains(t, string(files["platform/model-manager/qwen3-0-6b.yaml"]), "kind: ModelConfig")
	assert.Contains(t, string(files["platform/kustomization.yaml"]), "model-manager")
}

func TestCommitWithoutGitHubAuthorizationRefuses(t *testing.T) {
	c := committer(cluster(), forgetest.NewRemote())
	_, err := c.Commit(context.Background(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("x")}, Verb: "wire", Subject: "x"})
	require.ErrorIs(t, err, ErrAuthRequired)
	assert.Contains(t, err.Error(), "this call carries none")
}

// TestCommitAsksForTheGrant: with the user access token fetched per commit,
// a commit without a grant answers the grant the person must give and opens
// nothing; with it the pull request is opened as the person.
func TestCommitAsksForTheGrant(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- kagent.yaml\n")})
	granted := false
	c := committer(cluster(), fake).WithGitHubUser("github", func(context.Context) (*GitHubUserAccessToken, error) {
		if !granted {
			return nil, &ErrGrantRequired{App: "github", Reason: "grant it"}
		}
		return &GitHubUserAccessToken{Login: "jane", Token: "ghu_grant"}, nil
	})
	req := Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b", Tool: "wire_model", Summary: "Wires qwen3:0.6b"}

	_, err := c.Commit(context.Background(), req)
	grant, ok := errors.AsType[*ErrGrantRequired](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "github", grant.App)
	require.ErrorIs(t, err, ErrAuthRequired)
	assert.Empty(t, fake.PullRequests())

	granted = true
	res, err := c.Commit(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "jane", res.Author)
	assert.Len(t, fake.PullRequests(), 1)
}

// TestCommitWithAFetchedTokenGitHubRefuses: with the user access token
// fetched per commit, GitHub's 401 asks for the grant again as grant_required, and its
// 403 names the App by muster's name, never the server's login.
func TestCommitWithAFetchedTokenGitHubRefuses(t *testing.T) {
	user := func(context.Context) (*GitHubUserAccessToken, error) {
		return &GitHubUserAccessToken{Login: "jane", Token: "ghu_grant"}, nil
	}
	request := Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b", Tool: "wire_model", Summary: "Wires qwen3:0.6b"}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			fake := forgetest.NewRemote()
			fake.Fail = map[string]error{forge.OpReadRepository: &forge.AuthError{Op: forge.OpReadRepository, Status: status}}
			c := NewCommitter(func(string) (Remote, error) { return fake, nil }, func(context.Context) (dynamic.Interface, error) { return cluster(), nil }, gitopstest.DiscoveryFor).WithGitHubUser("model-manager", user)

			_, err := c.Commit(t.Context(), request)
			if status == http.StatusForbidden {
				require.ErrorIs(t, err, backend.ErrForbidden)
				require.NotErrorIs(t, err, ErrAuthRequired)
			} else {
				require.ErrorIs(t, err, ErrAuthRequired)
			}
			assert.Contains(t, err.Error(), "core_auth_login app=model-manager")
			assert.NotContains(t, err.Error(), "server=model-manager")
			grant, isGrant := errors.AsType[*ErrGrantRequired](err)
			require.Equal(t, status == http.StatusUnauthorized, isGrant, "%v", err)
			if isGrant {
				assert.Equal(t, "model-manager", grant.App)
			}
		})
	}
}

// TestCommitWithAFetchedGrantNamesTheGrantedApp: a repository the grant does
// not reach names the App by the grant muster keeps, not as a GitHub App
// slug.
func TestCommitWithAFetchedGrantNamesTheGrantedApp(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
	fake.UnreadableRepositories = []forge.Repository{repo}
	c := NewCommitter(func(string) (Remote, error) { return fake, nil },
		func(context.Context) (dynamic.Interface, error) { return cluster(), nil }, gitopstest.DiscoveryFor).
		WithGitHubUser("model-manager", func(context.Context) (*GitHubUserAccessToken, error) {
			return &GitHubUserAccessToken{Login: "jane", Token: "ghu_grant"}, nil
		})

	_, err := c.Commit(t.Context(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b", Tool: "wire_model", Summary: "Wires qwen3:0.6b"})
	require.ErrorIs(t, err, ErrRepositoryUnavailable)
	assert.Contains(t, err.Error(), "the GitHub App you granted in muster as model-manager (core_auth_login app=model-manager) is not installed on giantswarm/lab-gitops")
	assert.NotContains(t, err.Error(), "the GitHub App model-manager ")
}

func TestCommitRefusesAPlaintextSecret(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{})
	sec := obj("v1", "Secret", "kagent", "x-api-key", nil, nil)
	sec.Object["stringData"] = map[string]any{"OPENAI_API_KEY": "placeholder"}
	_, err := committer(cluster(), fake).Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("x"), sec}, Verb: "wire", Subject: "x"})
	require.ErrorIs(t, err, backend.ErrInvalid)
	assert.Contains(t, err.Error(), "no .sops.yaml")
	assert.Contains(t, err.Error(), "apiKeyPassthrough")
}

func TestCommitRemovalOfAnObjectWrittenLiveIsRefused(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{})
	_, err := committer(cluster(), fake).Commit(asPerson(), Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{modelConfig("x")}, Verb: "unwire", Subject: "x"})
	require.ErrorIs(t, err, backend.ErrConflict)
	assert.Contains(t, err.Error(), "written live")
}

// keptModelConfig is a ModelConfig the non-pruning Kustomization
// flux-giantswarm/models labels; inventory is that Kustomization's.
func keptModelConfig(inventory []string) (*unstructured.Unstructured, dynamic.Interface) {
	mc := modelConfig("x")
	mc.SetLabels(map[string]string{LabelKustomizeName: "models", LabelKustomizeNamespace: "flux-giantswarm"})
	return mc, cluster(kustomization(inventory))
}

func TestCommitRemovalOfAnObjectANonPruningKustomizationKeptOffersModeApply(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{})
	mc, dyn := keptModelConfig([]string{"model-serving_tiny_serving.kserve.io_LLMInferenceService"})
	req := Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{mc}, Verb: "unwire", Subject: "x"}

	_, err := committer(dyn, fake).Commit(asPerson(), req)
	require.ErrorIs(t, err, backend.ErrConflict)
	assert.Contains(t, err.Error(), "Kustomization flux-giantswarm/models does not prune it (spec.prune false, or kustomize.toolkit.fluxcd.io/prune: disabled on the object)")
	assert.Contains(t, err.Error(), "repeat the call in mode apply")
	assert.NotContains(t, err.Error(), "written live")

	dry := req
	dry.DryRun = true
	_, dryErr := committer(dyn, fake).Commit(asPerson(), dry)
	require.Error(t, dryErr)
	assert.Equal(t, err.Error(), dryErr.Error(), "the dry run answers as the live call")
	assert.Empty(t, fake.PullRequests())
}

// A removal of an object git still declares removes its file, or, where its
// Kustomization lists it from another file, names that Kustomization: mode
// apply refuses an object Flux applies, so the answer does not point there.
func TestCommitRemovalOfAnObjectGitStillDeclaresNamesWhereItIsDeclared(t *testing.T) {
	t.Run("its file in model-manager's directory", func(t *testing.T) {
		fake := forgetest.NewRemote()
		fake.AddBranch(repo, "main", map[string][]byte{
			"platform/model-manager/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- x.yaml\n"),
			"platform/model-manager/x.yaml":             []byte("kind: ModelConfig\n"),
		})
		mc, dyn := keptModelConfig([]string{})
		res, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{mc}, Verb: "unwire", Subject: "x"})
		require.NoError(t, err)
		assert.NotEmpty(t, res.PullRequest)
	})
	t.Run("listed in its Kustomization's inventory", func(t *testing.T) {
		fake := forgetest.NewRemote()
		fake.AddBranch(repo, "main", map[string][]byte{})
		mc, dyn := keptModelConfig([]string{"kagent_x_kagent.dev_ModelConfig"})
		_, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{mc}, Verb: "unwire", Subject: "x"})
		require.ErrorIs(t, err, backend.ErrConflict)
		assert.Contains(t, err.Error(), "ModelConfig kagent/x is applied from git by Kustomization flux-giantswarm/models, but not from platform/model-manager/x.yaml in giantswarm/lab-gitops on main: remove it from the file it is written in")
		assert.NotContains(t, err.Error(), "mode apply")

		owner, applyErr := Applying(t.Context(), dyn, mc)
		require.NoError(t, applyErr)
		assert.NotNil(t, owner, "mode apply refuses the object, so the answer does not send the caller there")
	})
}

func TestCommitRemovesTheFiles(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- x.yaml\n"),
		"platform/model-manager/x.yaml":             []byte("kind: ModelConfig\n"),
	})
	res, err := committer(cluster(), fake).Commit(asPerson(), Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{modelConfig("x")}, Verb: "unwire", Subject: "x"})
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	files := fake.Files(repo, "model-manager/unwire-x")
	assert.NotContains(t, files, "platform/model-manager/x.yaml")
	assert.NotContains(t, files, "platform/model-manager/kustomization.yaml", "the directory goes with its last file")
}

func TestCommitUpdatesModelFromItsGitManifest(t *testing.T) {
	model := modelConfig("x")
	model.SetLabels(map[string]string{LabelKustomizeName: "flux", LabelKustomizeNamespace: "flux-giantswarm"})
	dyn := cluster(model)
	kustomizations := dyn.Resource(KustomizationGVR).Namespace("flux-giantswarm")
	kustomization, err := kustomizations.Get(t.Context(), "flux", metav1.GetOptions{})
	require.NoError(t, err)
	kustomization.Object["status"] = inventory("_kagent__Namespace", "kagent_x_kagent.dev_ModelConfig")
	_, err = kustomizations.Update(t.Context(), kustomization, metav1.UpdateOptions{})
	require.NoError(t, err)
	const modelPath = "platform/model-manager/x.yaml"
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- x.yaml\n"),
		modelPath: []byte("apiVersion: kagent.dev/v1alpha3\nkind: ModelConfig\nmetadata:\n  name: x\n  namespace: kagent\nspec:\n  provider: OpenAI\n  model: source-model\n"),
	})
	model.Object["spec"] = map[string]any{"provider": "OpenAI", "model": "rendered-model", "openAI": map[string]any{"baseUrl": "https://gateway.example.invalid"}}
	request := Request{
		Namespace: "kagent", Existing: model, Write: []*unstructured.Unstructured{model},
		Verb: "update", Subject: "x", Tool: "update_model",
		ModelWrite: &ModelWrite{Transform: func(source *unstructured.Unstructured) error {
			source.SetAnnotations(map[string]string{"ui.giantswarm.io/display-name": "New title"})
			return nil
		}},
	}
	result, err := committer(dyn, fake).Commit(asPerson(), request)
	require.NoError(t, err)
	require.NotEmpty(t, result.PullRequest)
	raw := string(fake.Files(repo, "model-manager/update-x")[modelPath])
	require.Contains(t, raw, "source-model")
	require.Contains(t, raw, "New title")
	require.NotContains(t, raw, "gateway.example.invalid")
}

func TestCommitUpdatesTwoModelManifestsInOnePullRequest(t *testing.T) {
	first, second := modelConfig("first"), modelConfig("second")
	for _, model := range []*unstructured.Unstructured{first, second} {
		model.SetLabels(map[string]string{LabelKustomizeName: "flux", LabelKustomizeNamespace: "flux-giantswarm"})
	}
	dyn := cluster(first, second)
	kustomizations := dyn.Resource(KustomizationGVR).Namespace("flux-giantswarm")
	kustomization, err := kustomizations.Get(t.Context(), "flux", metav1.GetOptions{})
	require.NoError(t, err)
	kustomization.Object["status"] = inventory("_kagent__Namespace", "kagent_first_kagent.dev_ModelConfig", "kagent_second_kagent.dev_ModelConfig")
	_, err = kustomizations.Update(t.Context(), kustomization, metav1.UpdateOptions{})
	require.NoError(t, err)
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- first.yaml\n- second.yaml\n"),
		"platform/model-manager/first.yaml":         []byte("apiVersion: kagent.dev/v1alpha3\nkind: ModelConfig\nmetadata:\n  name: first\n  namespace: kagent\n"),
		"platform/model-manager/second.yaml":        []byte("apiVersion: kagent.dev/v1alpha3\nkind: ModelConfig\nmetadata:\n  name: second\n  namespace: kagent\n"),
	})
	result, err := committer(dyn, fake).Commit(asPerson(), Request{
		Namespace: "kagent", Existing: first, Write: []*unstructured.Unstructured{first, second},
		Verb: "set-default", Subject: "first", Tool: "set_default_model",
		ModelWrite: &ModelWrite{Others: []*unstructured.Unstructured{second}, Transform: func(source *unstructured.Unstructured) error {
			source.SetAnnotations(map[string]string{"example.com/change": source.GetName()})
			return nil
		}},
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.PullRequest)
	files := fake.Files(repo, "model-manager/set-default-first")
	require.Contains(t, string(files["platform/model-manager/first.yaml"]), "example.com/change: first")
	require.Contains(t, string(files["platform/model-manager/second.yaml"]), "example.com/change: second")
}

// A removal of a file the base does not carry, such as the file of a
// placeholder Secret that git never held, is no file of the commit: the
// answer, and the pull request body made from it, list only the files the
// commit changes.
func TestCommitListsNoRemovalOfAFileTheBaseDoesNotCarry(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		"platform/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- x.yaml\n"),
		"platform/model-manager/x.yaml":             []byte("kind: ModelConfig\n"),
	})
	secret := obj("v1", "Secret", "kagent", "x-api-key", nil, nil)
	res, err := committer(cluster(), fake).Commit(asPerson(), Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{modelConfig("x"), secret}, Verb: "unwire", Subject: "x", DryRun: true})
	require.NoError(t, err)
	actions := map[string]string{}
	for _, f := range res.Files {
		actions[f.Path] = f.Action
	}
	assert.Equal(t, map[string]string{
		"platform/kustomization.yaml":               "update",
		"platform/model-manager/kustomization.yaml": "remove",
		"platform/model-manager/x.yaml":             "remove",
	}, actions, "the Secret's file platform/model-manager/x-api-key-secret.enc.yaml is not on the base")
}

// racingRemote is a remote whose base branch gets the files meanwhile after
// the plan read its head: when forge.Open reads the head again, as when
// another pull request merges in between.
type racingRemote struct {
	*forgetest.Remote
	base, meanwhile map[string][]byte
	planned         bool
}

func (r *racingRemote) Head(ctx context.Context, repo forge.Repository, branch string) (string, error) {
	if r.planned {
		files := maps.Clone(r.base)
		maps.Copy(files, r.meanwhile)
		r.AddBranch(repo, branch, files)
	}
	r.planned = true
	return r.Remote.Head(ctx, repo, branch)
}

// A base the commit cannot land on answers conflict, names the way out and
// opens nothing: a file the commit adds that the base got after the plan read
// it (a new call plans against the new base), and a target path with two
// kustomization files, which Kustomize refuses to build.
func TestCommitAnswersABaseItCannotLandOnAsAConflict(t *testing.T) {
	for name, tc := range map[string]struct {
		// meanwhile are the files the base gets after the plan read it.
		base, meanwhile map[string][]byte
		want            []string
	}{
		"a file the commit adds lands on the base meanwhile": {
			base:      map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")},
			meanwhile: map[string][]byte{"platform/model-manager/qwen3-0-6b.yaml": []byte("kind: ModelConfig\n")},
			want:      []string{"platform/model-manager/qwen3-0-6b.yaml", "the file was added on the base meanwhile; call again"},
		},
		"two kustomization files in the target path": {
			base: map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n"), "platform/kustomization.yml": []byte("resources: []\n")},
			want: []string{`directory "platform" in giantswarm/lab-gitops contains platform/kustomization.yaml, platform/kustomization.yml`, "keep one kustomization file there"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", tc.base)
			var remote Remote = fake
			if tc.meanwhile != nil {
				remote = &racingRemote{Remote: fake, base: tc.base, meanwhile: tc.meanwhile}
			}
			c := committer(cluster(), fake)
			c.remote = func(string) (Remote, error) { return remote, nil }

			_, err := c.Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b"})
			require.ErrorIs(t, err, backend.ErrConflict)
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
			assert.Empty(t, fake.PullRequests())
			assert.Nil(t, fake.Files(repo, "model-manager/wire-qwen3-0-6b"), "no branch is created")
		})
	}
}

// TestCommitCutsTheBranchAtTheBaseItPlanned: a pull request that merges
// into the directory while the call runs changes a file the commit updates
// (the directory's kustomization.yaml). The branch starts at the commit the
// plan read, so the pull request shows the conflict instead of dropping the
// other entry.
func TestCommitCutsTheBranchAtTheBaseItPlanned(t *testing.T) {
	base := map[string][]byte{
		"platform/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- other.yaml\n"),
		"platform/model-manager/other.yaml":         []byte("kind: ModelConfig\n"),
	}
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", base)
	planned, err := fake.Head(t.Context(), repo, "main")
	require.NoError(t, err)
	remote := &racingRemote{Remote: fake, base: base, meanwhile: map[string][]byte{
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- other.yaml\n- merged.yaml\n"),
		"platform/model-manager/merged.yaml":        []byte("kind: ModelConfig\n"),
	}}
	c := committer(cluster(), fake)
	c.remote = func(string) (Remote, error) { return remote, nil }

	res, err := c.Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3-0-6b")}, Verb: "wire", Subject: "qwen3-0-6b"})
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	moved, err := fake.Head(t.Context(), repo, "main")
	require.NoError(t, err)
	require.NotEqual(t, planned, moved, "the base moved while the call ran")
	commits := fake.Commits(repo, "model-manager/wire-qwen3-0-6b")
	require.NotEmpty(t, commits)
	assert.Equal(t, planned, commits[0].Parent)
}

// failingRemote refuses to create a branch in one repository, after the
// repositories before it in name order got theirs.
type failingRemote struct {
	*forgetest.Remote
	in  forge.Repository
	err error
}

func (r failingRemote) CreateBranch(ctx context.Context, repo forge.Repository, branch, base string) error {
	if repo == r.in {
		return r.err
	}
	return r.Remote.CreateBranch(ctx, repo, branch, base)
}

// TestCommitNamesThePullRequestsItOpenedBeforeARefusal: a commit over two
// repositories whose second refuses answers that refusal and names the pull
// request the first one got, which stays open.
func TestCommitNamesThePullRequestsItOpenedBeforeARefusal(t *testing.T) {
	local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
	fake.AddBranch(fleet, "main", map[string][]byte{"clusters/wc/wc-out-of-band/kustomization.yaml": []byte("resources: []\n")})
	c := committer(local, fake)
	c.remote = func(string) (Remote, error) {
		return failingRemote{Remote: fake, in: repo, err: fmt.Errorf("create branch: %w", forge.ErrStaleBranch)}, nil
	}

	_, err := c.Commit(asPerson(), servingRequest(target))
	require.ErrorIs(t, err, forge.ErrStaleBranch)
	opened, ok := errors.AsType[*OpenedError](err)
	require.True(t, ok, "%v", err)
	require.Len(t, opened.PullRequests, 1)
	assert.Equal(t, fleet, opened.PullRequests[0].Repository)
	assert.Contains(t, err.Error(), "pull requests already open: "+opened.PullRequests[0].URL)
	assert.Len(t, fake.PullRequests(), 1)
}

// inventory is a Kustomization's status that records ids as applied
// (namespace_name_group_kind).
func inventory(ids ...string) map[string]any {
	entries := make([]any, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	return map[string]any{"inventory": map[string]any{"entries": entries}}
}

// modelConfigID is how an inventory names modelConfig(name).
func modelConfigID(name string) string { return "kagent_" + name + "_kagent.dev_ModelConfig" }

// applied is modelConfig(name) as it exists on the cluster, labelled as
// applied by the Kustomization flux-giantswarm/ks.
func applied(name, ks string) *unstructured.Unstructured {
	mc := modelConfig(name)
	mc.SetLabels(map[string]string{LabelKustomizeName: ks, LabelKustomizeNamespace: "flux-giantswarm"})
	return mc
}

// listIn makes the inventory of the Kustomization flux-giantswarm/name
// record ids.
func listIn(t *testing.T, dyn dynamic.Interface, name string, ids ...string) {
	t.Helper()
	res := dyn.Resource(KustomizationGVR).Namespace("flux-giantswarm")
	ks, err := res.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	ks.Object["status"] = inventory(ids...)
	_, err = res.Update(context.Background(), ks, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// setField sets field of the gvr object namespace/name on dyn to value.
func setField(t *testing.T, dyn dynamic.Interface, gvr schema.GroupVersionResource, namespace, name string, value any, field ...string) {
	t.Helper()
	res := dyn.Resource(gvr).Namespace(namespace)
	o, err := res.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(o.Object, value, field...))
	_, err = res.Update(t.Context(), o, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// A write never adds a second file for an object Flux applies, or may still
// apply, from another file of the same build: kustomize would fail on the
// duplicate. That holds for the target of the Kustomization that lists the
// object, and for a target the caller names when the Kustomization the labels
// name has recorded no inventory yet.
func TestCommitRefusesAnObjectFluxAppliesFromAnotherFile(t *testing.T) {
	pending := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-giantswarm", "pending", nil, map[string]any{
		"path": "./platform", "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
	})
	for name, tc := range map[string]struct {
		labels string
		target Target
	}{
		"listed by its Kustomization":               {labels: "flux"},
		"unconfirmed, to a target the caller names": {labels: "pending", target: Target{Repository: "giantswarm/lab-gitops", Branch: "main", Path: "platform"}},
	} {
		t.Run(name, func(t *testing.T) {
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", map[string][]byte{"platform/models.yaml": []byte("kind: ModelConfig\n")})
			dyn := cluster(pending)
			listIn(t, dyn, "flux", "_kagent__Namespace", modelConfigID("x"))
			_, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("x")}, Existing: applied("x", tc.labels), Target: tc.target, Verb: "wire", Subject: "x"})
			require.ErrorIs(t, err, backend.ErrConflict)
			assert.Contains(t, err.Error(), "change it in the file it is written in")
		})
	}
}

func TestCommitTargets(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(forge.Repository{Owner: "acme", Name: "fleet"}, "prod", map[string][]byte{})
	bare := gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{namespaceGVR: "NamespaceList"}, obj("v1", "Namespace", "", "kagent", nil, nil))
	c := committer(bare, fake)
	req := Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("x")}, Verb: "wire", Subject: "x", DryRun: true}

	_, err := c.Commit(asPerson(), req)
	require.ErrorIs(t, err, backend.ErrInvalid, "no provenance, no explicit target")
	assert.Contains(t, err.Error(), "pass repository, branch and path")

	req.Target = Target{Repository: "acme/fleet", Branch: "prod", Path: "clusters/a"}
	res, err := c.Commit(asPerson(), req)
	require.NoError(t, err)
	assert.Equal(t, "acme/fleet", res.Repository)
	assert.Equal(t, "clusters/a/model-manager", res.Directory)

	req.Target = Target{Repository: "acme/fleet"}
	_, err = c.Commit(asPerson(), req)
	require.ErrorIs(t, err, backend.ErrInvalid)

	rendered := obj("kagent.dev/v1alpha3", "ModelConfig", "kagent", "x", map[string]any{LabelHelmName: "agent-platform", LabelHelmNamespace: "giantswarm"}, nil)
	_, err = c.Commit(asPerson(), Request{Namespace: "kagent", Write: req.Write, Existing: rendered, Verb: "wire", Subject: "x"})
	require.ErrorIs(t, err, backend.ErrConflict)
	assert.True(t, strings.Contains(err.Error(), "release's values"))
}

func TestCommitRefusesAKustomizationThatMovesTheNamespace(t *testing.T) {
	ks := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-giantswarm", "other", nil, map[string]any{
		"path": "./x", "targetNamespace": "default", "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
	})
	ks.Object["status"] = inventory(modelConfigID("x"))
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{})
	_, err := committer(cluster(ks), fake).Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("x")}, Existing: applied("x", "other"), Verb: "wire", Subject: "x", DryRun: true})
	require.ErrorIs(t, err, backend.ErrInvalid)
	assert.Contains(t, err.Error(), "targetNamespace default")
}

// A part's object of another namespace (a load's ModelConfig beside its
// serving object) is held to the targetNamespace of the Kustomization that
// lists the part's Namespace: Flux would move it.
func TestCommitRefusesANamespacesKustomizationThatMovesAnotherNamespacesObject(t *testing.T) {
	serving := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-giantswarm", "serving", nil, map[string]any{
		"path": "./serving", "targetNamespace": "model-serving", "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
	})
	serving.Object["status"] = inventory("_model-serving__Namespace")
	dyn := cluster(serving, obj("v1", "Namespace", "", "model-serving", map[string]any{LabelKustomizeName: "serving", LabelKustomizeNamespace: "flux-giantswarm"}, nil))
	isvc := obj("serving.kserve.io/v1alpha2", "LLMInferenceService", "model-serving", "x", nil, nil)
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{})
	_, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "model-serving", Write: []*unstructured.Unstructured{isvc, modelConfig("x")}, Verb: "serve", Subject: "x", DryRun: true})
	require.ErrorIs(t, err, backend.ErrInvalid)
	assert.Contains(t, err.Error(), "targetNamespace model-serving, which would move ModelConfig x out of kagent")
}

// substitutesFromASecret is a spec.postBuild.substituteFrom that fills each
// ${...} from a Secret.
var substitutesFromASecret = []any{map[string]any{"kind": "Secret", "name": "cluster-values"}}

// untouched is a Committer on dyn that fails the test when it reaches
// GitHub: for the person's user access token (GET /user) or a repository.
func untouched(t *testing.T, dyn dynamic.Interface) *Committer {
	reached := errors.New("GitHub was reached")
	return NewCommitter(func(string) (Remote, error) {
		t.Error(reached)
		return nil, reached
	}, func(context.Context) (dynamic.Interface, error) { return dyn, nil }, gitopstest.DiscoveryFor).
		WithGitHubUser(testApp, func(context.Context) (*GitHubUserAccessToken, error) {
			t.Error(reached)
			return nil, reached
		})
}

// TestCommitRefusesAWriteIntoAKustomizationThatSubstitutesFromConfigMapsOrSecrets:
// Flux fills each ${...} in the files of a Kustomization that sets
// spec.postBuild.substituteFrom with values from ConfigMaps or Secrets that
// the person may not read. So a write into its directory is refused: of an
// object it lists, of a new object or one written live in the namespace it
// applies, and of a new object on a remote target in a namespace a
// HelmRelease renders. The dry run, the commit and TargetRefusal answer the
// same refusal, before GitHub is reached, also for the request's second part.
// A target the caller names does not take its place, also where it is that
// directory, where the Kustomization moves the objects too, and where the
// resolver finds no commit target in its source. A value that is no list is
// refused too (giantswarm/connector-manager#22, item 3).
func TestCommitRefusesAWriteIntoAKustomizationThatSubstitutesFromConfigMapsOrSecrets(t *testing.T) {
	write := []*unstructured.Unstructured{modelConfig("x")}
	// listed is a write of modelConfig x, which flux-giantswarm/flux lists,
	// to the target the caller names.
	listed := func(named Target) func(t *testing.T) (dynamic.Interface, Request) {
		return func(t *testing.T) (dynamic.Interface, Request) {
			dyn := cluster()
			listIn(t, dyn, "flux", "_kagent__Namespace", modelConfigID("x"))
			setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
			return dyn, Request{Namespace: "kagent", Write: write, Existing: applied("x", "flux"), Target: named, Verb: "wire", Subject: "x"}
		}
	}
	for _, tc := range []struct {
		name string
		// setup is the cluster and the request.
		setup func(t *testing.T) (dynamic.Interface, Request)
		// kustomization is the Kustomization the refusal names; modeApply:
		// the refusal offers mode apply (an object Flux does not apply).
		kustomization string
		modeApply     bool
	}{
		{name: "a new object", kustomization: "flux-giantswarm/flux", modeApply: true, setup: func(t *testing.T) (dynamic.Interface, Request) {
			dyn := cluster()
			setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
			return dyn, Request{Namespace: "kagent", Write: write, Verb: "wire", Subject: "x"}
		}},
		{name: "a new object, with a substituteFrom that is no list", kustomization: "flux-giantswarm/flux", modeApply: true, setup: func(t *testing.T) (dynamic.Interface, Request) {
			dyn := cluster()
			setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", map[string]any{"kind": "Secret", "name": "cluster-values"}, "spec", "postBuild", "substituteFrom")
			return dyn, Request{Namespace: "kagent", Write: write, Verb: "wire", Subject: "x"}
		}},
		{name: "an object written live, without Flux labels", kustomization: "flux-giantswarm/flux", modeApply: true, setup: func(t *testing.T) (dynamic.Interface, Request) {
			dyn := cluster()
			setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
			return dyn, Request{Namespace: "kagent", Write: write, Existing: modelConfig("x"), Verb: "wire", Subject: "x"}
		}},
		{name: "an object its Kustomization lists", kustomization: "flux-giantswarm/flux", setup: listed(Target{})},
		{name: "an object its Kustomization lists, to that directory named by the caller", kustomization: "flux-giantswarm/flux", setup: listed(Target{Repository: "giantswarm/lab-gitops", Branch: "main", Path: "platform"})},
		{name: "an object a Kustomization that moves it lists, to that directory named by the caller", kustomization: "flux-giantswarm/other", setup: func(*testing.T) (dynamic.Interface, Request) {
			other := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-giantswarm", "other", nil, map[string]any{
				"path": "./x", "targetNamespace": "default", "postBuild": map[string]any{"substituteFrom": substitutesFromASecret},
				"sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-gitops"},
			})
			other.Object["status"] = inventory(modelConfigID("x"))
			return cluster(other), Request{Namespace: "kagent", Write: write, Existing: applied("x", "other"), Target: Target{Repository: "giantswarm/lab-gitops", Branch: "main", Path: "x"}, Verb: "wire", Subject: "x"}
		}},
		{name: "a new object on a remote target, in a namespace a HelmRelease renders", kustomization: "org-lab/wc-out-of-band", modeApply: true, setup: func(t *testing.T) (dynamic.Interface, Request) {
			local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
			setField(t, local, KustomizationGVR, "org-lab", "wc-out-of-band", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
			return local, servingRequest(target)
		}},
		{name: "a new object on a remote target, to that directory named by the caller, where the source names its branch by ref.name", kustomization: "org-lab/wc-out-of-band", modeApply: true, setup: func(t *testing.T) (dynamic.Interface, Request) {
			// The resolver reads spec.ref.branch only: it finds no commit target.
			local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
			setField(t, local, KustomizationGVR, "org-lab", "wc-out-of-band", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
			setField(t, local, GitRepositoryGVR, "org-lab", "lab-fleet", map[string]any{"name": "refs/heads/main"}, "spec", "ref")
			req := servingRequest(target)
			req.Target = Target{Repository: "giantswarm/lab-fleet", Branch: "main", Path: "clusters/wc/wc-out-of-band"}
			return local, req
		}},
		{name: "the ModelConfig of a load on a remote target, the request's second part", kustomization: "flux-giantswarm/flux", modeApply: true, setup: func(t *testing.T) (dynamic.Interface, Request) {
			local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
			setField(t, local, KustomizationGVR, "flux-giantswarm", "flux", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
			return local, servingRequest(target)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dyn, req := tc.setup(t)
			c := untouched(t, dyn)
			var errs []error
			for _, dryRun := range []bool{true, false} {
				r := req
				r.DryRun = dryRun
				_, err := c.Commit(t.Context(), r)
				errs = append(errs, err)
			}
			errs = append(errs, c.TargetRefusal(t.Context(), req))
			for i, err := range errs {
				require.ErrorIs(t, err, backend.ErrInvalid, "call %d", i)
				assert.Equal(t, errs[0].Error(), err.Error(), "call %d: the dry run and TargetRefusal answer as the commit", i)
			}
			for _, want := range []string{
				"go to the directory of Kustomization " + tc.kustomization + ", which sets spec.postBuild.substituteFrom",
				"values from ConfigMaps or Secrets that you may not be able to read",
				"Remove spec.postBuild.substituteFrom from that Kustomization",
				"nothing was written",
			} {
				assert.Contains(t, errs[0].Error(), want)
			}
			if tc.modeApply {
				assert.Contains(t, errs[0].Error(), "mode apply")
			} else {
				assert.NotContains(t, errs[0].Error(), "mode apply", "mode apply refuses an object Flux applies")
			}
		})
	}
}

// TestCommitIntoAKustomizationThatSubstitutesNothingFromConfigMapsOrSecretsOpensThePullRequest:
// inline spec.postBuild.substitute values are the Kustomization's own, and an
// empty or null substituteFrom reads nothing, so a write where they apply
// opens the pull request.
func TestCommitIntoAKustomizationThatSubstitutesNothingFromConfigMapsOrSecretsOpensThePullRequest(t *testing.T) {
	for name, postBuild := range map[string]map[string]any{
		"inline substitute":       {"substitute": map[string]any{"cluster": "lab"}},
		"an empty substituteFrom": {"substitute": map[string]any{"cluster": "lab"}, "substituteFrom": []any{}},
		"a null substituteFrom":   {"substituteFrom": nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
			dyn := cluster()
			setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", postBuild, "spec", "postBuild")
			res, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("x")}, Verb: "wire", Subject: "x"})
			require.NoError(t, err)
			assert.NotEmpty(t, res.PullRequest)
		})
	}
}

// TestCommitOfARemovalFromAKustomizationThatSubstitutesFromConfigMapsOrSecretsOpensThePullRequest:
// a removal writes no text of the person into git, and a refusal would keep
// the ModelConfig there. So unwire_model in mode commit opens the pull
// request, and TargetRefusal, which names the way out of a backend's removal,
// does not refuse it.
func TestCommitOfARemovalFromAKustomizationThatSubstitutesFromConfigMapsOrSecretsOpensThePullRequest(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{
		"platform/kustomization.yaml":               []byte("resources:\n- model-manager\n"),
		"platform/model-manager/kustomization.yaml": []byte("resources:\n- x.yaml\n"),
		"platform/model-manager/x.yaml":             []byte("kind: ModelConfig\n"),
	})
	dyn := cluster()
	listIn(t, dyn, "flux", "_kagent__Namespace", modelConfigID("x"))
	setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", substitutesFromASecret, "spec", "postBuild", "substituteFrom")
	req := Request{Namespace: "kagent", Remove: []*unstructured.Unstructured{modelConfig("x")}, Existing: applied("x", "flux"), Verb: "unwire", Subject: "x"}
	c := committer(dyn, fake)

	require.NoError(t, c.TargetRefusal(t.Context(), req))
	res, err := c.Commit(asPerson(), req)
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	assert.NotContains(t, fake.Files(repo, "model-manager/unwire-x"), "platform/model-manager/x.yaml")
}

// A new object in a namespace a HelmRelease renders goes where the
// Kustomization that lists the HelmRelease builds: the HelmRelease applies no
// file of the new object, so nothing refuses its creation. A HelmRelease that
// no Kustomization lists gives no target, and so does one its Kustomization
// applies from a source that is not git: the new object is not the
// HelmRelease, so a target the caller names is taken, and without one the
// answer refuses, naming that source.
func TestCommitInANamespaceAHelmReleaseRenders(t *testing.T) {
	const releaseID = "giantswarm_agent-platform_helm.toolkit.fluxcd.io_HelmRelease"
	fleet := Target{Repository: "acme/fleet", Branch: "main", Path: "charted"}
	for name, tc := range map[string]struct {
		listed bool
		// sourceKind is the kind of source the Kustomization builds from,
		// empty for its GitRepository.
		sourceKind string
		target     Target
		// refusal is the answer's text, empty for a plan in dir, applied by
		// kustomization.
		refusal, dir, kustomization string
	}{
		"its Kustomization lists the HelmRelease": {listed: true, dir: "platform/model-manager", kustomization: "flux-giantswarm/flux"},
		"no Kustomization lists the HelmRelease":  {refusal: "HelmRelease giantswarm/agent-platform is not applied by a Flux Kustomization that lists it"},
		"its Kustomization lists the HelmRelease from an OCIRepository": {listed: true, sourceKind: "OCIRepository",
			refusal: "HelmRelease giantswarm/agent-platform is applied by the Flux Kustomization flux-giantswarm/flux from the OCIRepository flux-giantswarm/lab-gitops, which is not a git source: Flux applies it from there"},
		"its Kustomization lists the HelmRelease from an OCIRepository, to a target the caller names": {listed: true, sourceKind: "OCIRepository", target: fleet, dir: "charted/model-manager"},
	} {
		t.Run(name, func(t *testing.T) {
			dyn := cluster(
				obj("v1", "Namespace", "", "charted", map[string]any{LabelHelmName: "agent-platform", LabelHelmNamespace: "giantswarm"}, nil),
				obj("helm.toolkit.fluxcd.io/v2", "HelmRelease", "giantswarm", "agent-platform", map[string]any{LabelKustomizeName: "flux", LabelKustomizeNamespace: "flux-giantswarm"}, nil),
			)
			if tc.listed {
				listIn(t, dyn, "flux", "_kagent__Namespace", releaseID)
			}
			if tc.sourceKind != "" {
				setField(t, dyn, KustomizationGVR, "flux-giantswarm", "flux", tc.sourceKind, "spec", "sourceRef", "kind")
			}
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
			fake.AddBranch(forge.Repository{Owner: "acme", Name: "fleet"}, "main", map[string][]byte{})
			mc := obj("kagent.dev/v1alpha3", "ModelConfig", "charted", "x", nil, map[string]any{"provider": "Ollama"})
			res, err := committer(dyn, fake).Commit(asPerson(), Request{Namespace: "charted", Write: []*unstructured.Unstructured{mc}, Target: tc.target, Verb: "wire", Subject: "x", DryRun: true})
			if tc.refusal != "" {
				require.ErrorIs(t, err, backend.ErrInvalid)
				assert.Contains(t, err.Error(), tc.refusal)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.dir, res.Directory)
			assert.Equal(t, tc.kustomization, res.Kustomization)
		})
	}
}

func TestServingObjectAndItsModelConfigGetTheirOwnFiles(t *testing.T) {
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{})
	llm := obj("serving.kserve.io/v1alpha1", "LLMInferenceService", "kagent", "tiny", nil, map[string]any{"model": map[string]any{"uri": "hf://x/tiny"}})
	res, err := committer(cluster(), fake).Commit(asPerson(), Request{Namespace: "kagent", Write: []*unstructured.Unstructured{llm, modelConfig("tiny")}, Verb: "serve", Subject: "tiny", DryRun: true})
	require.NoError(t, err)
	var paths []string
	for _, f := range res.Files {
		paths = append(paths, f.Path)
	}
	assert.Contains(t, paths, "platform/model-manager/tiny-llminferenceservice.yaml")
	assert.Contains(t, paths, "platform/model-manager/tiny.yaml")
}

var fleet = forge.Repository{Owner: "giantswarm", Name: "lab-fleet"}

// remoteClusters are model-manager's own cluster — the kagent namespace of
// cluster(), a stale model-serving namespace naming a release that is gone,
// the HelmRelease rendering the target's serving namespace through the
// kubeconfig Secret wc-kubeconfig, and the Kustomizations of its namespace
// (extra) — and the target, whose model-serving namespace that release
// labels.
func remoteClusters(kustomizations ...runtime.Object) (local, target dynamic.Interface) {
	objs := append([]runtime.Object{
		obj("v1", "Namespace", "", "model-serving", map[string]any{LabelHelmName: "gone-connectivity", LabelHelmNamespace: "org-old"}, nil),
		obj("helm.toolkit.fluxcd.io/v2", "HelmRelease", "org-lab", "wc-connectivity", nil, map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc-kubeconfig"}}}),
		obj("source.toolkit.fluxcd.io/v1", "GitRepository", "org-lab", "lab-fleet", nil, map[string]any{
			"url": "https://github.com/giantswarm/lab-fleet", "ref": map[string]any{"branch": "main"},
		}),
	}, kustomizations...)
	local = cluster(objs...)
	target = gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{namespaceGVR: "NamespaceList"},
		obj("v1", "Namespace", "", "model-serving", map[string]any{LabelHelmName: "wc-connectivity", LabelHelmNamespace: "org-lab"}, nil))
	return local, target
}

func wcKustomization(name, secret string) runtime.Object {
	spec := map[string]any{"path": "./clusters/wc/" + name, "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "lab-fleet"}}
	if secret != "" {
		spec["kubeConfig"] = map[string]any{"secretRef": map[string]any{"name": secret}}
	}
	return obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "org-lab", name, nil, spec)
}

// wcKubeConfig is the Secret through which Flux applies to the target wc.
var wcKubeConfig = types.NamespacedName{Namespace: "org-lab", Name: "wc-kubeconfig"}

func servingRequest(target dynamic.Interface) Request {
	isvc := obj("serving.kserve.io/v1alpha2", "LLMInferenceService", "model-serving", "qwen3", map[string]any{"app.kubernetes.io/managed-by": "model-manager"}, map[string]any{"model": map[string]any{"name": "qwen3"}})
	return Request{
		Namespace: "model-serving", Write: []*unstructured.Unstructured{isvc},
		Cluster: &Cluster{Name: "wc", KubeConfig: &wcKubeConfig, Dynamic: func(context.Context) (dynamic.Interface, error) { return target, nil }, Discovery: gitopstest.DiscoveryFor},
		Also:    []Part{{Namespace: "kagent", Write: []*unstructured.Unstructured{modelConfig("qwen3")}}},
		Verb:    "serve", Subject: "qwen3", Tool: "serve_model", Summary: "Serves qwen3",
	}
}

// TestCommitOnARemoteTarget resolves the serving part on the target — its
// namespace read there, the Kustomization applying through the target's
// kubeconfig Secret — and the ModelConfig on model-manager's own cluster:
// two repositories, two pull requests.
func TestCommitOnARemoteTarget(t *testing.T) {
	local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"), wcKustomization("mc-apps", ""), wcKustomization("other-wc", "other-kubeconfig"))
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
	fake.AddBranch(fleet, "main", map[string][]byte{"clusters/wc/wc-out-of-band/kustomization.yaml": []byte("resources: []\n")})
	c := committer(local, fake)

	dry := servingRequest(target)
	dry.DryRun = true
	plan, err := c.Commit(asPerson(), dry)
	require.NoError(t, err)
	assert.Equal(t, "giantswarm/lab-fleet", plan.Repository)
	assert.Equal(t, "clusters/wc/wc-out-of-band/model-manager", plan.Directory)
	assert.Equal(t, "org-lab/wc-out-of-band", plan.Kustomization)
	assert.Equal(t, "wc", plan.Cluster)
	require.Len(t, plan.Also, 1)
	assert.Equal(t, "giantswarm/lab-gitops", plan.Also[0].Repository)
	assert.Equal(t, "platform/model-manager", plan.Also[0].Directory)
	assert.Empty(t, plan.Also[0].Cluster)
	assert.Empty(t, fake.PullRequests())

	res, err := c.Commit(asPerson(), servingRequest(target))
	require.NoError(t, err)
	require.NotEmpty(t, res.PullRequest)
	require.NotEmpty(t, res.Also[0].PullRequest)
	assert.NotEqual(t, res.PullRequest, res.Also[0].PullRequest)
	assert.Len(t, fake.PullRequests(), 2)
	assert.Contains(t, string(fake.Files(fleet, "model-manager/serve-qwen3")["clusters/wc/wc-out-of-band/model-manager/qwen3-llminferenceservice.yaml"]), "kind: LLMInferenceService")
	assert.Contains(t, string(fake.Files(repo, "model-manager/serve-qwen3")["platform/model-manager/qwen3.yaml"]), "kind: ModelConfig")
}

// TestCommitRefusesARepositoryTheAppIsNotInstalledOn is a remote target
// whose fleet repository the App's token does not reach: the live commit
// answers the refusal naming that repository, the serving part and the App
// before any branch; the dry run reports it on the serving part and plans
// the ModelConfig's part.
func TestCommitRefusesARepositoryTheAppIsNotInstalledOn(t *testing.T) {
	local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
	fake := forgetest.NewRemote()
	fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
	fake.AddBranch(fleet, "main", map[string][]byte{"clusters/wc/wc-out-of-band/kustomization.yaml": []byte("resources: []\n")})
	c := committer(local, fake, fleet)

	_, err := c.Commit(asPerson(), servingRequest(target))
	require.ErrorIs(t, err, ErrRepositoryUnavailable)
	for _, want := range []string{testApp, "not installed on giantswarm/lab-fleet", "LLMInferenceService files for cluster wc", "an owner of giantswarm installs the App on giantswarm/lab-fleet with contents and pull requests read and write"} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Empty(t, fake.PullRequests())
	assert.Nil(t, fake.Files(fleet, "model-manager/serve-qwen3"), "no branch is created")
	assert.Nil(t, fake.Files(repo, "model-manager/serve-qwen3"), "no branch is created")

	dry := servingRequest(target)
	dry.DryRun = true
	plan, err := c.Commit(asPerson(), dry)
	require.NoError(t, err)
	assert.Equal(t, "giantswarm/lab-fleet", plan.Repository)
	assert.Equal(t, "wc", plan.Cluster)
	assert.Contains(t, plan.Unavailable, "not installed on giantswarm/lab-fleet")
	assert.Empty(t, plan.Files)
	require.Len(t, plan.Also, 1)
	assert.Empty(t, plan.Also[0].Unavailable)
	assert.NotEmpty(t, plan.Also[0].Files)

	// The ModelConfig's repository unreachable instead: commit.also says so.
	plan, err = committer(local, fake, repo).Commit(asPerson(), dry)
	require.NoError(t, err)
	assert.Empty(t, plan.Unavailable)
	assert.Contains(t, plan.Also[0].Unavailable, "ModelConfig files for model-manager's own cluster")
}

func TestCommitOnARemoteTargetNeedsOneKustomizationApplyingThere(t *testing.T) {
	for name, ks := range map[string][]runtime.Object{
		"none":    {wcKustomization("mc-apps", "")},
		"several": {wcKustomization("wc-a", "wc-kubeconfig"), wcKustomization("wc-b", "wc-kubeconfig")},
	} {
		local, target := remoteClusters(ks...)
		fake := forgetest.NewRemote()
		_, err := committer(local, fake).Commit(asPerson(), servingRequest(target))
		require.ErrorIs(t, err, backend.ErrInvalid, name)
		assert.Contains(t, err.Error(), "wc-kubeconfig", name)
		assert.Contains(t, err.Error(), "pass repository, branch and path", name)
		assert.Empty(t, fake.PullRequests(), name)
	}
}

// servingNamespaceID is how an inventory names the target's model-serving
// Namespace.
const servingNamespaceID = "_model-serving__Namespace"

// listing is the Kustomization ks with ids recorded in its inventory.
func listing(ks runtime.Object, ids ...string) *unstructured.Unstructured {
	u := ks.(*unstructured.Unstructured)
	u.Object["status"] = inventory(ids...)
	return u
}

// labelledBy is the Flux labels of the Kustomization org-lab/name.
func labelledBy(name string) map[string]any {
	return map[string]any{LabelKustomizeName: name, LabelKustomizeNamespace: "org-lab"}
}

// A remote part's commit target is the directory of a Kustomization that
// applies through the target's kubeconfig Secret and lists the part's
// Namespace; a Namespace a HelmRelease renders goes where the one
// Kustomization applying through the HelmRelease's Secret builds, and that
// Secret must be the target's. Everything else finds none, and a target the
// caller names is taken only there: where model-manager finds one, the
// caller's must be that one. A read that fails is an error either way.
func TestARemotePartsTargetIsHeldToTheTargetsKubeconfigSecret(t *testing.T) {
	elsewhere := forge.Repository{Owner: "acme", Name: "fleet"}
	named := Target{Repository: "acme/fleet", Branch: "main", Path: "elsewhere"}
	wcApps := func() runtime.Object { return listing(wcKustomization("wc-apps", "wc-kubeconfig"), servingNamespaceID) }
	otherRelease := func() []runtime.Object {
		return []runtime.Object{
			obj("helm.toolkit.fluxcd.io/v2", "HelmRelease", "org-lab", "other-connectivity", nil, map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "other-kubeconfig"}}}),
			wcKustomization("other-wc", "other-kubeconfig"),
		}
	}
	// otherOrganization is a HelmRelease and a Kustomization of org-other
	// through a Secret named as the target's, wc-kubeconfig: org-other's own
	// cluster wc, whose directory is in lab-fleet too.
	otherOrganization := func() []runtime.Object {
		ks := wcKustomization("wc-apps", "wc-kubeconfig").(*unstructured.Unstructured)
		ks.SetNamespace("org-other")
		ks.Object["spec"].(map[string]any)["sourceRef"].(map[string]any)["namespace"] = "org-lab"
		return []runtime.Object{
			obj("helm.toolkit.fluxcd.io/v2", "HelmRelease", "org-other", "wc-connectivity", nil, map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc-kubeconfig"}}}),
			ks,
		}
	}
	otherOrganizationRelease := map[string]any{LabelHelmName: "wc-connectivity", LabelHelmNamespace: "org-other"}
	moving := listing(wcKustomization("moving", "wc-kubeconfig"), servingNamespaceID)
	require.NoError(t, unstructured.SetNestedField(moving.Object, "default", "spec", "targetNamespace"))
	for _, tc := range []struct {
		name string
		// labels are the Flux labels of the target's model-serving Namespace;
		// flux the Flux objects on model-manager's own cluster besides
		// remoteClusters'.
		labels map[string]any
		flux   []runtime.Object
		// noKubeConfig: model-manager cannot name the target's Secret.
		noKubeConfig bool
		// forbidden is a resource the caller may not get: namespaces on the
		// target, kustomizations and helmreleases on model-manager's own
		// cluster.
		forbidden string
		target    Target
		// refusal and text are the answer's error, nil for a plan in dir,
		// applied by kustomization.
		refusal            error
		text               string
		dir, kustomization string
	}{
		{name: "a Kustomization through the target's Secret lists the Namespace", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, dir: "clusters/wc/wc-apps/model-manager", kustomization: "org-lab/wc-apps"},
		{name: "a Kustomization through the target's Secret does not list the Namespace", labels: labelledBy("wc-apps"), flux: []runtime.Object{listing(wcKustomization("wc-apps", "wc-kubeconfig"))}, refusal: backend.ErrInvalid, text: "does not list it in its inventory"},
		{name: "the labels name a Kustomization through another Secret", labels: labelledBy("other-wc"), flux: []runtime.Object{listing(wcKustomization("other-wc", "other-kubeconfig"), servingNamespaceID)}, refusal: backend.ErrInvalid, text: "applies through Secret org-lab/other-kubeconfig, not through Secret org-lab/wc-kubeconfig"},
		{name: "the labels name a Kustomization that applies to model-manager's own cluster", labels: labelledBy("mc-apps"), flux: []runtime.Object{listing(wcKustomization("mc-apps", ""), servingNamespaceID)}, refusal: backend.ErrInvalid, text: "applies to its own cluster (no spec.kubeConfig), not through Secret org-lab/wc-kubeconfig"},
		{name: "a Kustomization through the target's Secret moves the objects", labels: labelledBy("moving"), flux: []runtime.Object{moving}, refusal: backend.ErrInvalid, text: "sets spec.targetNamespace default"},
		{name: "a HelmRelease through another Secret renders the Namespace", labels: map[string]any{LabelHelmName: "other-connectivity", LabelHelmNamespace: "org-lab"}, flux: otherRelease(), refusal: backend.ErrInvalid, text: "HelmRelease org-lab/other-connectivity, which does not apply through the kubeconfig Secret org-lab/wc-kubeconfig"},
		{name: "a HelmRelease of another organization through a Secret of the same name renders the Namespace", labels: otherOrganizationRelease, flux: otherOrganization(), refusal: backend.ErrInvalid, text: "HelmRelease org-other/wc-connectivity, which cannot apply through the kubeconfig Secret org-lab/wc-kubeconfig"},
		{name: "model-manager cannot name the target's Secret", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, noKubeConfig: true, refusal: backend.ErrInvalid, text: "cannot name the kubeconfig Secret through which Flux applies to cluster wc"},
		{name: "another target where a Kustomization through the target's Secret lists the Namespace", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, target: named, refusal: backend.ErrConflict,
			text: `repository giantswarm/lab-fleet, branch main, path "clusters/wc/wc-apps", which the Flux Kustomization org-lab/wc-apps applies`},
		{name: "the found target, written otherwise", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, target: Target{Repository: "GiantSwarm/Lab-Fleet", Branch: "main", Path: "./clusters/wc/wc-apps/"}, dir: "clusters/wc/wc-apps/model-manager", kustomization: "org-lab/wc-apps"},
		{name: "a named target where the labels name a Kustomization through another Secret", labels: labelledBy("other-wc"), flux: []runtime.Object{listing(wcKustomization("other-wc", "other-kubeconfig"), servingNamespaceID)}, target: named, dir: "elsewhere/model-manager"},
		{name: "a named target where a HelmRelease through another Secret renders the Namespace", labels: map[string]any{LabelHelmName: "other-connectivity", LabelHelmNamespace: "org-lab"}, flux: otherRelease(), target: named, dir: "elsewhere/model-manager"},
		{name: "a named target where a HelmRelease of another organization, which the caller may not read, renders the Namespace", labels: otherOrganizationRelease, flux: otherOrganization(), forbidden: "helmreleases", target: named, dir: "elsewhere/model-manager"},
		{name: "a named target where model-manager cannot name the target's Secret", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, noKubeConfig: true, target: named, dir: "elsewhere/model-manager"},
		{name: "a named target in a Namespace without Flux labels", flux: []runtime.Object{wcApps()}, target: named, dir: "elsewhere/model-manager"},
		{name: "a named target in a Namespace the caller cannot read", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, forbidden: "namespaces", target: named, dir: "elsewhere/model-manager"},
		{name: "a named target where the caller may not read the Namespace's Kustomization", labels: labelledBy("wc-apps"), flux: []runtime.Object{wcApps()}, forbidden: "kustomizations", target: named, refusal: backend.ErrForbidden, text: "you may not read Kustomization org-lab/wc-apps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, _ := remoteClusters(tc.flux...)
			target := namespaceOn("model-serving", tc.labels)
			switch tc.forbidden {
			case "namespaces":
				target.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(namespaceGVR.GroupResource(), "model-serving", errors.New("no"))
				})
			case "kustomizations":
				local.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "kustomizations", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(KustomizationGVR.GroupResource(), "wc-apps", errors.New("no"))
				})
			case "helmreleases":
				local.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(HelmReleaseGVR.GroupResource(), "wc-connectivity", errors.New("no"))
				})
			}
			fake := forgetest.NewRemote()
			fake.AddBranch(repo, "main", map[string][]byte{"platform/kustomization.yaml": []byte("resources: []\n")})
			fake.AddBranch(fleet, "main", map[string][]byte{})
			fake.AddBranch(elsewhere, "main", map[string][]byte{})
			req := servingRequest(target)
			req.Target, req.DryRun = tc.target, true
			if tc.noKubeConfig {
				req.Cluster.KubeConfig = nil
			}

			res, err := committer(local, fake).Commit(asPerson(), req)
			if tc.refusal != nil {
				require.ErrorIs(t, err, tc.refusal)
				assert.Contains(t, err.Error(), tc.text)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "wc", res.Cluster)
			assert.Equal(t, tc.dir, res.Directory)
			assert.Equal(t, tc.kustomization, res.Kustomization)
		})
	}
}

// A removal on a remote target of an object git no longer holds names the
// Kustomization that left it behind only where that Kustomization applies
// through the target's kubeconfig Secret and does not prune. Labels that name
// one applying through a ConfigMap, through another Secret, or through a
// Secret of the same name in another namespace do not count: the object was
// written live.
func TestARemoteRemovalNamesOnlyAKustomizationOfTheTargetThatLeftItBehind(t *testing.T) {
	const servingID = "model-serving_qwen3_serving.kserve.io_LLMInferenceService"
	nonPruning := func(name string, kubeConfig map[string]any, ids ...string) *unstructured.Unstructured {
		ks := listing(wcKustomization(name, ""), ids...)
		ks.Object["spec"].(map[string]any)["prune"] = false
		ks.Object["spec"].(map[string]any)["kubeConfig"] = kubeConfig
		return ks
	}
	wcSecret := map[string]any{"secretRef": map[string]any{"name": "wc-kubeconfig"}}
	otherOrganization := nonPruning("wc-models", wcSecret, "model-serving_other__Secret")
	otherOrganization.SetNamespace("org-other")
	for _, tc := range []struct {
		name   string
		labels map[string]any
		flux   runtime.Object
		text   string
	}{
		{name: "a Kustomization through the target's Secret dropped it", labels: labelledBy("wc-models"), flux: nonPruning("wc-models", wcSecret, "model-serving_other__Secret"),
			text: "Kustomization org-lab/wc-models does not prune it"},
		{name: "a Kustomization through a ConfigMap lists it", labels: labelledBy("wc-config"), flux: nonPruning("wc-config", map[string]any{"configMapRef": map[string]any{"name": "wc-kubeconfig"}}, servingID), text: "written live"},
		{name: "a Kustomization through another Secret dropped it", labels: labelledBy("other-wc"), flux: nonPruning("other-wc", map[string]any{"secretRef": map[string]any{"name": "other-kubeconfig"}}, "model-serving_other__Secret"), text: "written live"},
		{name: "a Kustomization of another organization through a Secret of the same name dropped it", labels: map[string]any{LabelKustomizeName: "wc-models", LabelKustomizeNamespace: "org-other"}, flux: otherOrganization, text: "written live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, _ := remoteClusters(listing(wcKustomization("wc-apps", "wc-kubeconfig"), servingNamespaceID), tc.flux)
			fake := forgetest.NewRemote()
			fake.AddBranch(fleet, "main", map[string][]byte{"clusters/wc/wc-apps/kustomization.yaml": []byte("resources: []\n")})
			isvc := obj("serving.kserve.io/v1alpha2", "LLMInferenceService", "model-serving", "qwen3", tc.labels, nil)
			req := servingRequest(namespaceOn("model-serving", labelledBy("wc-apps")))
			req.Write, req.Remove, req.Existing, req.Also = nil, []*unstructured.Unstructured{isvc}, isvc, nil

			_, err := committer(local, fake).Commit(asPerson(), req)
			require.ErrorIs(t, err, backend.ErrConflict)
			assert.Contains(t, err.Error(), tc.text)
			assert.Empty(t, fake.PullRequests())
		})
	}
}

// A removal on a remote target of an object that Flux on the target itself
// applies, from a file outside the target model-manager finds, names the
// commit target that Flux follows: mode apply refuses the object there too.
// Named, that target's file is removed; where the file is another one of
// that target, the answer asks to remove it there, not to name the target
// again.
func TestARemoteRemovalOfAnObjectTheTargetsOwnFluxAppliesNamesItsCommitTarget(t *testing.T) {
	own := forge.Repository{Owner: "acme", Name: "wc-own"}
	isvc := obj("serving.kserve.io/v1alpha2", "LLMInferenceService", "model-serving", "qwen3", map[string]any{LabelKustomizeName: "apps", LabelKustomizeNamespace: "flux-system"}, nil)
	setup := func(url string, files map[string][]byte) (dynamic.Interface, *forgetest.Remote, Request) {
		apps := obj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", "apps", nil, map[string]any{
			"path": "./apps", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "wc-own"},
		})
		apps.Object["status"] = inventory("model-serving_qwen3_serving.kserve.io_LLMInferenceService")
		target := gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{
			namespaceGVR: "NamespaceList", KustomizationGVR: "KustomizationList", GitRepositoryGVR: "GitRepositoryList",
		},
			obj("v1", "Namespace", "", "model-serving", labelledBy("wc-apps"), nil),
			apps,
			obj("source.toolkit.fluxcd.io/v1", "GitRepository", "flux-system", "wc-own", nil, map[string]any{
				"url": url, "ref": map[string]any{"branch": "main"},
			}),
		)
		local, _ := remoteClusters(listing(wcKustomization("wc-apps", "wc-kubeconfig"), servingNamespaceID))
		fake := forgetest.NewRemote()
		fake.AddBranch(fleet, "main", map[string][]byte{"clusters/wc/wc-apps/kustomization.yaml": []byte("resources: []\n")})
		fake.AddBranch(own, "main", files)
		req := servingRequest(target)
		req.Write, req.Remove, req.Existing, req.Also = nil, []*unstructured.Unstructured{isvc}, isvc, nil
		return local, fake, req
	}

	t.Run("its file in model-manager's directory of that target", func(t *testing.T) {
		local, fake, req := setup("https://github.com/acme/wc-own", map[string][]byte{
			"apps/model-manager/kustomization.yaml":             []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- qwen3-llminferenceservice.yaml\n"),
			"apps/model-manager/qwen3-llminferenceservice.yaml": []byte("kind: LLMInferenceService\n"),
		})
		_, err := committer(local, fake).Commit(asPerson(), req)
		require.ErrorIs(t, err, backend.ErrConflict)
		assert.Contains(t, err.Error(), `LLMInferenceService model-serving/qwen3 is applied by Kustomization flux-system/apps, which Flux on cluster wc runs itself from repository acme/wc-own, branch main, path "apps"`)
		assert.Contains(t, err.Error(), "pass that repository, branch and path")
		assert.NotContains(t, err.Error(), "written live")
		assert.Empty(t, fake.PullRequests())

		owner, applyErr := ApplyingOn(t.Context(), func(context.Context) (dynamic.Interface, error) { return local, nil }, req.Cluster, isvc)
		require.NoError(t, applyErr)
		assert.NotNil(t, owner, "mode apply refuses the object, so the answer does not send the caller there")

		req.Target = Target{Repository: "acme/wc-own", Branch: "main", Path: "apps"}
		res, err := committer(local, fake).Commit(asPerson(), req)
		require.NoError(t, err)
		assert.NotEmpty(t, res.PullRequest)
		assert.NotContains(t, fake.Files(own, "model-manager/unload-qwen3"), "apps/model-manager/qwen3-llminferenceservice.yaml")
	})

	t.Run("its file elsewhere in that target", func(t *testing.T) {
		local, fake, req := setup("https://github.com/acme/wc-own", map[string][]byte{
			"apps/kustomization.yaml": []byte("resources:\n- qwen3.yaml\n"),
			"apps/qwen3.yaml":         []byte("kind: LLMInferenceService\n"),
		})
		req.Target = Target{Repository: "acme/wc-own", Branch: "main", Path: "apps"}
		_, err := committer(local, fake).Commit(asPerson(), req)
		require.ErrorIs(t, err, backend.ErrConflict)
		assert.Contains(t, err.Error(), "LLMInferenceService model-serving/qwen3 is applied from git by Kustomization flux-system/apps, but not from apps/model-manager/qwen3-llminferenceservice.yaml in acme/wc-own on main: remove it from the file it is written in")
		assert.NotContains(t, err.Error(), "pass that repository")
		assert.Empty(t, fake.PullRequests())
	})

	t.Run("built from a repository that is not on GitHub", func(t *testing.T) {
		local, fake, req := setup("https://gitlab.example/acme/wc-own", nil)
		_, err := committer(local, fake).Commit(asPerson(), req)
		require.ErrorIs(t, err, backend.ErrConflict)
		assert.Contains(t, err.Error(), "LLMInferenceService model-serving/qwen3 is applied by Kustomization flux-system/apps, which Flux on cluster wc runs itself, and model-manager finds no commit target for it (")
		assert.Contains(t, err.Error(), "remove it from the file it is written in")
		assert.NotContains(t, err.Error(), "pass that repository")
	})
}

// namespaceOn is a cluster holding the Namespace name with labels: a remote
// target's, or one whose Flux labels name an owner that is gone, what
// disable_model_serving leaves behind.
func namespaceOn(name string, labels map[string]any) dynamic.Interface {
	return gitopstest.NewFakeDynamicClient(map[schema.GroupVersionResource]string{namespaceGVR: "NamespaceList"},
		obj("v1", "Namespace", "", name, labels, nil))
}

func TestCommitRefusesANamespaceWhoseOwnerIsGone(t *testing.T) {
	gone := map[string]map[string]any{
		"HelmRelease":   {LabelHelmName: "wc-connectivity", LabelHelmNamespace: "org-old"},
		"Kustomization": {LabelKustomizeName: "wc-apps", LabelKustomizeNamespace: "org-old"},
	}
	for kind, labels := range gone {
		t.Run("local "+kind, func(t *testing.T) {
			fake := forgetest.NewRemote()
			local := cluster(obj("v1", "Namespace", "", "model-serving", labels, nil))
			isvc := obj("serving.kserve.io/v1alpha2", "LLMInferenceService", "model-serving", "qwen3", nil, nil)
			_, err := committer(local, fake).Commit(asPerson(), Request{Namespace: "model-serving", Write: []*unstructured.Unstructured{isvc}, Verb: "serve", Subject: "qwen3"})
			require.ErrorIs(t, err, backend.ErrInvalid)
			assert.Contains(t, err.Error(), "namespace model-serving on model-manager's own cluster")
			assert.Contains(t, err.Error(), kind+" org-old/")
			assert.Contains(t, err.Error(), "does not exist")
			assert.Contains(t, err.Error(), "pass repository, branch and path")
			assert.Empty(t, fake.PullRequests())
		})
		t.Run("remote "+kind, func(t *testing.T) {
			local, _ := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
			fake := forgetest.NewRemote()
			_, err := committer(local, fake).Commit(asPerson(), servingRequest(namespaceOn("model-serving", labels)))
			require.ErrorIs(t, err, backend.ErrInvalid)
			assert.Contains(t, err.Error(), "namespace model-serving on cluster wc")
			assert.Contains(t, err.Error(), kind+" org-old/")
			assert.Contains(t, err.Error(), "pass repository, branch and path")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

func TestCommitKeepsOtherOwnerReadErrors(t *testing.T) {
	local, target := remoteClusters(wcKustomization("wc-out-of-band", "wc-kubeconfig"))
	local.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(HelmReleaseGVR.GroupResource(), "wc-connectivity", errors.New("no"))
	})
	_, err := committer(local, forgetest.NewRemote()).Commit(asPerson(), servingRequest(target))
	require.Error(t, err)
	assert.NotErrorIs(t, err, backend.ErrInvalid)
	assert.True(t, apierrors.IsForbidden(err))
}
