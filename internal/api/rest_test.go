package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
	"github.com/giantswarm/model-manager/internal/wiring"
)

// fakeBackend is an in-memory backend.Backend. name is its driver name
// (ollama when empty), so two fakes can stand in for two backends.
type fakeBackend struct {
	mu     sync.Mutex
	name   backend.Name
	models map[string]backend.Model
	loaded map[string]bool
	// expires is the keep-alive deadline of a loaded model, as Ollama's
	// /api/ps reports it.
	expires map[string]time.Time
	caps    backend.Capabilities
	// pullBlock, when set, holds pulls until closed (for cancel tests).
	pullBlock chan struct{}
	// contextLength is the window its AgentEndpoint carries (ollama's
	// configured num_ctx); loadContext records each load's ContextLength.
	contextLength int64
	loadContext   map[string]int64
	// loadTracing records each load's Tracing switch.
	loadTracing map[string]bool
	// think is the think its AgentEndpoint carries (ollama's configured
	// think).
	think *bool
	// deleteErr, when set, is every Delete's answer.
	deleteErr error
	// deleteHold, when set, is signalled when a Delete starts, and the
	// Delete waits until it is closed.
	deleteHold chan struct{}
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		models:      map[string]backend.Model{},
		loaded:      map[string]bool{},
		expires:     map[string]time.Time{},
		loadContext: map[string]int64{},
		loadTracing: map[string]bool{},
		caps:        backend.Capabilities{Pull: true, PullProgress: true, Delete: true, Load: true, Unload: true, LoadedModels: true},
	}
}

// fakeDriverKeepAlive is the fake driver's own fallback keep-alive; it differs
// from the fixture's configured default on purpose so tests can tell which one
// the API reports.
const fakeDriverKeepAlive = "1m"

func (f *fakeBackend) Instance(context.Context) string { return fmt.Sprintf("%p", f) }

func (f *fakeBackend) Name() backend.Name {
	if f.name != "" {
		return f.name
	}
	return backend.NameOllama
}
func (f *fakeBackend) Capabilities() backend.Capabilities { return f.caps }
func (f *fakeBackend) Info(context.Context) backend.Info {
	return backend.Info{
		Backend: f.Name(), Version: "fake", Endpoint: "http://fake:11434", AgentEndpoint: "http://172.21.0.1:11434", Healthy: true,
		Loading: backend.Loading{OnDemand: true, IdleEviction: true, KeepAliveDefault: fakeDriverKeepAlive, KeepAliveScope: backend.KeepAliveScopeRequest},
	}
}
func (f *fakeBackend) ListModels(context.Context) ([]backend.Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]backend.Model, 0, len(f.models))
	for _, m := range f.models {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func (f *fakeBackend) GetModel(_ context.Context, name string) (*backend.Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.models[name]; ok {
		return &m, nil
	}
	return nil, fmt.Errorf("%w: %s", backend.ErrNotFound, name)
}
func (f *fakeBackend) ListLoaded(context.Context) ([]backend.LoadedModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []backend.LoadedModel{}
	for name := range f.loaded {
		lm := backend.LoadedModel{Name: name, SizeBytes: f.models[name].SizeBytes, Status: "loaded", Tracing: f.loadTracing[name]}
		if exp, ok := f.expires[name]; ok {
			lm.ExpiresAt = &exp
		}
		out = append(out, lm)
	}
	return out, nil
}
func (f *fakeBackend) Pull(ctx context.Context, req backend.PullRequest, progress func(backend.Progress)) error {
	if strings.HasPrefix(req.Ref, "bad") {
		return fmt.Errorf("%w: %s", backend.ErrNotFound, req.Ref)
	}
	progress(backend.Progress{Status: "pulling", BytesCompleted: 10, BytesTotal: 100})
	if f.pullBlock != nil {
		select {
		case <-f.pullBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	progress(backend.Progress{Status: "success", BytesCompleted: 100, BytesTotal: 100})
	f.mu.Lock()
	f.models[req.Ref] = backend.Model{Name: req.Ref, SizeBytes: 100, Family: "llama"}
	f.mu.Unlock()
	return nil
}
func (f *fakeBackend) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	hold := f.deleteHold
	f.mu.Unlock()
	if hold != nil {
		hold <- struct{}{}
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.models[name]; !ok {
		return fmt.Errorf("%w: %s", backend.ErrNotFound, name)
	}
	delete(f.models, name)
	delete(f.loaded, name)
	delete(f.expires, name)
	return nil
}
func (f *fakeBackend) Load(_ context.Context, req backend.LoadRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loaded[req.Name] = true
	f.loadContext[req.Name] = req.ContextLength
	f.loadTracing[req.Name] = req.Tracing
	// A parseable keep-alive yields a deadline as Ollama's /api/ps would
	// report it; anything else (kserve paths, -1) leaves none.
	if keepAlive, err := time.ParseDuration(req.KeepAlive); err == nil && keepAlive > 0 {
		f.expires[req.Name] = time.Now().Add(keepAlive).Truncate(time.Second)
	}
	return nil
}
func (f *fakeBackend) Unload(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.loaded, name)
	delete(f.expires, name)
	return nil
}
func (f *fakeBackend) AgentEndpoint(model string) backend.AgentEndpoint {
	return backend.AgentEndpoint{Provider: "Ollama", Host: "http://172.21.0.1:11434", Model: model, ContextLength: f.contextLength, Think: f.think}
}

// fakeWirer records ModelConfigs in memory: refs holds model-manager's own
// (keyed by backend and model reference), foreign holds ModelConfigs created
// by others, notOwned the refs another model-manager instance created, which
// Remove leaves.
type fakeWirer struct {
	mu       sync.Mutex
	refs     map[string]wiring.ModelConfigRef
	foreign  []wiring.ModelConfigRef
	notOwned map[string]*wiring.NotOwnedError
	// noThink stands for a kagent whose ModelConfig has no spec.ollama.think:
	// Writable drops it and the apiserver prunes it from every write.
	noThink bool
	// ensures counts the writes.
	ensures int
}

func newFakeWirer() *fakeWirer { return &fakeWirer{refs: map[string]wiring.ModelConfigRef{}} }

func refKey(b backend.Name, model string) string { return string(b) + "|" + model }

// count is how many ModelConfigs of model-manager's own exist — read under
// the lock, since a load job wires in the background while a test asserts.
func (w *fakeWirer) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.refs)
}

// get returns model-manager's own ModelConfig for (b, model), if any.
func (w *fakeWirer) get(b backend.Name, model string) (wiring.ModelConfigRef, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r, ok := w.refs[refKey(b, model)]
	return r, ok
}

func (w *fakeWirer) Ensure(_ context.Context, model string, ep backend.AgentEndpoint) (*wiring.ModelConfigRef, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	name := wiring.ModelConfigName("", model)
	if ep.Name != "" {
		name = ep.Name
	}
	endpoint := ep.BaseURL
	if endpoint == "" {
		endpoint = ep.Host
	}
	think := ep.Think
	if w.noThink {
		think = nil
	}
	ref := wiring.ModelConfigRef{Name: name, Namespace: "kagent", Provider: ep.Provider, Model: model, ProviderModel: ep.Model, Endpoint: endpoint, Ready: true, Managed: true, Backend: ep.Backend, APIKeyPassthrough: ep.APIKeyPassthrough, APIKeySecret: ep.APIKeySecret, ContextLength: ep.ContextLength, Think: think}
	w.refs[refKey(ep.Backend, model)] = ref
	w.ensures++
	return &ref, nil
}
func (w *fakeWirer) Writable(_ context.Context, ep backend.AgentEndpoint) (backend.AgentEndpoint, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.noThink {
		ep.Think = nil
	}
	return ep, nil
}
func (w *fakeWirer) Remove(_ context.Context, b backend.Name, model string, scope wiring.Scope) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if left := w.left(b, model, scope); left != nil {
		return left
	}
	delete(w.refs, refKey(b, model))
	return nil
}
func (w *fakeWirer) Render(_ context.Context, model string, ep backend.AgentEndpoint) (*wiring.Rendered, error) {
	name := wiring.ModelConfigName("", model)
	if ep.Name != "" {
		name = ep.Name
	}
	mc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kagent.dev/v1alpha3", "kind": "ModelConfig", "metadata": map[string]any{"name": name, "namespace": "kagent"}}}
	return &wiring.Rendered{Name: name, Objects: []*unstructured.Unstructured{mc}}, nil
}

// left is the notOwned entry a removal in scope leaves: any in scope
// CreatedHere, in scope Unclaimed one another instance created or something
// references, as the kagent wirer decides.
func (w *fakeWirer) left(b backend.Name, model string, scope wiring.Scope) *wiring.NotOwnedError {
	left, ok := w.notOwned[refKey(b, model)]
	if !ok || (scope == wiring.Unclaimed && left.CreatedBy == "" && len(left.ReferencedBy) == 0) {
		return nil
	}
	return left
}
func (w *fakeWirer) Removal(_ context.Context, b backend.Name, model string, scope wiring.Scope) (*wiring.Rendered, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r, ok := w.refs[refKey(b, model)]
	if !ok {
		return &wiring.Rendered{}, nil
	}
	if left := w.left(b, model, scope); left != nil {
		return &wiring.Rendered{Name: r.Name, Left: left}, nil
	}
	mc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kagent.dev/v1alpha3", "kind": "ModelConfig", "metadata": map[string]any{"name": r.Name, "namespace": r.Namespace}}}
	return &wiring.Rendered{Name: r.Name, Objects: []*unstructured.Unstructured{mc}}, nil
}
func (w *fakeWirer) ListAll(context.Context) ([]wiring.ModelConfigRef, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := append([]wiring.ModelConfigRef(nil), w.foreign...)
	for _, r := range w.refs {
		out = append(out, r)
	}
	return out, nil
}
func (w *fakeWirer) Lookup(_ context.Context, b backend.Name, model string) (*wiring.ModelConfigRef, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r, ok := w.refs[refKey(b, model)]; ok {
		return &r, nil
	}
	return nil, nil
}
func (w *fakeWirer) List(context.Context) ([]wiring.ModelConfigRef, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]wiring.ModelConfigRef, 0, len(w.refs))
	for _, v := range w.refs {
		out = append(out, v)
	}
	return out, nil
}

type fixture struct {
	backend *fakeBackend
	wirer   *fakeWirer
	svc     *service.Service
	srv     *httptest.Server
}

func newFixture(t *testing.T, withWirer bool) *fixture {
	t.Helper()
	fb := newFakeBackend()
	fb.models["qwen3:0.6b"] = backend.Model{Name: "qwen3:0.6b", SizeBytes: 522653767, Family: "qwen3"}
	var w wiring.Wirer
	var fw *fakeWirer
	var info *service.WiringInfo
	if withWirer {
		fw = newFakeWirer()
		w = fw
		info = &service.WiringInfo{Namespace: "kagent", APIVersion: wiring.DefaultAPIVersion}
	}
	svc := service.New([]backend.Backend{fb}, jobs.NewManager(jobs.WithAnonymousAccess(true)), w, info, service.Config{AutoWire: true, DefaultKeepAlive: "5m"}, nil)
	mux := http.NewServeMux()
	NewREST(svc, buildinfo.Info{Version: "test"}, nil).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &fixture{backend: fb, wirer: fw, svc: svc, srv: srv}
}

func (f *fixture) do(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	return f.doWith(t, http.DefaultClient, method, path, body)
}

// doWith is do with the caller's HTTP client (its timeout is the caller's
// deadline).
func (f *fixture) doWith(t *testing.T, client *http.Client, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, f.srv.URL+path, rd)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if resp.ContentLength != 0 {
		_ = json.NewDecoder(resp.Body).Decode(&out)
	}
	return resp.StatusCode, out
}

// load posts a load and answers, on success, the loaded model (the answer's
// result); a refusal is answered whole.
func (f *fixture) load(t *testing.T, body any) (int, map[string]any) {
	t.Helper()
	status, out := f.do(t, http.MethodPost, Prefix+"/models/load", body)
	if status == http.StatusOK && out["result"] != nil {
		return status, out["result"].(map[string]any)
	}
	return status, out
}

func (f *fixture) waitJob(t *testing.T, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status, job := f.do(t, http.MethodGet, Prefix+"/jobs/"+id, nil)
		require.Equal(t, http.StatusOK, status)
		switch job["phase"] {
		case string(jobs.PhaseSucceeded), string(jobs.PhaseFailed), string(jobs.PhaseCancelled):
			return job
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return nil
}

// GET /api/v1/backends says why its list is empty (giantswarm/model-manager#284).
func TestListBackendsSaysWhyItIsEmpty(t *testing.T) {
	f := newFixture(t, false)
	status, body := f.do(t, http.MethodGet, Prefix+"/backends", nil)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, body["backends"], 1)
	assert.NotContains(t, body, "backendsReason", "a configured backend needs no reason")

	svc := service.New(nil, jobs.NewManager(jobs.WithAnonymousAccess(true)), nil, nil, service.Config{Instance: "mm-test", Version: "1.2.3", DocumentNamespace: "agent-platform"}, nil)
	mux := http.NewServeMux()
	NewREST(svc, buildinfo.Info{Version: "test"}, nil).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	empty := &fixture{svc: svc, srv: srv}
	status, body = empty.do(t, http.MethodGet, Prefix+"/backends", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []any{}, body["backends"], "an empty list, not null")
	assert.Contains(t, body["backendsReason"], "no backend registered on model-manager mm-test 1.2.3: 0 valid backend documents in namespace agent-platform")
}

func TestBackendEndpoint(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodGet, Prefix+"/backend", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "ollama", body["backend"])
	assert.Equal(t, []any{"ollama"}, body["backends"], "the compat descriptor names every configured backend")
	assert.Equal(t, true, body["healthy"])
	assert.Equal(t, "http://fake:11434", body["endpoint"])
	assert.Equal(t, "http://172.21.0.1:11434", body["agentEndpoint"], "the host agents dial is reported next to the one model-manager dials")
	loading := body["loading"].(map[string]any)
	assert.Equal(t, true, loading["onDemand"], "ollama loads a model on the first request naming it")
	assert.Equal(t, true, loading["idleEviction"], "ollama evicts idle models on its own")
	assert.Equal(t, "request", loading["keepAliveScope"], "every request re-arms the keep-alive")
	assert.Equal(t, "5m", loading["keepAliveDefault"], "the configured --default-keep-alive is reported, not the driver's fallback")
	caps := body["capabilities"].(map[string]any)
	assert.Equal(t, true, caps["pull"])
	assert.Equal(t, true, caps["wire"])
	assert.Equal(t, false, caps["presets"])
	wiringInfo := body["wiring"].(map[string]any)
	assert.Equal(t, "kagent", wiringInfo["namespace"])
	assert.Equal(t, true, wiringInfo["autoWire"])

	f2 := newFixture(t, false)
	_, body = f2.do(t, http.MethodGet, Prefix+"/backend", nil)
	assert.Equal(t, false, body["capabilities"].(map[string]any)["wire"], "no Kubernetes access -> wire=false")
	assert.Nil(t, body["wiring"])
}

func TestOpenAPIServed(t *testing.T) {
	f := newFixture(t, false)
	resp, err := http.Get(f.srv.URL + Prefix + "/openapi.yaml")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Content-Type"), "yaml")

	// The document must parse: an unquoted `key: value` inside a flow mapping
	// silently breaks every client that reads the served spec.
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string                  `json:"required"`
				Properties map[string]map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, yaml.Unmarshal(body, &doc), "served openapi.yaml is not valid YAML")
	assert.Contains(t, doc.Components.Schemas["BackendResponse"].Required, "loading", "loading is required on a backend")
	assert.Contains(t, doc.Components.Schemas["Loading"].Properties, "keepAliveScope")
	assert.Contains(t, doc.Components.Schemas, "NodeInfo")
}

func TestPullFlowWiresAndEnrichesInventory(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "smollm2:135m"})
	require.Equal(t, http.StatusAccepted, status, body)
	assert.Equal(t, true, body["created"])
	job := body["job"].(map[string]any)
	assert.Equal(t, "smollm2:135m", job["model"])
	assert.Equal(t, "ollama", job["backend"], "every job names its backend")
	assert.Equal(t, true, job["wire"])
	assert.NotContains(t, job, "node", "ollama has no placement")
	assert.NotContains(t, job, "preset")

	// Re-posting joins the running/finished job or starts a fresh one; either way 202.
	status, again := f.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "smollm2:135m"})
	require.Equal(t, http.StatusAccepted, status, again)

	done := f.waitJob(t, job["id"].(string))
	assert.Equal(t, "succeeded", done["phase"])
	assert.EqualValues(t, 100, done["percent"])
	assert.EqualValues(t, 100, done["bytesTotal"])
	result := done["result"].(map[string]any)
	assert.Equal(t, "smollm2-135m", result["name"])
	assert.Equal(t, "Ollama", result["provider"])

	status, list := f.do(t, http.MethodGet, Prefix+"/models", nil)
	require.Equal(t, http.StatusOK, status)
	models := list["models"].([]any)
	var pulled map[string]any
	for _, m := range models {
		mm := m.(map[string]any)
		if mm["name"] == "smollm2:135m" {
			pulled = mm
		}
	}
	require.NotNil(t, pulled)
	assert.Equal(t, false, pulled["loaded"])
	assert.Equal(t, "ollama", pulled["backend"], "every model names its backend")
	assert.Equal(t, "smollm2-135m", pulled["modelConfig"].(map[string]any)["name"])
	assert.Equal(t, "ollama", pulled["modelConfig"].(map[string]any)["backend"])
	assert.NotContains(t, list, "errors", "no per-backend failure to report")

	status, one := f.do(t, http.MethodGet, Prefix+"/models/smollm2:135m", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "smollm2:135m", one["name"])

	status, jl := f.do(t, http.MethodGet, Prefix+"/jobs", nil)
	require.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, jl["jobs"])
}

func TestPullWithoutWire(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "tiny:1m", "wire": false})
	require.Equal(t, http.StatusAccepted, status)
	done := f.waitJob(t, body["job"].(map[string]any)["id"].(string))
	assert.Equal(t, "succeeded", done["phase"])
	assert.Nil(t, done["result"])
	assert.Zero(t, f.wirer.count())
}

func TestPullFailureAndValidation(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "bad:1b"})
	require.Equal(t, http.StatusAccepted, status)
	done := f.waitJob(t, body["job"].(map[string]any)["id"].(string))
	assert.Equal(t, "failed", done["phase"])
	assert.Contains(t, done["error"], "not found")

	status, body = f.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": ""})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_request", body["code"])

	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+Prefix+"/models/pull", strings.NewReader("{not json"))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	status, _ = f.do(t, http.MethodGet, Prefix+"/jobs/nope", nil)
	assert.Equal(t, http.StatusNotFound, status)
}

func TestCancelJob(t *testing.T) {
	f := newFixture(t, false)
	f.backend.pullBlock = make(chan struct{})
	status, body := f.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "slow:1b"})
	require.Equal(t, http.StatusAccepted, status)
	id := body["job"].(map[string]any)["id"].(string)
	status, _ = f.do(t, http.MethodDelete, Prefix+"/jobs/"+id, nil)
	require.Equal(t, http.StatusOK, status)
	done := f.waitJob(t, id)
	assert.Equal(t, "cancelled", done["phase"])
	close(f.backend.pullBlock)
}

func TestLoadUnloadDelete(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.load(t, map[string]any{"model": "qwen3:0.6b", "keepAlive": "10m"})
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, true, body["loaded"])
	running := body["running"].(map[string]any)
	assert.Equal(t, "qwen3:0.6b", running["name"], "load answers with the loaded entry")
	expiresAt, err := time.Parse(time.RFC3339, running["expiresAt"].(string))
	require.NoError(t, err, "the keep-alive deadline is on the load response, so a client can show 'until …' right away")
	assert.WithinDuration(t, time.Now().Add(10*time.Minute), expiresAt, time.Minute)
	assert.Equal(t, "qwen3-0-6b", body["modelConfig"].(map[string]any)["name"], "load auto-wires")

	status, body = f.do(t, http.MethodGet, Prefix+"/loaded", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Len(t, body["loaded"], 1)

	status, body = f.do(t, http.MethodPost, Prefix+"/models/unload", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, false, body["loaded"])
	_, body = f.do(t, http.MethodGet, Prefix+"/loaded", nil)
	assert.Empty(t, body["loaded"])

	status, _ = f.load(t, map[string]any{"model": "missing:1b"})
	assert.Equal(t, http.StatusNotFound, status)

	status, body = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b", nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, true, body["deleted"])
	assert.Equal(t, "ollama", body["backend"], "the delete echoes the backend it resolved to")
	assert.Equal(t, true, body["unwired"])
	assert.Zero(t, f.wirer.count(), "delete unwires by default")
	status, _ = f.do(t, http.MethodGet, Prefix+"/models/qwen3:0.6b", nil)
	assert.Equal(t, http.StatusNotFound, status)
}

// A delete the backend fails leaves the model wired: the weights go before
// the ModelConfig.
func TestDeleteTheBackendFailsKeepsTheModelConfig(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)

	f.backend.mu.Lock()
	f.backend.deleteErr = fmt.Errorf("%w: ollama is restarting", backend.ErrUnavailable)
	f.backend.mu.Unlock()
	status, body = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b", nil)
	require.Equal(t, http.StatusServiceUnavailable, status, body)
	_, ok := f.wirer.get(backend.NameOllama, "qwen3:0.6b")
	assert.True(t, ok, "the failed delete left the ModelConfig")

	f.backend.mu.Lock()
	f.backend.deleteErr = nil
	f.backend.mu.Unlock()
	status, body = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b", nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Zero(t, f.wirer.count(), "the delete unwired once the weights were gone")
}

func TestDeleteWithUnwireFalseKeepsTheModelConfig(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)

	status, body = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b?deleteModelConfig=false", nil)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, true, body["deleted"])
	require.Equal(t, false, body["unwired"])
	require.Equal(t, 1, f.wirer.count())
}

// A delete repeated after the weights went, its ModelConfig left, removes
// the ModelConfig: the delete is idempotent. With nothing left, it is a 404.
func TestDeleteRepeatedAfterTheWeightsWentUnwires(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)
	f.backend.mu.Lock()
	delete(f.backend.models, "qwen3:0.6b")
	f.backend.mu.Unlock()

	plan, err := f.svc.PlanDelete(t.Context(), "", "qwen3:0.6b", true)
	require.NoError(t, err)
	assert.False(t, plan.Present)
	require.NotNil(t, plan.Wiring)
	assert.Equal(t, "qwen3-0-6b", plan.Wiring.ModelConfig, "the dry run names the ModelConfig the repeat removes")
	assert.Equal(t, 1, f.wirer.count(), "the dry run changed nothing")

	status, body = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b", nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "ollama", body["backend"])
	assert.Zero(t, f.wirer.count())

	status, _ = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b", nil)
	assert.Equal(t, http.StatusNotFound, status)
	status, _ = f.do(t, http.MethodDelete, Prefix+"/models/qwen3:0.6b?deleteModelConfig=false", nil)
	assert.Equal(t, http.StatusNotFound, status)
}

// A load of a model whose delete is running waits for the delete.
func TestLoadWaitsForADeleteOfTheSameModel(t *testing.T) {
	f := newFixture(t, true)
	hold := make(chan struct{})
	f.backend.mu.Lock()
	f.backend.deleteHold = hold
	f.backend.mu.Unlock()
	deleted := make(chan error, 1)
	go func() {
		_, err := f.svc.Delete(t.Context(), "", "qwen3:0.6b", false)
		deleted <- err
	}()
	<-hold

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.svc.Load(ctx, service.LoadOptions{Model: "qwen3:0.6b"})
	require.ErrorIs(t, err, context.Canceled, "the load waited for the delete's lock")

	close(hold)
	require.NoError(t, <-deleted)
	_, err = f.svc.Load(t.Context(), service.LoadOptions{Model: "qwen3:0.6b"})
	require.ErrorIs(t, err, backend.ErrNotFound, "the load after the delete finds no weights")
}

func TestWireUnwireAndDisabled(t *testing.T) {
	f := newFixture(t, true)
	status, body := f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "qwen3-0-6b", body["modelConfig"].(map[string]any)["name"])
	assert.Nil(t, body["modelConfig"].(map[string]any)["apiKeyPassthrough"], "the backend decides by default")
	status, body = f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b", "apiKeyPassthrough": true})
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, true, body["modelConfig"].(map[string]any)["apiKeyPassthrough"], "the caller's shape reaches the ModelConfig on any backend")
	status, body = f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b", "apiKeyPassthrough": true, "apiKeySecret": "my-key"})
	assert.Equal(t, http.StatusBadRequest, status, body)
	assert.Contains(t, body["detail"], "mutually exclusive")
	status, body = f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b", "apiKeySecret": "my-key"})
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "my-key", body["modelConfig"].(map[string]any)["apiKeySecret"], "a static key of the caller's")
	status, _ = f.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "missing:1b"})
	assert.Equal(t, http.StatusNotFound, status)
	status, body = f.do(t, http.MethodPost, Prefix+"/models/unwire", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, map[string]any{"name": "qwen3-0-6b", "namespace": "kagent"}, body["modelConfig"], "the answer names the ModelConfig it deleted")
	assert.Equal(t, true, body["removed"])
	assert.Equal(t, "apply", body["mode"])
	assert.Zero(t, f.wirer.count())
	status, body = f.do(t, http.MethodPost, Prefix+"/models/unwire", map[string]any{"model": "qwen3:0.6b"})
	require.Equal(t, http.StatusOK, status, body)
	assert.Nil(t, body["modelConfig"], "nothing wired, nothing removed")
	assert.Equal(t, false, body["removed"])

	nf := newFixture(t, false)
	status, body = nf.do(t, http.MethodPost, Prefix+"/models/wire", map[string]any{"model": "qwen3:0.6b"})
	assert.Equal(t, http.StatusNotImplemented, status)
	assert.Equal(t, "unsupported", body["code"])
	status, _ = nf.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "x:1", "wire": true})
	assert.Equal(t, http.StatusNotImplemented, status, "explicit wire=true without Kubernetes access is refused")
	status, body = nf.do(t, http.MethodPost, Prefix+"/models/pull", map[string]any{"model": "x:1"})
	assert.Equal(t, http.StatusAccepted, status)
	assert.Equal(t, false, body["job"].(map[string]any)["wire"], "autoWire silently degrades without Kubernetes access")
}

func TestUnsupportedCapability(t *testing.T) {
	f := newFixture(t, false)
	f.backend.caps.Load = false
	f.backend.caps.LoadedModels = false
	status, body := f.load(t, map[string]any{"model": "qwen3:0.6b"})
	assert.Equal(t, http.StatusNotImplemented, status)
	assert.Equal(t, "unsupported", body["code"])
	status, _ = f.do(t, http.MethodGet, Prefix+"/loaded", nil)
	assert.Equal(t, http.StatusNotImplemented, status)
}
