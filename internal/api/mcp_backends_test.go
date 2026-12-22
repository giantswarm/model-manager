package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/registry"
	"github.com/giantswarm/model-manager/internal/service"
	"github.com/giantswarm/model-manager/internal/wiring"
)

const testNamespace = "agent-platform"

// The ollama documents the registry tests move between: valid, failing the
// schema (no endpoint; the kind is never known), and valid but refused by the
// fixture's builder (unbuildableEndpoint), a broken document of the same kind.
const (
	unbuildableEndpoint = "http://unbuildable:11434"
	goodOllamaDocument  = "apiVersion: agent-platform.giantswarm.io/v1alpha1\nkind: ModelBackend\nspec: {kind: ollama, endpoint: http://ollama:11434}\n"
	badOllamaDocument   = "apiVersion: agent-platform.giantswarm.io/v1alpha1\nkind: ModelBackend\nspec: {kind: ollama}\n"
	unbuildableDocument = "apiVersion: agent-platform.giantswarm.io/v1alpha1\nkind: ModelBackend\nspec: {kind: ollama, endpoint: " + unbuildableEndpoint + "}\n"
)

// registrationFixture runs the real Registry over a fake clientset with the
// MCP tools writing through a Store — the add_serving_backend → watch → list_serving_backends
// chain, minus the apiserver.
type registrationFixture struct {
	client *kubefake.Clientset
	store  *registry.Store
	svc    *service.Service
	wirer  *fakeWirer
	srv    *mcpserver.MCPServer
	cancel context.CancelFunc
}

func newRegistrationFixture(t *testing.T, static ...backend.Backend) *registrationFixture {
	t.Helper()
	return newRegistrationFixtureBuilding(t, func(doc *backend.Document, _ string) (backend.Backend, error) {
		if doc.Spec.Endpoint == unbuildableEndpoint {
			return nil, errors.New("unbuildable endpoint")
		}
		fb := newFakeBackend()
		fb.name = doc.Name()
		return fb, nil
	}, static...)
}

// newRegistrationFixtureBuilding is newRegistrationFixture with the builder
// the registry turns a document into a backend with.
func newRegistrationFixtureBuilding(t *testing.T, build registry.Builder, static ...backend.Backend) *registrationFixture {
	t.Helper()
	client := kubefake.NewSimpleClientset()
	fw := newFakeWirer()
	svc := service.New(static, jobs.NewManager(jobs.WithAnonymousAccess(true)), fw, &service.WiringInfo{Namespace: "kagent"}, service.Config{Instance: "mm-test", Version: "1.2.3", DocumentNamespace: testNamespace}, nil)
	reg := registry.New(client, testNamespace, build, svc, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = reg.Run(ctx) }()
	store := registry.NewStore(func(context.Context) (kubernetes.Interface, error) { return client, nil }, testNamespace)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"}, WithBackendStore(store))
	t.Cleanup(cancel)
	return &registrationFixture{client: client, store: store, svc: svc, wirer: fw, srv: srv, cancel: cancel}
}

func (f *registrationFixture) backends(t *testing.T) map[string]any {
	t.Helper()
	text, isErr := callTool(t, f.srv, ToolListServingBackends, nil)
	require.False(t, isErr, text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	return out
}

func TestZeroBackends(t *testing.T) {
	f := newRegistrationFixture(t)

	out := f.backends(t)
	assert.Empty(t, out["backends"], "list_serving_backends is empty with no backend")
	assert.Contains(t, out["backendsReason"], "no backend registered on model-manager mm-test 1.2.3: 0 valid backend documents in namespace "+testNamespace, "the empty list says no backend is registered (giantswarm/model-manager#284)")
	assert.Nil(t, out["invalid"])

	for _, tool := range []string{ToolGetServingBackend, ToolListDownloadedModels, ToolListServedModels} {
		text, isErr := callTool(t, f.srv, tool, nil)
		assert.True(t, isErr, tool)
		assert.Contains(t, text, "no_backend: no backend registered on model-manager mm-test 1.2.3", tool)
	}
	// check_model_fit names the instance, the watched namespace and both ways a
	// kserve backend comes to exist.
	text, isErr := callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3"})
	assert.True(t, isErr)
	assert.Contains(t, text, "no_backend: no backend registered on model-manager mm-test 1.2.3: 0 valid backend documents in namespace "+testNamespace)
	assert.Contains(t, text, "add_serving_backend kind=kserve kserve.servingNamespace=<namespace>")
	assert.Contains(t, text, "cluster-manager registers model-backend-kserve-<cluster> with the first GPU node pool it creates on a cluster")
	assert.Contains(t, text, "add_serving_backend kind=ollama|lmstudio|lemonade host.endpoint=<url>")
	text, isErr = callTool(t, f.srv, ToolDownloadModel, map[string]any{"model": "x"})
	assert.True(t, isErr)
	assert.Contains(t, text, "no backend registered")
}

func (f *registrationFixture) info(t *testing.T) map[string]any {
	t.Helper()
	text, isErr := callTool(t, f.srv, ToolGetInfo, nil)
	require.False(t, isErr, text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	return out
}

// get_info and list_serving_backends agree with the registry (giantswarm/model-manager#284):
// a registered kserve backend is in both, and with none registered both say
// so in backendsReason instead of answering an empty list a caller cannot
// tell from a read that missed the backend — on an installation where a
// ModelConfig labelled backend=kserve stands beside it, left over from a
// backend that went.
func TestInfoAndListBackendsFollowTheRegistry(t *testing.T) {
	f := newRegistrationFixture(t)
	reason := "no backend registered on model-manager mm-test 1.2.3: 0 valid backend documents in namespace " + testNamespace

	info := f.info(t)
	assert.Equal(t, []any{}, info["backends"])
	assert.Contains(t, info["backendsReason"], reason)
	out := f.backends(t)
	assert.Empty(t, out["backends"])
	assert.Contains(t, out["backendsReason"], reason)

	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "kserve": map[string]any{"servingNamespace": "model-serving"}})
	require.False(t, isErr, text)
	info = f.info(t)
	assert.Equal(t, []any{"kserve"}, info["backends"])
	assert.NotContains(t, info, "backendsReason", "a registered backend needs no reason")
	out = f.backends(t)
	list := out["backends"].([]any)
	require.Len(t, list, 1)
	assert.Equal(t, "kserve", list[0].(map[string]any)["backend"])
	assert.NotContains(t, out, "backendsReason")

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve"})
	require.False(t, isErr, text)
	assert.Contains(t, f.info(t)["backendsReason"], reason, "the backend gone, both say so again")
	assert.Contains(t, f.backends(t)["backendsReason"], reason)
}

// fakeCatalog stands in for the kserve preset catalog: one preset's
// declaration, or the refusal a catalog answers with.
type fakeCatalog struct {
	preset string
	err    error
}

func (c *fakeCatalog) FitCheck(_ context.Context, req backend.FitRequest) (*backend.FitResult, error) {
	if c.err != nil {
		return nil, c.err
	}
	if req.Preset != c.preset {
		return nil, fmt.Errorf("%w: preset %q not found (available: %s)", backend.ErrNotFound, req.Preset, c.preset)
	}
	return &backend.FitResult{Model: "org/" + c.preset, Preset: c.preset, Presets: []string{c.preset}, Fits: true, Retryable: true, WeightsBytes: 100, WeightsSource: "preset", DeclaredWeightsBytes: 100, OverheadBytes: 10, RequiredBytes: 110, ComputeCapabilityRequired: "8.9", DevicesPerPod: 2, Reason: "the fit of preset " + c.preset + " is unverified until a backend is registered: it declares 2 GPUs"}, nil
}

// With no backend, check_model_fit of a published preset answers the catalog's
// declaration: verdict unverified, reason opening with the no_backend answer
// and its registration paths, the numbers the preset declares, no backend
// named (giantswarm/model-manager#274). What the catalog cannot answer is the
// no_backend answer, or the catalog's own not_found.
func TestZeroBackendsCheckFitAnswersThePresetCatalog(t *testing.T) {
	f := newRegistrationFixture(t)
	f.svc.WithCatalog(&fakeCatalog{preset: "qwen3"})

	text, isErr := callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3"})
	require.False(t, isErr, text)
	var res backend.FitResult
	require.NoError(t, json.Unmarshal([]byte(text), &res))
	assert.Equal(t, backend.VerdictUnverified, res.Verdict)
	assert.False(t, res.Fits, "nothing judged the model: never a fit")
	assert.True(t, res.Retryable)
	assert.Empty(t, res.Backend)
	assert.Equal(t, "qwen3", res.Preset)
	assert.Equal(t, int64(110), res.RequiredBytes)
	assert.Equal(t, "8.9", res.ComputeCapabilityRequired)
	assert.Equal(t, int64(2), res.DevicesPerPod)
	assert.True(t, strings.HasPrefix(res.Reason, "no_backend: no backend registered on model-manager mm-test 1.2.3: 0 valid backend documents in namespace "+testNamespace), res.Reason)
	assert.Contains(t, res.Reason, "add_serving_backend kind=kserve kserve.servingNamespace=<namespace>")
	assert.True(t, strings.HasSuffix(res.Reason, " — the fit of preset qwen3 is unverified until a backend is registered: it declares 2 GPUs"), res.Reason)

	// The same answer when the caller names kserve; another backend's name
	// is not the catalog's to answer.
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3", "backend": "kserve"})
	require.False(t, isErr, text)
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3", "backend": "ollama"})
	assert.True(t, isErr)
	assert.Contains(t, text, "no_backend: no backend registered")
	assert.NotContains(t, text, "unverified")

	// An unknown preset is the catalog's not_found, naming the published
	// presets; a request naming neither model nor preset is invalid.
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "nope"})
	assert.True(t, isErr)
	assert.Contains(t, text, `not_found: preset "nope" not found (available: qwen3)`)
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, nil)
	assert.True(t, isErr)
	assert.Contains(t, text, "invalid_request: model or preset is required")

	// Nothing published, or a catalog that could not be read, is the
	// no_backend answer naming why.
	f.svc.WithCatalog(&fakeCatalog{err: fmt.Errorf("%w: no serving preset is published in namespace agent-platform (ConfigMaps labelled agent-platform.giantswarm.io/serving-preset=true)", backend.ErrNoBackend)})
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3"})
	assert.True(t, isErr)
	assert.Contains(t, text, "no_backend: no backend registered on model-manager mm-test 1.2.3")
	assert.Contains(t, text, "or configure --backends; no serving preset is published in namespace agent-platform")
	f.svc.WithCatalog(&fakeCatalog{err: errors.New("configmaps is forbidden")})
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3"})
	assert.True(t, isErr)
	assert.Contains(t, text, "no_backend: no backend registered on model-manager mm-test 1.2.3")
	assert.Contains(t, text, "; the preset catalog could not be read: configmaps is forbidden")

	// A registered backend answers as before: the catalog has no say.
	fb := newFakeBackend()
	fb.name = backend.NameKServe
	fb.caps.FitCheck = true
	require.NoError(t, f.svc.RegisterDocument(fb, backend.SourcePerson, "model-backend-kserve"))
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"preset": "qwen3"})
	assert.True(t, isErr)
	assert.Contains(t, text, "unsupported: fit check on kserve", "the fake offers no FitChecker: the backend answered, not the catalog")
}

func TestAddBackendDryRunAndApply(t *testing.T) {
	f := newRegistrationFixture(t)

	// Dry run renders the document and writes nothing.
	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": "http://ollama:11434"}, "dryRun": true})
	require.False(t, isErr, text)
	var dry map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &dry))
	assert.Equal(t, true, dry["dryRun"])
	assert.Contains(t, dry["document"], "kind: ollama")
	assert.Contains(t, dry["document"], "source: person")
	cm := dry["configMap"].(map[string]any)
	assert.Equal(t, "model-backend-ollama", cm["name"])
	assert.Equal(t, testNamespace, cm["namespace"])
	_, err := f.client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), "model-backend-ollama", metav1.GetOptions{})
	assert.Error(t, err, "dry run must not write")

	// Apply writes the ConfigMap; the watch registers the backend.
	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": "http://ollama:11434"}})
	require.False(t, isErr, text)
	var applied map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &applied))
	assert.Equal(t, true, applied["created"])
	assert.Equal(t, true, applied["registered"])
	got, err := f.client.CoreV1().ConfigMaps(testNamespace).Get(context.Background(), "model-backend-ollama", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", got.Labels[backend.DocumentLabel])
	assert.Equal(t, "person", got.Labels[backend.DocumentSourceLabel])

	out := f.backends(t)
	list := out["backends"].([]any)
	require.Len(t, list, 1)
	assert.Equal(t, "ollama", list[0].(map[string]any)["backend"])
	assert.Equal(t, "person", list[0].(map[string]any)["source"])

	// A second apply of the same kind replaces the document (one per kind).
	text, isErr = callTool(t, f.srv, "add_backend", map[string]any{"kind": "ollama", "endpoint": "http://other:11434", "source": "cluster-manager"})
	require.False(t, isErr, text)
	require.NoError(t, json.Unmarshal([]byte(text), &applied))
	assert.Equal(t, false, applied["created"])
	require.Eventually(t, func() bool { return f.svc.Source("ollama") == "cluster-manager" }, 5*time.Second, 20*time.Millisecond)

	// Registered backends answer backend-scoped tools.
	text, isErr = callTool(t, f.srv, ToolGetServingBackend, nil)
	require.False(t, isErr, text)
	assert.Contains(t, text, `"source":"cluster-manager"`)
}

func TestAddBackendReportsInvalidDocumentWithoutDetails(t *testing.T) {
	const refusedEndpoint = "http://remote-target:11434"
	f := newRegistrationFixtureBuilding(t, func(doc *backend.Document, _ string) (backend.Backend, error) {
		if doc.Spec.Endpoint == refusedEndpoint {
			return nil, errors.New("kserve target wc1: --downstream-oauth is off")
		}
		fb := newFakeBackend()
		fb.name = doc.Name()
		return fb, nil
	})

	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": refusedEndpoint}})
	require.False(t, isErr, text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	assert.Equal(t, false, out["registered"])
	assert.Equal(t, "backend document is invalid", out["error"])

	// Registered, then edited into the refusal: dropped and reported.
	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": "http://ollama:11434"}})
	require.False(t, isErr, text)
	out = nil
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	require.Equal(t, true, out["registered"])
	assert.Nil(t, out["error"])

	stop := sampleRegisteredAndReported(t, f.svc)
	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": refusedEndpoint}})
	require.False(t, isErr, text)
	require.Eventually(t, func() bool {
		_, has := f.svc.Has(backend.NameOllama)
		return !has
	}, 5*time.Second, 20*time.Millisecond, "the refused edit drops the registered backend")
	stop()
	invalid := f.backends(t)["invalid"].([]any)
	require.Len(t, invalid, 1)
	assert.Equal(t, "model-backend-ollama", invalid[0].(map[string]any)["configMap"])
	assert.Equal(t, "backend document is invalid", invalid[0].(map[string]any)["error"])
}

func TestStaticBackendConflictMessageHasOnePrefix(t *testing.T) {
	static := newFakeBackend()
	static.name = backend.NameLemonade
	f := newRegistrationFixture(t, static)

	text, isErr := callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "lemonade"})
	require.True(t, isErr)
	require.Equal(t, "conflict: backend lemonade is configured statically by the chart values (--backends) and cannot be removed here", text)

	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "lemonade", "host": map[string]any{"endpoint": "http://x"}})
	require.True(t, isErr)
	require.Equal(t, "conflict: backend lemonade is configured statically by the chart values (--backends); remove it there to register it at runtime", text)
}

func TestAddBackendRefusals(t *testing.T) {
	static := newFakeBackend()
	static.name = backend.NameLemonade
	f := newRegistrationFixture(t, static)

	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": "http://x"}, "mode": "commit"})
	assert.True(t, isErr)
	assert.Contains(t, text, "unsupported: mode commit on add_serving_backend")
	assert.Contains(t, text, "use mode apply")

	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama"})
	assert.True(t, isErr)
	assert.Contains(t, text, "invalid_request: spec.endpoint: required for ollama")

	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "kserve": map[string]any{"cluster": "gpu01", "servingNamespace": "ns"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "spec.kserve.target.apiServer: required")

	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "lemonade", "host": map[string]any{"endpoint": "http://x"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "conflict: backend lemonade is configured statically")

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "lemonade"})
	assert.True(t, isErr)
	assert.Contains(t, text, "conflict: backend lemonade is configured statically")

	out := f.backends(t)
	list := out["backends"].([]any)
	require.Len(t, list, 1)
	assert.Equal(t, "static", list[0].(map[string]any)["source"])
}

func TestABackendAnotherManagerRegisteredIsRefused(t *testing.T) {
	f := newRegistrationFixture(t)
	doc, err := backend.ParseDocument([]byte("apiVersion: agent-platform.giantswarm.io/v1alpha1\nkind: ModelBackend\nmetadata:\n  name: kserve\nspec:\n  kind: kserve\n  source: cluster-manager\n  kserve:\n    target:\n      servingNamespace: model-serving\n"))
	require.NoError(t, err)
	cm, err := doc.ConfigMap(testNamespace)
	require.NoError(t, err)
	cm.Labels["app.kubernetes.io/managed-by"] = "cluster-manager"
	cm.Labels["giantswarm.io/cluster"] = "gpu01"
	cms := f.client.CoreV1().ConfigMaps(testNamespace)
	want, err := cms.Create(t.Context(), cm, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, has := f.svc.Has(backend.NameKServe); return has }, 5*time.Second, 20*time.Millisecond)
	_, err = f.wirer.Ensure(t.Context(), "org/model", backend.AgentEndpoint{Backend: backend.NameKServe, BaseURL: "http://m/v1"})
	require.NoError(t, err)

	add := map[string]any{"kind": "kserve", "kserve": map[string]any{"servingNamespace": "other"}}
	for tool, args := range map[string]map[string]any{
		ToolAddServingBackend:    add,
		"add_backend":            {"kind": "kserve", "servingNamespace": "other"},
		ToolRemoveServingBackend: {"name": "kserve"},
		"remove_backend":         {"name": "kserve"},
	} {
		for _, dryRun := range []bool{true, false} {
			args["dryRun"] = dryRun
			text, isErr := callTool(t, f.srv, tool, args)
			require.True(t, isErr, text)
			assert.Equal(t, "conflict: backend kserve is managed by cluster-manager: change or remove it with cluster-manager", text, "%s dryRun=%v", tool, dryRun)
		}
	}

	mux := http.NewServeMux()
	NewREST(f.svc, buildinfo.Info{Version: "test"}, nil, WithBackendStore(f.store)).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	rest := &fixture{svc: f.svc, srv: srv}
	for _, dryRun := range []bool{true, false} {
		status, body := rest.do(t, http.MethodPost, Prefix+"/backends", map[string]any{"kind": "kserve", "servingNamespace": "other", "dryRun": dryRun})
		assert.Equal(t, http.StatusConflict, status, "POST dryRun=%v", dryRun)
		assert.Equal(t, "conflict", body["code"])
		status, body = rest.do(t, http.MethodDelete, fmt.Sprintf("%s/backends/kserve?dryRun=%v", Prefix, dryRun), nil)
		assert.Equal(t, http.StatusConflict, status, "DELETE dryRun=%v", dryRun)
		assert.Equal(t, "conflict", body["code"])
	}

	got, err := cms.Get(t.Context(), cm.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, want, got)
	refs, err := f.wirer.List(t.Context())
	require.NoError(t, err)
	assert.Len(t, refs, 1, "the refusal comes before the ModelConfigs go")
}

func TestRemoveBackendDropsModelConfigs(t *testing.T) {
	f := newRegistrationFixture(t)
	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "kserve": map[string]any{"servingNamespace": "model-serving"}})
	require.False(t, isErr, text)
	_, err := f.wirer.Ensure(context.Background(), "org/model", backend.AgentEndpoint{Backend: backend.NameKServe, BaseURL: "http://m/v1"})
	require.NoError(t, err)

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve", "dryRun": true})
	require.False(t, isErr, text)
	var dry map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &dry))
	assert.Equal(t, []any{"org/model"}, dry["modelConfigs"])
	_, ok := f.svc.Has(backend.NameKServe)
	assert.True(t, ok, "dry run keeps the backend")

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve"})
	require.False(t, isErr, text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	assert.Equal(t, []any{"org/model"}, out["unwired"])
	assert.Equal(t, true, out["removed"])
	assert.Equal(t, true, out["deregistered"])
	refs, _ := f.wirer.List(context.Background())
	assert.Empty(t, refs)
	assert.Empty(t, f.backends(t)["backends"])

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve"})
	assert.True(t, isErr)
	assert.Regexp(t, `^not_found: no kserve backend document in \S+$`, text, "names the backend, not a model")
}

// A ModelConfig of the backend without a recorded creator would outlive the
// backend pointing at nothing: the removal is refused naming it, nothing goes.
// One another instance created is that instance's and does not block.
func TestRemoveBackendRefusedWhileAModelConfigWouldOutliveIt(t *testing.T) {
	ctx := context.Background()
	f := newRegistrationFixture(t)
	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "kserve": map[string]any{"servingNamespace": "model-serving"}})
	require.False(t, isErr, text)
	for _, m := range []string{"org/own", "org/leftover", "org/other"} {
		_, err := f.wirer.Ensure(ctx, m, backend.AgentEndpoint{Backend: backend.NameKServe, BaseURL: "http://m/v1"})
		require.NoError(t, err)
	}
	leftover, _ := f.wirer.get(backend.NameKServe, "org/leftover")
	other, _ := f.wirer.get(backend.NameKServe, "org/other")
	f.wirer.mu.Lock()
	f.wirer.notOwned = map[string]*wiring.NotOwnedError{
		refKey(backend.NameKServe, "org/leftover"): {Namespace: leftover.Namespace, Name: leftover.Name, Message: "no instance label"},
		refKey(backend.NameKServe, "org/other"):    {Namespace: other.Namespace, Name: other.Name, CreatedBy: "laptop", Message: "another instance"},
	}
	f.wirer.mu.Unlock()

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve", "dryRun": true})
	require.False(t, isErr, text)
	var dry map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &dry))
	assert.Equal(t, []any{"org/own"}, dry["modelConfigs"])
	blocked := dry["blockedBy"].([]any)
	require.Len(t, blocked, 1)
	assert.Equal(t, "org/leftover", blocked[0].(map[string]any)["model"])
	assert.Equal(t, leftover.Name, blocked[0].(map[string]any)["name"])
	assert.Contains(t, dry["error"], "conflict")

	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve"})
	assert.True(t, isErr)
	assert.Contains(t, text, "conflict: backend kserve still has models wired")
	assert.Contains(t, text, "org/leftover (ModelConfig "+leftover.Namespace+"/"+leftover.Name)
	assert.Contains(t, text, wiring.InstanceLabel)
	assert.NotContains(t, text, "org/other")
	assert.Equal(t, 3, f.wirer.count(), "nothing is unwired")
	_, ok := f.svc.Has(backend.NameKServe)
	assert.True(t, ok, "the backend stays")

	// Once the leftover is gone, the removal unwires the backend's own models
	// and leaves the other instance's.
	f.wirer.mu.Lock()
	delete(f.wirer.refs, refKey(backend.NameKServe, "org/leftover"))
	f.wirer.mu.Unlock()
	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"kind": "kserve"})
	require.False(t, isErr, text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	assert.Equal(t, []any{"org/own"}, out["unwired"])
	assert.Equal(t, true, out["deregistered"])
	_, ok = f.wirer.get(backend.NameKServe, "org/other")
	assert.True(t, ok, "another instance's ModelConfig is left")
}

func TestInvalidDocumentIsReportedNotLoaded(t *testing.T) {
	f := newRegistrationFixture(t)
	bad := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "model-backend-ollama", Namespace: testNamespace, Labels: map[string]string{backend.DocumentLabel: "true"}},
		Data:       map[string]string{backend.DocumentKey: badOllamaDocument},
	}
	_, err := f.client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), bad, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(f.svc.InvalidDocuments()) == 1 }, 5*time.Second, 20*time.Millisecond)

	out := f.backends(t)
	assert.Empty(t, out["backends"])
	invalid := out["invalid"].([]any)[0].(map[string]any)
	assert.Equal(t, "model-backend-ollama", invalid["configMap"])
	assert.Equal(t, "backend document is invalid", invalid["error"])

	// Fixing the document loads it and clears the report.
	bad.Data[backend.DocumentKey] = goodOllamaDocument
	_, err = f.client.CoreV1().ConfigMaps(testNamespace).Update(context.Background(), bad, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return ok }, 5*time.Second, 20*time.Millisecond)
	assert.Empty(t, f.svc.InvalidDocuments())

	// Breaking the loaded document drops its backend, also when the document
	// still names ollama: the last good backend is not left serving beside
	// the report.
	bad.Data[backend.DocumentKey] = unbuildableDocument
	_, err = f.client.CoreV1().ConfigMaps(testNamespace).Update(context.Background(), bad, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(f.svc.InvalidDocuments()) == 1 }, 5*time.Second, 20*time.Millisecond)
	out = f.backends(t)
	assert.Empty(t, out["backends"])
	assert.Equal(t, "backend document is invalid", out["invalid"].([]any)[0].(map[string]any)["error"])

	bad.Data[backend.DocumentKey] = goodOllamaDocument
	_, err = f.client.CoreV1().ConfigMaps(testNamespace).Update(context.Background(), bad, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return ok }, 5*time.Second, 20*time.Millisecond)
	assert.Empty(t, f.svc.InvalidDocuments())

	// A ConfigMap named for another kind is refused by name.
	misnamed := bad.DeepCopy()
	misnamed.Name = "model-backend-lmstudio"
	misnamed.ResourceVersion = ""
	_, err = f.client.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), misnamed, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(f.svc.InvalidDocuments()) == 1 }, 5*time.Second, 20*time.Millisecond)
	assert.Contains(t, f.svc.InvalidDocuments()[0].Error, "metadata.name: the ConfigMap of the ollama document is named model-backend-ollama")

	// Deleting the document drops the backend.
	require.NoError(t, f.client.CoreV1().ConfigMaps(testNamespace).Delete(context.Background(), "model-backend-ollama", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return !ok }, 5*time.Second, 20*time.Millisecond)
}

func TestNoStoreRefusesRegistration(t *testing.T) {
	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	srv := NewMCPServer(svc, buildinfo.Info{Version: "test"})
	text, isErr := callTool(t, srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "host": map[string]any{"endpoint": "http://x"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "backend registration needs Kubernetes access")
}

// A fixed document is registered and its report cleared in one step: no
// reader sees the backend and its stale `invalid` entry at once
// (giantswarm/model-manager#101).
func TestRegisterDocumentClearsTheReportAtomically(t *testing.T) {
	static := newFakeBackend()
	static.name = backend.NameLMStudio
	svc := service.New([]backend.Backend{static}, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	svc.DeregisterDocument("", "model-backend-ollama", "spec.endpoint: required for ollama")
	svc.DeregisterDocument("", "model-backend-lmstudio", "spec.endpoint: required for lmstudio")

	ollama := newFakeBackend()
	ollama.name = backend.NameOllama
	require.NoError(t, svc.RegisterDocument(ollama, backend.SourcePerson, "model-backend-ollama"))
	_, has := svc.Has(backend.NameOllama)
	assert.True(t, has)
	assert.Equal(t, []service.InvalidDocument{{ConfigMap: "model-backend-lmstudio", Error: "spec.endpoint: required for lmstudio"}}, svc.InvalidDocuments(), "the registered document's report is gone, the other stays")

	// A refused registration (the kind is static) leaves the report to the caller.
	lm := newFakeBackend()
	lm.name = backend.NameLMStudio
	err := svc.RegisterDocument(lm, backend.SourcePerson, "model-backend-lmstudio")
	require.ErrorIs(t, err, service.ErrStaticBackend)
	assert.Len(t, svc.InvalidDocuments(), 1, "the refused document stays reported")
}

// The mirror: a broken document is reported and its backend dropped in one
// step, so no reader sees the backend and the fresh report at once.
func TestDeregisterDocumentReportsAtomically(t *testing.T) {
	static := newFakeBackend()
	static.name = backend.NameLMStudio
	svc := service.New([]backend.Backend{static}, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{}, nil)
	ollama := newFakeBackend()
	ollama.name = backend.NameOllama
	require.NoError(t, svc.RegisterDocument(ollama, backend.SourcePerson, "model-backend-ollama"))

	assert.True(t, svc.DeregisterDocument(backend.NameOllama, "model-backend-ollama", "spec.endpoint: required for ollama"))
	_, has := svc.Has(backend.NameOllama)
	assert.False(t, has)
	assert.Equal(t, []service.InvalidDocument{{ConfigMap: "model-backend-ollama", Error: "spec.endpoint: required for ollama"}}, svc.InvalidDocuments())

	// A static kind is never dropped; the report stands.
	assert.False(t, svc.DeregisterDocument(backend.NameLMStudio, "model-backend-lmstudio", "spec.endpoint: required for lmstudio"))
	_, has = svc.Has(backend.NameLMStudio)
	assert.True(t, has)
	assert.Len(t, svc.InvalidDocuments(), 2)

	// An empty problem clears the report (the document was deleted).
	assert.False(t, svc.DeregisterDocument(backend.NameOllama, "model-backend-ollama", ""))
	assert.Equal(t, []service.InvalidDocument{{ConfigMap: "model-backend-lmstudio", Error: "spec.endpoint: required for lmstudio"}}, svc.InvalidDocuments())
}

// sampleRegisteredAndReported starts a sampler that reads what list_serving_backends
// answers, at one moment, until the returned stop is called; stop fails the
// test if the sampler ever saw the ollama backend registered while its own
// document was reported. Read one after the other, the two facts could pair
// one event's registration with a later one's report, a state the service
// never held.
func sampleRegisteredAndReported(t *testing.T, svc *service.Service) (stop func()) {
	t.Helper()
	ctx := context.Background()
	done := make(chan struct{})
	finished := make(chan struct{})
	violations := make(chan string, 1)
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			default:
			}
			backends, invalid := svc.Backends(ctx)
			if !slices.ContainsFunc(backends, func(b service.BackendResponse) bool { return b.Backend == backend.NameOllama }) {
				continue
			}
			for _, d := range invalid {
				if d.ConfigMap == "model-backend-ollama" {
					select {
					case violations <- d.Error:
					default:
					}
				}
			}
		}
	}()
	return func() {
		t.Helper()
		close(done)
		<-finished
		select {
		case v := <-violations:
			t.Fatalf("the ollama backend was registered while its document was reported: %s", v)
		default:
		}
	}
}

// The invariant through the real registry, on the fix: a document that goes
// invalid → fixed → deleted repeatedly is never seen registered with its old
// report standing (giantswarm/model-manager#101).
func TestFixedDocumentIsNeverRegisteredAndInvalidAtOnce(t *testing.T) {
	f := newRegistrationFixture(t)
	ctx := context.Background()
	stop := sampleRegisteredAndReported(t, f.svc)
	cms := f.client.CoreV1().ConfigMaps(testNamespace)
	for i := 0; i < 25; i++ {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "model-backend-ollama", Namespace: testNamespace, Labels: map[string]string{backend.DocumentLabel: "true"}},
			Data:       map[string]string{backend.DocumentKey: badOllamaDocument},
		}
		created, err := cms.Create(ctx, cm, metav1.CreateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return len(f.svc.InvalidDocuments()) == 1 }, 5*time.Second, time.Millisecond)
		created.Data[backend.DocumentKey] = goodOllamaDocument
		_, err = cms.Update(ctx, created, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return ok }, 5*time.Second, time.Millisecond)
		assert.Empty(t, f.svc.InvalidDocuments(), "registered implies not reported")
		require.NoError(t, cms.Delete(ctx, "model-backend-ollama", metav1.DeleteOptions{}))
		require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return !ok }, 5*time.Second, time.Millisecond)
	}
	stop()
}

// The invariant through the real registry, on the break: a registered
// document updated good → bad and back repeatedly — failing the schema, and
// failing its build while it still names ollama — is never seen registered
// with its new report standing, and once reported its backend is gone.
func TestBrokenDocumentIsNeverRegisteredAndInvalidAtOnce(t *testing.T) {
	f := newRegistrationFixture(t)
	ctx := context.Background()
	stop := sampleRegisteredAndReported(t, f.svc)
	cms := f.client.CoreV1().ConfigMaps(testNamespace)
	cm, err := cms.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "model-backend-ollama", Namespace: testNamespace, Labels: map[string]string{backend.DocumentLabel: "true"}},
		Data:       map[string]string{backend.DocumentKey: goodOllamaDocument},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return ok }, 5*time.Second, time.Millisecond)
	for i := 0; i < 25; i++ {
		for _, broken := range []string{badOllamaDocument, unbuildableDocument} {
			cm.Data[backend.DocumentKey] = broken
			cm, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.Eventually(t, func() bool { return len(f.svc.InvalidDocuments()) == 1 }, 5*time.Second, time.Millisecond)
			_, has := f.svc.Has(backend.NameOllama)
			assert.False(t, has, "reported implies not registered")
			cm.Data[backend.DocumentKey] = goodOllamaDocument
			cm, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.Eventually(t, func() bool { _, ok := f.svc.Has(backend.NameOllama); return ok }, 5*time.Second, time.Millisecond)
			assert.Empty(t, f.svc.InvalidDocuments(), "registered implies not reported")
		}
	}
	stop()
}

// kserveDocument is the backend document cluster-manager writes for a
// serving cluster: kserve for the installation's own, kserve-<cluster> with a
// remote target for a workload cluster's.
func kserveDocument(name, cluster string) *corev1.ConfigMap {
	target := "{cluster: local, servingNamespace: model-serving}"
	if cluster != "local" {
		target = "{cluster: " + cluster + ", organization: org, apiServer: https://" + cluster + ":6443, caBundle: ca, servingNamespace: model-serving}"
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: backend.DocumentName(backend.Name(name)), Namespace: testNamespace, Labels: map[string]string{backend.DocumentLabel: "true"}},
		Data: map[string]string{backend.DocumentKey: "apiVersion: agent-platform.giantswarm.io/v1alpha1\nkind: ModelBackend\nmetadata: {name: " + name + "}\n" +
			"spec: {kind: kserve, source: cluster-manager, kserve: {target: " + target + "}}\n"},
	}
}

// One kserve backend per serving cluster (giantswarm/model-manager#292):
// kserve-wc1 and kserve-wc2 register beside kserve, each addressed by its
// name, and deleting one leaves the others serving.
func TestSeveralKServeBackendsOnePerCluster(t *testing.T) {
	built := map[backend.Name]*fakeServing{}
	var mu sync.Mutex
	f := newRegistrationFixtureBuilding(t, func(doc *backend.Document, _ string) (backend.Backend, error) {
		fs := newFakeServing()
		fs.name = doc.Name()
		// Every cluster's cache holds the model: only the backend named
		// may serve it.
		fs.models["org/tiny"] = backend.Model{Name: "org/tiny", SizeBytes: 10, Preset: "tiny", Node: "n1"}
		mu.Lock()
		built[doc.Name()] = fs
		mu.Unlock()
		return fs, nil
	})
	ctx := context.Background()
	for _, d := range [][2]string{{"kserve", "local"}, {"kserve-wc1", "wc1"}, {"kserve-wc2", "wc2"}} {
		_, err := f.client.CoreV1().ConfigMaps(testNamespace).Create(ctx, kserveDocument(d[0], d[1]), metav1.CreateOptions{})
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return len(f.svc.Names()) == 3 }, 5*time.Second, 20*time.Millisecond)

	out := f.backends(t)
	assert.Nil(t, out["invalid"])
	var names []string
	for _, b := range out["backends"].([]any) {
		names = append(names, b.(map[string]any)["backend"].(string))
	}
	assert.Equal(t, []string{"kserve", "kserve-wc1", "kserve-wc2"}, names)

	// The fit check and the load go to the backend named, and only there.
	text, isErr := callTool(t, f.srv, ToolCheckModelFit, map[string]any{"model": "org/tiny", "backend": "kserve-wc2"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"backend":"kserve-wc2"`)
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"model": "org/tiny"})
	assert.True(t, isErr, "three backends offer the fit check: the caller names one")
	assert.Contains(t, text, "name the backend")

	text, isErr = callTool(t, f.srv, ToolServeModel, map[string]any{"model": "tiny", "backend": "kserve-wc2"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"backend":"kserve-wc2"`)
	mu.Lock()
	wc1, wc2, local := built["kserve-wc1"], built["kserve-wc2"], built["kserve"]
	mu.Unlock()
	require.Eventually(t, func() bool {
		wc2.fakeBackend.mu.Lock()
		defer wc2.fakeBackend.mu.Unlock()
		return len(wc2.loaded) == 1
	}, 5*time.Second, 20*time.Millisecond, "kserve-wc2 serves the model")
	for _, other := range []*fakeServing{wc1, local} {
		other.fakeBackend.mu.Lock()
		assert.Empty(t, other.loaded, "%s serves nothing", other.Name())
		other.fakeBackend.mu.Unlock()
	}

	// Deleting wc1's document drops kserve-wc1 alone.
	require.NoError(t, f.client.CoreV1().ConfigMaps(testNamespace).Delete(ctx, "model-backend-kserve-wc1", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { _, has := f.svc.Has("kserve-wc1"); return !has }, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, []backend.Name{"kserve", "kserve-wc2"}, f.svc.Names())
	text, isErr = callTool(t, f.srv, ToolCheckModelFit, map[string]any{"model": "org/tiny", "backend": "kserve-wc2"})
	require.False(t, isErr, text)

	// remove_serving_backend takes the name.
	text, isErr = callTool(t, f.srv, ToolRemoveServingBackend, map[string]any{"name": "kserve-wc2"})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"name":"model-backend-kserve-wc2"`)
	assert.Equal(t, []backend.Name{"kserve"}, f.svc.Names())
}

// add_serving_backend writes a named kserve backend to its own ConfigMap; a name that
// is not kserve-<cluster> is refused before anything is written.
func TestAddBackendNamesAKServeBackend(t *testing.T) {
	f := newRegistrationFixture(t)
	text, isErr := callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "name": "kserve-wc1", "dryRun": true, "kserve": map[string]any{"servingNamespace": "model-serving"}})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"name":"model-backend-kserve-wc1"`)
	assert.Contains(t, text, "name: kserve-wc1")

	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "name": "kserve-wc1", "kserve": map[string]any{"servingNamespace": "model-serving"}})
	require.False(t, isErr, text)
	_, has := f.svc.Has("kserve-wc1")
	assert.True(t, has)

	for name, want := range map[string]string{
		"ollama-x":  "metadata.name: must be kserve or kserve-<cluster>",
		"kserve-":   "metadata.name: must be kserve or kserve-<cluster>",
		"kserve-WC": `metadata.name: "kserve-WC" is not a DNS label`,
	} {
		text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "kserve", "name": name, "kserve": map[string]any{"servingNamespace": "model-serving"}})
		assert.True(t, isErr, name)
		assert.Contains(t, text, want, name)
	}
	text, isErr = callTool(t, f.srv, ToolAddServingBackend, map[string]any{"kind": "ollama", "name": "ollama-x", "host": map[string]any{"endpoint": "http://x"}})
	assert.True(t, isErr)
	assert.Contains(t, text, "metadata.name: must equal spec.kind (ollama)")
}
