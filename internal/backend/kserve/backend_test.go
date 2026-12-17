package kserve

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/cacheagent"
)

func TestInfoAndCapabilities(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	assert.Equal(t, backend.NameKServe, f.b.Name())
	caps := f.b.Capabilities()
	assert.True(t, caps.Presets && caps.FitCheck && caps.NodeInventory && caps.Search && caps.Pull && caps.Load)
	assert.False(t, caps.Wire, "wire is the service's call")
	info := f.b.Info(ctx)
	assert.True(t, info.Healthy, info.Message)
	assert.Equal(t, "serving.kserve.io/v1alpha2", info.Version)
	assert.Contains(t, info.Endpoint, testServingNS)
	assert.Empty(t, info.AgentEndpoint, "no single agent-facing endpoint: every served model has its own address")
	assert.Empty(t, info.Message, "discovery found, the llm-d control plane installed")
	assert.Equal(t, backend.Loading{}, info.Loading, "kserve: nothing loads a stopped LLMInferenceService on request, nothing evicts a running one, no keep-alive")

	s := f.b.cfg.settings(ctx)
	assert.True(t, s.DiscoveryFound)
	assert.Equal(t, testServingNS, s.Namespace)
	assert.Equal(t, DefaultCacheClaim, s.CacheClaim)
	assert.Equal(t, testPlatformNS, s.PresetNamespace)
	assert.True(t, s.LLMServed)
	assert.Equal(t, testControlPlaneNS, s.ControlPlane, "the well-known config's namespace")
	assert.Empty(t, s.servingUnavailable())
}

func TestOptionsOverrideDiscovery(t *testing.T) {
	f := newFixture(t)
	f.b.opts.Namespace = "elsewhere"
	f.b.opts.CacheClaim = "other-claim"
	f.b.cfg = newConfig(f.b.opts, f.b.log)
	s := f.b.cfg.settings(context.Background())
	assert.Equal(t, "elsewhere", s.Namespace)
	assert.Equal(t, "other-claim", s.CacheClaim)
	assert.Equal(t, testPlatformNS, s.PresetNamespace, "discovery still fills the rest")
}

func TestListPresets(t *testing.T) {
	f := newFixture(t)
	presets, err := f.b.ListPresets(context.Background())
	require.NoError(t, err)
	require.Len(t, presets, 2)
	assert.Equal(t, "big", presets[0].Name)
	assert.Equal(t, bigRepo, presets[0].Model)
	assert.Equal(t, 100*gib, presets[0].WeightsBytes)
	assert.Equal(t, gib, presets[0].OverheadBytes)
	assert.Equal(t, 101*gib, presets[0].RequiredBytes)
	assert.Equal(t, "agent-platform-chat-template-big", presets[0].ChatTemplate)
	assert.Equal(t, map[string]string{"accelerator": "gpu"}, presets[0].NodeSelector)
	assert.Equal(t, "tiny", presets[1].Name)
	assert.Equal(t, "shipped", presets[1].Source)
}

func TestSearchAnnotatesPresets(t *testing.T) {
	f := newFixture(t)
	hits, err := f.b.Search(context.Background(), "tiny", 10)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.Equal(t, tinyRepo, hits[0].ID)
	assert.Equal(t, []string{"tiny"}, hits[0].Presets)
	assert.Empty(t, hits[1].Presets)
	_, err = f.b.Search(context.Background(), "  ", 10)
	assert.ErrorIs(t, err, backend.ErrInvalid)
}

func TestFitCheck(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Tiny model, no preset numbers needed: sizes from the tree (no index).
	res, err := f.b.FitCheck(ctx, backend.FitRequest{Model: tinyRepo})
	require.NoError(t, err)
	assert.True(t, res.Fits, res.Reason)
	assert.Equal(t, weightsSourceTree, res.WeightsSource)
	assert.EqualValues(t, 453864, res.WeightsBytes)
	assert.EqualValues(t, 807+453864+3561811, res.DownloadBytes, "a pull fetches the whole repository")
	assert.Equal(t, gib, res.OverheadBytes, "the tiny preset's overhead")
	assert.Equal(t, "tiny", res.Preset)
	assert.Equal(t, testCacheNode, res.Node, "cache node preferred")
	assert.Equal(t, budgetSourceAllocatable, res.BudgetSource)
	assert.Equal(t, 64*gib, res.BudgetBytes)
	assert.False(t, res.Cached)

	// Big model: 100 GiB (from the safetensors index) + 1 GiB > 64 GiB on the cache node.
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Model: bigRepo})
	require.NoError(t, err)
	assert.False(t, res.Fits)
	assert.Equal(t, weightsSourceIndex, res.WeightsSource)
	assert.Equal(t, 100*gib, res.WeightsBytes)
	assert.Contains(t, res.Reason, "exceed")
	assert.Contains(t, res.Reason, testCacheNode)
	assert.Contains(t, res.Reason, "100.0 GiB weights (safetensors-index)", "the refusal names the sizing source")

	// A repack whose index keeps the original total (100 GiB) over 31 GiB of
	// shards: the shards size it, and it fits where the declared total would not.
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Model: repackRepo})
	require.NoError(t, err)
	assert.True(t, res.Fits, res.Reason)
	assert.Equal(t, weightsSourceShards, res.WeightsSource)
	assert.Equal(t, 31*gib, res.WeightsBytes)
	assert.Contains(t, res.Reason, "31.0 GiB weights (safetensors-shards)")

	// ... but fits the GPU node when asked for it (GPU labels budget 128 GiB).
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Model: bigRepo, Node: testGPUNode})
	require.NoError(t, err)
	assert.True(t, res.Fits, res.Reason)
	assert.Equal(t, budgetSourceGPULabels, res.BudgetSource)
	assert.Equal(t, 128*gib, res.BudgetBytes)

	// Unknown node / unknown model / bad reference.
	_, err = f.b.FitCheck(ctx, backend.FitRequest{Model: "nobody/nothing"})
	assert.ErrorIs(t, err, backend.ErrNotFound)
	_, err = f.b.FitCheck(ctx, backend.FitRequest{Model: "just-a-name"})
	assert.ErrorIs(t, err, backend.ErrInvalid)
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Model: tinyRepo, Node: "ghost"})
	require.NoError(t, err)
	assert.False(t, res.Fits)
	assert.Contains(t, res.Reason, `node "ghost" not found`)

	// Preset name alone resolves the model.
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Preset: "tiny"})
	require.NoError(t, err)
	assert.Equal(t, tinyRepo, res.Model)

	// Gated without a token: refused with guidance; with the token configured
	// in the Secret the hub answers.
	_, err = f.b.FitCheck(ctx, backend.FitRequest{Model: gatedRepo})
	assert.ErrorIs(t, err, backend.ErrInvalid)
	f.hub.token = "hf_secret"
	_, err = f.cs.CoreV1().Secrets(testServingNS).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "hf-token", Namespace: testServingNS}, Data: map[string][]byte{"token": []byte("hf_secret\n")}}, metav1.CreateOptions{})
	require.NoError(t, err)
	f.b.tokenAt = time.Time{}
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Model: gatedRepo})
	require.NoError(t, err)
	assert.True(t, res.Gated)
	assert.True(t, res.TokenConfigured)
	assert.True(t, res.Fits, res.Reason)
}

// TestFitCheckHubUnreachable: a hub that never answers (an egress policy
// dropping the SYNs; here a handler that blocks until the client gives up)
// must not outlive the caller's meta-tool deadline — the fit check answers
// from the preset's requirements within the hub lookup timeout and says so,
// and a model no preset serves fails within the same bound with the same
// words (giantswarm/model-manager#88).
func TestFitCheckHubUnreachable(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(silent.Close)
	f.b.hub.base = silent.URL
	f.b.opts.HFTimeout = 200 * time.Millisecond
	const bound = 2 * time.Second // far below the client's 30 s, generous for CI

	start := time.Now()
	res, err := f.b.FitCheck(ctx, backend.FitRequest{Preset: "tiny"})
	require.NoError(t, err)
	assert.Less(t, time.Since(start), bound, "the fit check answers within the hub timeout")
	assert.Equal(t, weightsSourcePreset, res.WeightsSource)
	assert.Equal(t, tinyRepo, res.Model)
	assert.True(t, res.Fits, res.Reason)
	assert.Contains(t, res.Reason, "fit within")
	assert.Contains(t, res.Reason, "; weights from the preset's requirements: the Hugging Face Hub did not answer within 200ms")
	assert.False(t, res.Gated, "not answering is not a refusal")
	assert.Zero(t, res.DownloadBytes, "nothing sized the download")

	// The same bound without a preset to fall back to: an error, in time,
	// that says why.
	start = time.Now()
	_, err = f.b.FitCheck(ctx, backend.FitRequest{Model: presetlessRepo})
	assert.Less(t, time.Since(start), bound)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "the Hugging Face Hub did not answer within 200ms")

	// Search is bounded the same way.
	start = time.Now()
	_, err = f.b.Search(ctx, "tiny", 5)
	assert.Less(t, time.Since(start), bound)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "did not answer within 200ms")

	// A hub that answers keeps sizing from the hub: the bound changes nothing.
	f.b.hub.base = f.hub.srv.URL
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Preset: "tiny"})
	require.NoError(t, err)
	assert.Equal(t, weightsSourceTree, res.WeightsSource)
	assert.NotContains(t, res.Reason, "preset's requirements")
}

func TestListModelsMergesCacheAndServed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.setEntries(testCacheNode,
		cacheEntry{Dir: "tiny", Bytes: 453864, Files: 2, HasModel: true},
		cacheEntry{Dir: "hf-internal-testing-tiny-random-gpt2", Bytes: 500, Files: 3, Marker: &marker{Model: "hf-internal-testing/tiny-random-gpt2", Revision: "abc"}},
		cacheEntry{Dir: "unknown-dir", Bytes: 7, Files: 1, HasModel: true},
		// Hugging Face client internals on the same claim: no model at the top level.
		cacheEntry{Dir: "hf-home", Bytes: 1539458569, Files: 11},
		cacheEntry{Dir: "xet", Bytes: 99, Files: 4},
	)
	// A served model whose weights are not cached.
	require.NoError(t, f.b.createServing(ctx, f.b.composeLLM(mustPreset(t, f, "big"), f.b.cfg.settings(ctx), "", referenceShape(mustPreset(t, f, "big")))))

	models, err := f.b.ListModels(ctx)
	require.NoError(t, err)
	byName := map[string]backend.Model{}
	for _, m := range models {
		byName[m.Name] = m
	}
	require.Len(t, models, 4, models)
	assert.NotContains(t, byName, "hf-home", "a directory without a model is not a download")
	assert.NotContains(t, byName, "xet")
	tiny := byName[tinyRepo]
	assert.Equal(t, "tiny", tiny.Path)
	assert.Equal(t, "tiny", tiny.Preset)
	assert.Equal(t, testCacheNode, tiny.Node)
	assert.True(t, *tiny.Downloaded)
	assert.Equal(t, "vLLM", tiny.Format)
	assert.Equal(t, []string{"chat", "tools"}, tiny.Capabilities)
	marked := byName["hf-internal-testing/tiny-random-gpt2"]
	assert.Equal(t, "abc", marked.Digest)
	assert.Empty(t, marked.Preset)
	assert.Equal(t, "unknown-dir", byName["unknown-dir"].Name)
	big := byName[bigRepo]
	assert.False(t, *big.Downloaded)
	assert.Equal(t, "big", big.Path)
	assert.Equal(t, 100*gib, big.SizeBytes)

	// GetModel by id, by directory, by preset name; preset-only virtual model.
	m, err := f.b.GetModel(ctx, "ORG/tiny")
	require.NoError(t, err)
	assert.Equal(t, tinyRepo, m.Name)
	m, err = f.b.GetModel(ctx, "hf-internal-testing-tiny-random-gpt2")
	require.NoError(t, err)
	assert.Equal(t, "hf-internal-testing/tiny-random-gpt2", m.Name)
	m, err = f.b.GetModel(ctx, "big")
	require.NoError(t, err)
	assert.Equal(t, bigRepo, m.Name)
	_, err = f.b.GetModel(ctx, "nobody/nothing")
	assert.ErrorIs(t, err, backend.ErrNotFound)
	_, err = f.b.GetModel(ctx, "hf-home")
	assert.ErrorIs(t, err, backend.ErrNotFound, "client internals are not models")

	// Scans are cached within the TTL.
	before := f.scans
	_, err = f.b.ListModels(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, f.scans)
}

func mustPreset(t *testing.T, f *fixture, name string) *servingPreset {
	t.Helper()
	presets, _, err := f.b.presets(context.Background())
	require.NoError(t, err)
	p := indexPresets(presets).byName[name]
	require.NotNil(t, p)
	return p
}

func TestLoadUnloadLifecycle(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Unknown on the hub -> not found; no preset -> refused; unfit preset -> refused with the reason.
	err := f.b.Load(ctx, backend.LoadRequest{Name: "nobody/nothing"})
	assert.ErrorIs(t, err, backend.ErrNotFound)
	err = f.b.Load(ctx, backend.LoadRequest{Name: presetlessRepo})
	assert.ErrorIs(t, err, backend.ErrInvalid)
	assert.ErrorContains(t, err, "no serving preset serves")
	err = f.b.Load(ctx, backend.LoadRequest{Name: bigRepo})
	assert.ErrorIs(t, err, backend.ErrUnfit)

	// Fits: the LLMInferenceService appears; loading again is a no-op.
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: tinyRepo}))
	obj := f.llmisvc(ctx, "tiny")
	assert.Equal(t, "hf://"+tinyRepo, mustNested(t, obj, "spec", "model", "uri"))
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Preset: "tiny"}))

	loaded, err := f.b.ListLoaded(ctx)
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.Equal(t, tinyRepo, loaded[0].Name)
	assert.Equal(t, "tiny", loaded[0].Resource)
	assert.Equal(t, kindLLMInferenceService, loaded[0].Kind, "a loaded model names its kind")
	assert.Equal(t, statusPending, loaded[0].Status)
	assert.Equal(t, workloadURL("tiny", testServingNS), loaded[0].Endpoint, "the workload Service until KServe publishes an address")
	assert.EqualValues(t, 1, loaded[0].GPUs)

	// The endpoint agents get: OpenAI provider, the workload Service, the
	// served name = spec.model.name, the ModelConfig named after the object.
	ep := f.b.AgentEndpoint(tinyRepo)
	assert.Equal(t, "OpenAI", ep.Provider)
	assert.Equal(t, workloadURL("tiny", testServingNS)+"/v1", ep.BaseURL)
	assert.Equal(t, tinyRepo, ep.Model, "the well-known template serves under spec.model.name")
	assert.Equal(t, "tiny", ep.Name)
	assert.True(t, ep.PlaceholderAPIKey, "the in-cluster workload Service is keyless vLLM: kagent's placeholder key")
	assert.False(t, ep.APIKeyPassthrough)
	ep = f.b.AgentEndpoint(bigRepo)
	assert.Equal(t, workloadURL("big", testServingNS)+"/v1", ep.BaseURL, "unserved models resolve through their preset")
	assert.Equal(t, bigRepo, ep.Model)

	// Readiness: patch the status like the controller would; WaitReady returns
	// once the runtime answered its first request.
	f.serve("tiny", vllmServer(t, devVersion, generateDoc))
	llmisvcs := f.dyn.Resource(llmisvcGVR).Namespace(testServingNS)
	created, err := llmisvcs.Get(ctx, "tiny", metav1.GetOptions{})
	require.NoError(t, err)
	waitErr := make(chan error, 1)
	go func() { waitErr <- f.b.WaitReady(ctx, tinyRepo) }()
	time.Sleep(30 * time.Millisecond)
	created.Object["status"] = map[string]any{
		"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		// A cluster-local address published with the ingress urlScheme: the
		// Service speaks plain HTTP regardless.
		"url": "https://tiny-kserve-workload-svc.model-serving.svc.cluster.local/",
	}
	_, err = llmisvcs.Update(ctx, created, metav1.UpdateOptions{})
	require.NoError(t, err)
	select {
	case err := <-waitErr:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("WaitReady did not return after the status became Ready")
	}
	loaded, err = f.b.ListLoaded(ctx)
	require.NoError(t, err)
	assert.Equal(t, statusReady, loaded[0].Status)
	assert.Equal(t, "http://tiny-kserve-workload-svc.model-serving.svc.cluster.local", loaded[0].Endpoint, "the published address wins, with the http scheme the Service speaks")
	assert.Equal(t, "http://tiny-kserve-workload-svc.model-serving.svc.cluster.local/v1", f.b.AgentEndpoint(tinyRepo).BaseURL, "agents are wired to the http Service, never to the ingress scheme")

	// A hand-written LLMInferenceService of the same name blocks a load and
	// cannot be unloaded here (409); it is still listed.
	_, err = llmisvcs.Create(ctx, llmisvcObject("big", "hf://"+bigRepo, map[string]string{ManagedByLabel: "kustomize"}), metav1.CreateOptions{})
	require.NoError(t, err)
	err = f.b.Load(ctx, backend.LoadRequest{Name: bigRepo, Node: testGPUNode})
	assert.ErrorIs(t, err, backend.ErrConflict)
	assert.ErrorContains(t, err, "LLMInferenceService model-serving/big exists")
	err = f.b.Unload(ctx, bigRepo)
	assert.ErrorIs(t, err, backend.ErrConflict)
	loaded, err = f.b.ListLoaded(ctx)
	require.NoError(t, err)
	require.Len(t, loaded, 2, "foreign LLMInferenceServices are listed too")
	for _, l := range loaded {
		if l.Resource == "big" {
			assert.Equal(t, "kustomize", l.ManagedBy)
		}
	}

	// One the portal created from a preset (preset label, managed-by
	// backstage) is manageable: loading it again is a no-op, unload deletes it.
	require.NoError(t, llmisvcs.Delete(ctx, "big", metav1.DeleteOptions{}))
	portal := f.b.composeLLM(mustPreset(t, f, "big"), f.b.cfg.settings(ctx), "", referenceShape(mustPreset(t, f, "big")))
	portal.SetLabels(map[string]string{ManagedByLabel: "backstage", PresetLabel: "big"})
	portal.SetAnnotations(nil)
	_, err = llmisvcs.Create(ctx, portal, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: bigRepo}), "same model behind the same preset: no-op")
	ep = f.b.AgentEndpoint(bigRepo)
	assert.Equal(t, "big", ep.Name, "the ModelConfig is named after the LLMInferenceService")
	assert.Equal(t, bigRepo, ep.Model)
	require.NoError(t, f.b.Unload(ctx, bigRepo))
	_, err = llmisvcs.Get(ctx, "big", metav1.GetOptions{})
	assert.Error(t, err, "the portal-created LLMInferenceService was deleted")

	// Unload ours; the cache is untouched.
	require.NoError(t, f.b.Unload(ctx, tinyRepo))
	_, err = llmisvcs.Get(ctx, "tiny", metav1.GetOptions{})
	assert.Error(t, err)
	err = f.b.Unload(ctx, tinyRepo)
	assert.ErrorIs(t, err, backend.ErrNotFound)
}

func mustNested(t *testing.T, obj map[string]any, fields ...string) string {
	t.Helper()
	v, ok, err := unstructured.NestedString(obj, fields...)
	require.NoError(t, err)
	require.True(t, ok, strings.Join(fields, "."))
	return v
}

func TestPullRunsAJobWithProgress(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unfit and gated are refused before any Job exists.
	err := f.b.Pull(ctx, backend.PullRequest{Ref: bigRepo}, nil)
	assert.ErrorIs(t, err, backend.ErrUnfit)
	err = f.b.Pull(ctx, backend.PullRequest{Ref: gatedRepo}, nil)
	assert.ErrorIs(t, err, backend.ErrInvalid)
	jobs, _ := f.cs.BatchV1().Jobs(testServingNS).List(ctx, metav1.ListOptions{})
	assert.Empty(t, jobs.Items)

	plan := downloadPlan{Dir: "tiny", Node: testCacheNode, Claim: DefaultCacheClaim}
	f.completeJob(ctx, plan.jobName(), "INFO start\nPROGRESS 1000\nPROGRESS 200000\n")
	var samples []backend.Progress
	err = f.b.Pull(ctx, backend.PullRequest{Ref: tinyRepo}, func(p backend.Progress) { samples = append(samples, p) })
	require.NoError(t, err)
	require.NotEmpty(t, samples)
	last := samples[len(samples)-1]
	assert.Equal(t, "downloaded", last.Status)
	assert.EqualValues(t, 807+453864+3561811, last.BytesTotal)
	assert.Equal(t, last.BytesTotal, last.BytesCompleted)
	var sawProgress bool
	for _, s := range samples {
		if s.Status == "downloading" && s.BytesCompleted == 200000 {
			sawProgress = true
		}
	}
	assert.True(t, sawProgress, "progress read from the pod log: %+v", samples)
	for _, s := range samples {
		assert.Equal(t, testCacheNode, s.Node, "every sample says which node the download lands on: %+v", s)
		assert.Equal(t, "tiny", s.Preset, "and which preset it is for: %+v", s)
	}

	job, err := f.cs.BatchV1().Jobs(testServingNS).Get(ctx, plan.jobName(), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, tinyRepo, job.Annotations[ModelAnnotation])
	assert.Equal(t, "tiny", job.Annotations[DirAnnotation])
	assert.Equal(t, testCacheNode, job.Annotations[NodeAnnotation], "pinned to the cache node")
	assert.Equal(t, "tiny", job.Annotations[PresetAnnotation])
	pod := job.Spec.Template.Spec
	assert.Equal(t, testCacheNode, pod.NodeName)
	require.Len(t, pod.InitContainers, 1)
	assert.Contains(t, pod.InitContainers[0].Command[2], `"/cache/tiny"`)
	assert.EqualValues(t, cacheUID, *pod.InitContainers[0].SecurityContext.RunAsUser, "the cache directory is created as the cache uid, not root")
	require.Len(t, pod.Containers, 1)
	assert.Equal(t, DefaultDownloadImage, pod.Containers[0].Image)
	assert.EqualValues(t, cacheUID, *pod.Containers[0].SecurityContext.RunAsUser)
	env := map[string]corev1.EnvVar{}
	for _, e := range pod.Containers[0].Env {
		env[e.Name] = e
	}
	assert.Equal(t, "hf://"+tinyRepo, env["MM_SRC"].Value)
	assert.Equal(t, "/cache/tiny", env["MM_DST"].Value)
	assert.Equal(t, "hf-token", env["HF_TOKEN"].ValueFrom.SecretKeyRef.Name)
	assert.True(t, *env["HF_TOKEN"].ValueFrom.SecretKeyRef.Optional)
	assert.Equal(t, DefaultCacheClaim, pod.Volumes[0].PersistentVolumeClaim.ClaimName)

	// Already cached: no new Job, immediate success.
	f.setEntries(testCacheNode, cacheEntry{Dir: "tiny", Bytes: 453864, Files: 2, Marker: &marker{Model: tinyRepo}})
	require.NoError(t, f.cs.BatchV1().Jobs(testServingNS).Delete(ctx, plan.jobName(), metav1.DeleteOptions{}))
	samples = nil
	require.NoError(t, f.b.Pull(ctx, backend.PullRequest{Ref: tinyRepo}, func(p backend.Progress) { samples = append(samples, p) }))
	require.Len(t, samples, 1)
	assert.Equal(t, "already cached", samples[0].Status)
	assert.Equal(t, testCacheNode, samples[0].Node)
	assert.Equal(t, "tiny", samples[0].Preset)
	jobs, _ = f.cs.BatchV1().Jobs(testServingNS).List(ctx, metav1.ListOptions{})
	assert.Empty(t, jobs.Items)
}

// A download that stalls ends as a failed pull whose error is the script's
// stall line — what pullProgress and list_downloaded_models show — not an endless
// "downloading" (giantswarm/model-manager#106).
func TestPullFailsAStalledDownloadWithTheReason(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	plan := downloadPlan{Dir: "tiny", Node: testCacheNode, Claim: DefaultCacheClaim}
	stall := "DOWNLOAD STALLED: no bytes written to /cache/tiny for 600s (1000 bytes on disk, HF_HUB_DISABLE_XET=1 HF_HUB_ENABLE_HF_TRANSFER=1); partial files stay for a retry"
	f.failJob(ctx, plan.jobName(), "INFO start\nPROGRESS 1000\nPROGRESS 1000\n"+stall+"\n",
		"PodFailurePolicy", "Container download for pod "+testServingNS+"/"+plan.jobName()+"-abcde failed with exit code 3 matching FailJob rule at index 0")
	var samples []backend.Progress
	err := f.b.Pull(ctx, backend.PullRequest{Ref: tinyRepo}, func(p backend.Progress) { samples = append(samples, p) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "download failed: PodFailurePolicy Container download for pod")
	assert.Contains(t, err.Error(), stall, "the stall line is the reason")
	assert.NotContains(t, err.Error(), "PROGRESS", "not the log tail")
	require.NotEmpty(t, samples)
	assert.Equal(t, "downloading", samples[len(samples)-1].Status)
	assert.EqualValues(t, 1000, samples[len(samples)-1].BytesCompleted, "the last bytes read before the stall")
}

func TestPullCancellationPreservesDownloadForAdoption(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.b.Pull(ctx, backend.PullRequest{Ref: tinyRepo}, nil) }()
	plan := downloadPlan{Dir: "tiny", Node: testCacheNode, Claim: DefaultCacheClaim}
	require.Eventually(t, func() bool {
		_, err := f.cs.BatchV1().Jobs(testServingNS).Get(context.Background(), plan.jobName(), metav1.GetOptions{})
		return err == nil
	}, 2*time.Second, 5*time.Millisecond)

	// The active Job is what a restarted model-manager adopts.
	pulls, err := f.b.RunningPulls(context.Background())
	require.NoError(t, err)
	require.Len(t, pulls, 1)
	assert.Equal(t, tinyRepo, pulls[0].Ref)
	assert.Equal(t, "tiny", pulls[0].Preset)
	assert.Equal(t, testCacheNode, pulls[0].Node)

	cancel()
	select {
	case err := <-done:
		assert.True(t, errors.Is(err, context.Canceled), err)
	case <-time.After(3 * time.Second):
		t.Fatal("pull did not stop on cancel")
	}
	_, err = f.cs.BatchV1().Jobs(testServingNS).Get(context.Background(), plan.jobName(), metav1.GetOptions{})
	require.NoError(t, err, "detaching a task preserves the shared Kubernetes Job")
}

func TestDeleteRemovesCacheDirectory(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.setEntries(testCacheNode, cacheEntry{Dir: "tiny", Bytes: 453864, Files: 2, HasModel: true})
	f.completePods(ctx)

	// The serving reconciliation records the directory for deletion after unload.
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: tinyRepo}))
	err := f.b.Delete(ctx, tinyRepo)
	assert.ErrorIs(t, err, backend.ErrConflict)
	require.NoError(t, f.b.ReconcileServing(ctx))
	cm, err := f.cs.CoreV1().ConfigMaps(testServingNS).Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, cm.Data, "tiny", "the LLMInferenceService's directory is in the cache index")
	require.NoError(t, f.b.Unload(ctx, tinyRepo))
	require.Eventually(t, func() bool { return f.b.inv.fresh(testCacheNode, f.b.opts.InventoryTTL) != nil }, time.Second, 5*time.Millisecond, "the unload rescanned the cache in the background")

	// Not cached -> not found; cached -> a cleanup Job runs on the cache node
	// and the index forgets the directory.
	err = f.b.Delete(ctx, bigRepo)
	assert.ErrorIs(t, err, backend.ErrNotFound)
	require.NoError(t, f.b.Delete(ctx, tinyRepo))
	jobs, err := f.cs.BatchV1().Jobs(testServingNS).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items, "the cleanup Job is removed afterwards (its pod goes with it)")
	assert.Equal(t, 3, f.scanCount(), "the load's, the served-conflict read's and the unload's background scan; the deletes read the fresh inventory and the last one invalidated it without a scan")
	_, err = f.cs.CoreV1().ConfigMaps(testServingNS).Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the removed directory is forgotten, and the ConfigMap goes with its last entry")
}

func TestDeleteCheckAnswersDeletesRefusalAndRemovesNothing(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.setEntries(testCacheNode, cacheEntry{Dir: "tiny", Bytes: 453864, Files: 2, HasModel: true})
	f.completePods(ctx)

	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: tinyRepo}))
	err := f.b.DeleteCheck(ctx, tinyRepo)
	require.ErrorIs(t, err, backend.ErrConflict)
	assert.ErrorContains(t, err, "unload it first")
	assert.ErrorIs(t, f.b.DeleteCheck(ctx, bigRepo), backend.ErrNotFound)

	require.NoError(t, f.b.Unload(ctx, tinyRepo))
	require.NoError(t, f.b.DeleteCheck(ctx, tinyRepo))
	cm, err := f.cs.CoreV1().ConfigMaps(testServingNS).Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, cm.Data, "tiny", "the check removed nothing")
}

func TestListNodes(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.setEntries(testCacheNode,
		cacheEntry{Dir: "tiny", Bytes: 453864, Files: 2, HasModel: true},
		// Client internals occupy the claim but are not models.
		cacheEntry{Dir: "xet", Bytes: 10, Files: 1},
	)
	require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: tinyRepo}))
	// Give the workload a pod on the cache node so its reservation counts.
	pod := workloadPod("tiny", corev1.PodRunning)
	pod.Spec.NodeName = testCacheNode
	_, err := f.cs.CoreV1().Pods(testServingNS).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	servedList, err := f.b.listServed(ctx)
	require.NoError(t, err)
	require.Len(t, servedList, 1)
	assert.Equal(t, testCacheNode, servedList[0].Node, "workload pod -> node")
	assert.Equal(t, "tiny", servedList[0].Preset)

	nodes, err := f.b.ListNodes(ctx)
	require.NoError(t, err)
	require.Len(t, nodes, 2)
	gpu, cache := nodes[0], nodes[1]
	assert.Equal(t, testGPUNode, gpu.Name)
	assert.Equal(t, 128*gib, gpu.BudgetBytes)
	assert.Equal(t, budgetSourceGPULabels, gpu.BudgetSource)
	assert.Equal(t, "GB10", gpu.GPUProduct)
	assert.Nil(t, gpu.Cache, "no cache on the GPU node")
	assert.Equal(t, testCacheNode, cache.Name)
	assert.Equal(t, 64*gib, cache.BudgetBytes)
	assert.Equal(t, shareOf(0.5, 64*gib), cache.ReservedBytes, "the served tiny model holds its --gpu-memory-utilization share of the unified-memory node, more than its weights + overhead")
	require.NotNil(t, cache.Cache)
	assert.Equal(t, DefaultCacheClaim, cache.Cache.Claim)
	assert.Equal(t, 1, cache.Cache.Models, "directories holding a model")
	assert.EqualValues(t, 453874, cache.Cache.BytesUsed, "everything on the claim, client internals included")

	// The reservation shrinks the free budget a load fit-check uses; a load of
	// the same preset does not count against itself.
	res, err := f.b.fitCheck(ctx, backend.FitRequest{Model: bigRepo, Node: testCacheNode})
	require.NoError(t, err)
	assert.Equal(t, cache.ReservedBytes, res.Result.ReservedBytes)
	assert.Equal(t, cache.FreeBytes, res.Result.FreeBytes)
	assert.False(t, res.Result.Fits)
	res, err = f.b.fitCheck(ctx, backend.FitRequest{Model: tinyRepo, Node: testCacheNode})
	require.NoError(t, err)
	assert.EqualValues(t, 0, res.Result.ReservedBytes)
	assert.True(t, res.Result.Fits)
	// check_model_fit reads the reservation the load reads, and judges the same
	// (giantswarm/model-manager#149).
	fit, err := f.b.FitCheck(ctx, backend.FitRequest{Model: bigRepo, Node: testCacheNode})
	require.NoError(t, err)
	assert.Equal(t, cache.ReservedBytes, fit.ReservedBytes, "the served tiny model on the node")
	assert.Equal(t, cache.FreeBytes, fit.FreeBytes)
	assert.False(t, fit.Fits)
	assert.Contains(t, fit.Reason, reservedNote(cache.ReservedBytes))
}

func TestSharedCacheAndMissingClaim(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Drop the node affinity: shared storage, one scan wherever it lands.
	pv, err := f.cs.CoreV1().PersistentVolumes().Get(ctx, "pv-cache", metav1.GetOptions{})
	require.NoError(t, err)
	pv.Spec.NodeAffinity = nil
	_, err = f.cs.CoreV1().PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{})
	require.NoError(t, err)
	loc, err := f.b.cacheNodes(ctx)
	require.NoError(t, err)
	assert.True(t, loc.Shared)
	f.setEntries(testCacheNode, cacheEntry{Dir: "tiny", Bytes: 1, Files: 1, HasModel: true})
	models, err := f.b.ListModels(ctx)
	require.NoError(t, err)
	require.Len(t, models, 1)
	assert.Equal(t, testCacheNode, models[0].Node, "the scan pod's node")
	nodes, err := f.b.ListNodes(ctx)
	require.NoError(t, err)
	for _, n := range nodes {
		require.NotNil(t, n.Cache, n.Name)
		assert.True(t, n.Cache.Shared)
	}

	// No claim at all: inventory is served models only, nodes carry no cache.
	require.NoError(t, f.cs.CoreV1().PersistentVolumeClaims(testServingNS).Delete(ctx, DefaultCacheClaim, metav1.DeleteOptions{}))
	f.b.inv.invalidate()
	models, err = f.b.ListModels(ctx)
	require.NoError(t, err)
	assert.Empty(t, models)
	nodes, err = f.b.ListNodes(ctx)
	require.NoError(t, err)
	for _, n := range nodes {
		assert.Nil(t, n.Cache)
	}
}

func TestNewValidatesOptions(t *testing.T) {
	_, err := New(backend.KServeOptions{})
	assert.ErrorContains(t, err, "Kubernetes access")
	f := newFixture(t)
	_, err = New(backend.KServeOptions{Dynamic: f.dyn, Clientset: f.cs, BudgetSource: "vibes"})
	assert.ErrorContains(t, err, "budget source")
	_, err = New(backend.KServeOptions{Dynamic: f.dyn, Clientset: f.cs, DownloadStorageLimit: "lots"})
	assert.ErrorContains(t, err, "ephemeral-storage limit")
	_, err = New(backend.KServeOptions{Dynamic: f.dyn, Clientset: f.cs, DownloadStorageLimit: "0"})
	assert.ErrorContains(t, err, "positive")
	_, err = New(backend.KServeOptions{Dynamic: f.dyn, Clientset: f.cs, DownloadStorageRequest: "2Gi", DownloadStorageLimit: "1Gi"})
	assert.ErrorContains(t, err, "exceeds the limit")
}

func TestNodeBudgetAnnotation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	annotate := func(node, value string) {
		n, err := f.cs.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		require.NoError(t, err)
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		if value == "" {
			delete(n.Annotations, BudgetAnnotation)
		} else {
			n.Annotations[BudgetAnnotation] = value
		}
		_, err = f.cs.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	find := func(nodes []backend.NodeInfo, name string) backend.NodeInfo {
		for _, n := range nodes {
			if n.Name == name {
				return n
			}
		}
		t.Fatalf("node %s missing", name)
		return backend.NodeInfo{}
	}

	// The GPU node's labels say 128 GiB; the operator knows better.
	annotate(testGPUNode, "8.5")
	nodes, err := f.b.ListNodes(ctx)
	require.NoError(t, err)
	gpu := find(nodes, testGPUNode)
	assert.Equal(t, budgetSourceAnnotation, gpu.BudgetSource)
	assert.Equal(t, gibToBytes(8.5), gpu.BudgetBytes)
	assert.Equal(t, gibToBytes(8.5), gpu.FreeBytes)
	assert.Empty(t, gpu.Message)
	assert.Equal(t, budgetSourceAllocatable, find(nodes, testCacheNode).BudgetSource, "other nodes keep the configured source")

	// The fit check and therefore pull/load use the override: 100 GiB + 1 GiB
	// no longer fits the node that used to take it.
	res, err := f.b.FitCheck(ctx, backend.FitRequest{Model: bigRepo, Node: testGPUNode})
	require.NoError(t, err)
	assert.False(t, res.Fits)
	assert.Equal(t, budgetSourceAnnotation, res.BudgetSource)
	assert.Equal(t, gibToBytes(8.5), res.BudgetBytes)
	assert.Contains(t, res.Reason, budgetSourceAnnotation)
	err = f.b.Load(ctx, backend.LoadRequest{Name: bigRepo, Node: testGPUNode})
	assert.ErrorIs(t, err, backend.ErrUnfit)
	err = f.b.Pull(ctx, backend.PullRequest{Ref: bigRepo, Node: testGPUNode}, nil)
	assert.ErrorIs(t, err, backend.ErrUnfit)

	// Garbage, zero and negative values are ignored and reported.
	for _, bad := range []string{"lots", "0", "-4", ""} {
		annotate(testGPUNode, bad)
		if bad == "" {
			break
		}
		nodes, err = f.b.ListNodes(ctx)
		require.NoError(t, err)
		gpu = find(nodes, testGPUNode)
		assert.Equal(t, budgetSourceGPULabels, gpu.BudgetSource, bad)
		assert.Equal(t, 128*gib, gpu.BudgetBytes, bad)
		assert.Contains(t, gpu.Message, BudgetAnnotation, bad)
		assert.Contains(t, gpu.Message, budgetSourceGPULabels, bad)
	}
	nodes, err = f.b.ListNodes(ctx)
	require.NoError(t, err)
	assert.Empty(t, find(nodes, testGPUNode).Message, "no annotation, no message")
}

// agentPodOn puts a ready cache-agent pod on node whose IP is the loopback
// address of the given httptest server (the fake API server assigns no IPs).
func (f *fixture) agentPodOn(ctx context.Context, name, node, hostPort string) {
	f.t.Helper()
	host, _, err := net.SplitHostPort(hostPort)
	require.NoError(f.t, err)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testServingNS, Labels: map[string]string{ComponentLabel: componentCacheAgent, "app.kubernetes.io/instance": "mm"}},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: host, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	_, err = f.cs.CoreV1().Pods(testServingNS).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(f.t, err)
}

func TestDaemonSetInventory(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// A real cache root served by the agent handler, like the DaemonSet does.
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "tiny"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "tiny", "model.safetensors"), make([]byte, 4096), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, markersDir), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, markersDir, "hf-internal.json"), []byte(`{"model":"hf-internal/testing","revision":"r1"}`), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "hf-internal"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "hf-internal", "a.bin"), make([]byte, 10), 0o600))
	// The xet chunk cache: on the claim, not a model.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "xet", "chunk-cache"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "xet", "chunk-cache", "c1"), make([]byte, 7), 0o600))
	agent := httptest.NewServer(cacheagent.Handler(root, testCacheNode, slog.New(slog.DiscardHandler)))
	t.Cleanup(agent.Close)
	_, port, err := net.SplitHostPort(strings.TrimPrefix(agent.URL, "http://"))
	require.NoError(t, err)
	agentPort, err := strconv.Atoi(port)
	require.NoError(t, err)

	// New picks the agent scanner for daemonset mode and validates the mode.
	_, err = New(backend.KServeOptions{Dynamic: f.dyn, Clientset: f.cs, InventoryMode: "cronjob"})
	assert.ErrorContains(t, err, "inventory mode")
	b, err := New(backend.KServeOptions{
		Dynamic: f.dyn, Clientset: f.cs, DiscoveryNamespace: testPlatformNS, HFEndpoint: f.hub.srv.URL,
		InventoryMode: InventoryModeDaemonSet, InventoryAgentPort: agentPort, InventoryTimeout: 5 * time.Second,
		InventoryAgentSelector: DefaultInventoryAgentSelector + ",app.kubernetes.io/instance=mm",
	})
	require.NoError(t, err)
	b.log = slog.New(slog.DiscardHandler)

	// No agent pod yet: the request succeeds, the node reports the error.
	nodes, err := b.ListNodes(ctx)
	require.NoError(t, err)
	var cache *backend.NodeCache
	for _, n := range nodes {
		if n.Name == testCacheNode {
			cache = n.Cache
		}
	}
	require.NotNil(t, cache)
	assert.Equal(t, InventoryModeDaemonSet, cache.Inventory)
	assert.Equal(t, "backend request failed", cache.Error)
	assert.Equal(t, 0, cache.Models)
	pods, err := f.cs.CoreV1().Pods(testServingNS).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, pods.Items, "daemonset mode creates no scan pods")

	// A not-ready agent on the node and a ready one elsewhere do not count.
	f.agentPodOn(ctx, "agent-elsewhere", testGPUNode, strings.TrimPrefix(agent.URL, "http://"))
	f.agentPodOn(ctx, "agent-starting", testCacheNode, strings.TrimPrefix(agent.URL, "http://"))
	starting, err := f.cs.CoreV1().Pods(testServingNS).Get(ctx, "agent-starting", metav1.GetOptions{})
	require.NoError(t, err)
	starting.Status.Conditions[0].Status = corev1.ConditionFalse
	_, err = f.cs.CoreV1().Pods(testServingNS).Update(ctx, starting, metav1.UpdateOptions{})
	require.NoError(t, err)
	b.inv.invalidate()
	_, err = b.ListModels(ctx)
	require.NoError(t, err, "a failed scan is logged, not returned")
	nodes, err = b.ListNodes(ctx)
	require.NoError(t, err)
	for _, n := range nodes {
		if n.Name == testCacheNode {
			assert.Equal(t, "backend request failed", n.Cache.Error)
		}
	}

	// The ready agent on the cache node answers: same inventory model as the
	// scan pod (node, dir, bytes, files, marker -> model name / digest).
	f.agentPodOn(ctx, "agent-ready", testCacheNode, strings.TrimPrefix(agent.URL, "http://"))
	b.inv.invalidate()
	models, err := b.ListModels(ctx)
	require.NoError(t, err)
	require.Len(t, models, 2, models)
	byName := map[string]backend.Model{}
	for _, m := range models {
		byName[m.Name] = m
	}
	assert.NotContains(t, byName, "xet", "the agent's hasModel verdict filters client internals")
	tiny := byName[tinyRepo]
	assert.Equal(t, "tiny", tiny.Path)
	assert.Equal(t, "tiny", tiny.Preset)
	assert.Equal(t, testCacheNode, tiny.Node)
	assert.EqualValues(t, 4096, tiny.SizeBytes)
	assert.True(t, *tiny.Downloaded)
	marked := byName["hf-internal/testing"]
	assert.Equal(t, "hf-internal", marked.Path)
	assert.Equal(t, "r1", marked.Digest)
	nodes, err = b.ListNodes(ctx)
	require.NoError(t, err)
	for _, n := range nodes {
		switch n.Name {
		case testCacheNode:
			require.NotNil(t, n.Cache)
			assert.Empty(t, n.Cache.Error)
			assert.Equal(t, InventoryModeDaemonSet, n.Cache.Inventory)
			assert.Equal(t, 2, n.Cache.Models, "xet is not a model")
			assert.EqualValues(t, 4113, n.Cache.BytesUsed, "but occupies the claim")
		case testGPUNode:
			assert.Nil(t, n.Cache, "the claim is pinned to the cache node")
		}
	}
	pods, err = f.cs.CoreV1().Pods(testServingNS).List(ctx, metav1.ListOptions{LabelSelector: ComponentLabel + "=cache-tool"})
	require.NoError(t, err)
	assert.Empty(t, pods.Items, "still no scan pods")

	// The agent answering garbage is an inventory error, not a crash.
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }))
	t.Cleanup(broken.Close)
	_, port, err = net.SplitHostPort(strings.TrimPrefix(broken.URL, "http://"))
	require.NoError(t, err)
	b.opts.InventoryAgentPort, err = strconv.Atoi(port)
	require.NoError(t, err)
	b.inv.invalidate()
	nodes, err = b.ListNodes(ctx)
	require.NoError(t, err)
	for _, n := range nodes {
		if n.Name == testCacheNode {
			assert.Equal(t, "backend request failed", n.Cache.Error)
		}
	}
}

func TestCacheIndexRemembersTheServingObject(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f.completePods(ctx)
	llmisvcs := f.dyn.Resource(llmisvcGVR).Namespace(testServingNS)
	cms := f.cs.CoreV1().ConfigMaps(testServingNS)
	list := func() map[string]backend.Model {
		t.Helper()
		models, err := f.b.ListModels(ctx)
		require.NoError(t, err)
		out := map[string]backend.Model{}
		for _, m := range models {
			out[m.Path] = m
		}
		return out
	}

	// A directory the storage-initializer filled for a hand-written
	// LLMInferenceService of the same name: while it exists the directory is
	// named after its model URI, and the pair is recorded.
	f.setEntries(testCacheNode, cacheEntry{Dir: "clone", Bytes: 10 * gib, Files: 3, HasModel: true})
	_, err := llmisvcs.Create(ctx, llmisvcObject("clone", "hf://"+tinyRepo+":abc", map[string]string{ManagedByLabel: "kustomize"}), metav1.CreateOptions{})
	require.NoError(t, err)
	clone := list()["clone"]
	assert.Equal(t, tinyRepo, clone.Name)
	assert.Equal(t, "tiny", clone.Preset, "the single preset serving the repository")
	assert.Equal(t, "abc", clone.Digest)
	assert.True(t, *clone.Downloaded)
	_, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "inventory does not write the cache index")
	require.NoError(t, f.b.ReconcileServing(ctx))
	cm, err := cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, ManagedByValue, cm.Labels[ManagedByLabel])
	assert.Equal(t, componentCacheIndex, cm.Labels[ComponentLabel])
	var rec indexEntry
	require.NoError(t, json.Unmarshal([]byte(cm.Data["clone"]), &rec))
	assert.False(t, rec.RecordedAt.IsZero())
	assert.Equal(t, indexEntry{Model: tinyRepo, Revision: "abc", Dir: "clone", Claim: DefaultCacheClaim, Volume: "pv-cache", RecordedAt: rec.RecordedAt}, rec, "bound to the claim and its volume")

	// The LLMInferenceService goes; the directory keeps its repository,
	// preset and revision, and the repository resolves to it.
	require.NoError(t, llmisvcs.Delete(ctx, "clone", metav1.DeleteOptions{}))
	f.b.inv.invalidate()
	clone = list()["clone"]
	assert.Equal(t, tinyRepo, clone.Name)
	assert.Equal(t, "tiny", clone.Preset)
	assert.Equal(t, "abc", clone.Digest)
	m, err := f.b.GetModel(ctx, tinyRepo)
	require.NoError(t, err)
	assert.Equal(t, "clone", m.Path)

	// A second preset serving the same repository makes the repository match
	// ambiguous; the preset label of the LLMInferenceService that filled a
	// directory is remembered and decides. A model URI that is not a
	// Hugging Face repository records nothing.
	_, err = f.cs.CoreV1().ConfigMaps(testPlatformNS).Create(ctx, presetConfigMap("tiny-alt", presetDoc("tiny-alt", tinyRepo, 0.001, "")), metav1.CreateOptions{})
	require.NoError(t, err)
	f.setEntries(testCacheNode,
		cacheEntry{Dir: "clone", Bytes: 10 * gib, Files: 3, HasModel: true},
		cacheEntry{Dir: "labelled", Bytes: 10 * gib, Files: 3, HasModel: true},
		cacheEntry{Dir: "pvc-model", Bytes: 5, Files: 1, HasModel: true},
	)
	_, err = llmisvcs.Create(ctx, llmisvcObject("labelled", "hf://"+tinyRepo, map[string]string{ManagedByLabel: "backstage", PresetLabel: "tiny-alt"}), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = llmisvcs.Create(ctx, llmisvcObject("pvc-model", "pvc://weights/model", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	models := list()
	assert.Empty(t, models["clone"].Preset, "two presets serve the repository and the LLMInferenceService named none")
	assert.Equal(t, "tiny-alt", models["labelled"].Preset)
	assert.Equal(t, "pvc-model", models["pvc-model"].Name, "the LLMInferenceService of the same name still names it")
	require.NoError(t, f.b.ReconcileServing(ctx))
	cm, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, cm.Data["labelled"], `"preset":"tiny-alt"`)
	assert.NotContains(t, cm.Data, "pvc-model")
	require.NoError(t, llmisvcs.Delete(ctx, "labelled", metav1.DeleteOptions{}))
	require.NoError(t, llmisvcs.Delete(ctx, "pvc-model", metav1.DeleteOptions{}))
	models = list()
	assert.Equal(t, tinyRepo, models["labelled"].Name)
	assert.Equal(t, "tiny-alt", models["labelled"].Preset, "remembered with its preset")
	assert.Equal(t, "pvc-model", models["pvc-model"].Name, "nothing remembered: the directory name")

	// A new LLMInferenceService of the same name serving another repository
	// wins over the record and replaces it.
	_, err = llmisvcs.Create(ctx, llmisvcObject("clone", "hf://"+bigRepo, nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, bigRepo, list()["clone"].Name)
	require.NoError(t, f.b.ReconcileServing(ctx))
	cm, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, cm.Data["clone"], `"model":"`+bigRepo+`"`)
	require.NoError(t, llmisvcs.Delete(ctx, "clone", metav1.DeleteOptions{}))

	// Removing the directory forgets it.
	require.NoError(t, f.b.Delete(ctx, bigRepo))
	cm, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, cm.Data, "clone")
	assert.Contains(t, cm.Data, "labelled")

	// Nothing is written while the index already says everything.
	writes := 0
	count := func(k8stesting.Action) (bool, runtime.Object, error) { writes++; return false, nil, nil }
	f.cs.PrependReactor("update", "configmaps", count)
	f.cs.PrependReactor("create", "configmaps", count)
	f.setEntries(testCacheNode, cacheEntry{Dir: "labelled", Bytes: 10 * gib, Files: 3, HasModel: true})
	_, err = llmisvcs.Create(ctx, llmisvcObject("labelled", "hf://"+tinyRepo, map[string]string{ManagedByLabel: "backstage", PresetLabel: "tiny-alt"}), metav1.CreateOptions{})
	require.NoError(t, err)
	list()
	list()
	assert.Equal(t, 0, writes)
}

func TestCacheIndexToleratesAMissingPermission(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	forbidden := func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, DefaultCacheIndexConfigMap, errors.New("no"))
	}
	f.cs.PrependReactor("create", "configmaps", forbidden)
	f.cs.PrependReactor("update", "configmaps", forbidden)
	llmisvcs := f.dyn.Resource(llmisvcGVR).Namespace(testServingNS)
	f.setEntries(testCacheNode, cacheEntry{Dir: "clone", Bytes: 1, Files: 1, HasModel: true})
	_, err := llmisvcs.Create(ctx, llmisvcObject("clone", "hf://"+tinyRepo, nil), metav1.CreateOptions{})
	require.NoError(t, err)
	models, err := f.b.ListModels(ctx)
	require.NoError(t, err, "the inventory works without the index")
	require.Len(t, models, 1)
	assert.Equal(t, tinyRepo, models[0].Name, "the live LLMInferenceService names its directory")
	require.NoError(t, llmisvcs.Delete(ctx, "clone", metav1.DeleteOptions{}))
	models, err = f.b.ListModels(ctx)
	require.NoError(t, err)
	require.Len(t, models, 1)
	assert.Equal(t, "clone", models[0].Name, "nothing could be remembered")
	_, err = f.cs.CoreV1().ConfigMaps(testServingNS).Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

// giantswarm/model-manager#130: no cache, no index. With the serving layer's
// cache off — or its claim without a volume — the storage-initializer fills
// storage that goes with the pod: serve_model records nothing, stop_serving_model
// drops what an older release (or another cache) recorded for the model and
// leaves other directories' entries alone, and the ConfigMap goes with its
// last entry.
func TestCacheIndexNeedsACache(t *testing.T) {
	stale := func(repo, dir, binding string) string {
		return `{"model":"` + repo + `","dir":"` + dir + `","inferenceService":"` + dir + `"` + binding + `}`
	}
	run := func(t *testing.T, f *fixture) {
		ctx := context.Background()
		cms := f.cs.CoreV1().ConfigMaps(testServingNS)
		require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: tinyRepo}))
		_, err := cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "nothing recorded: no directory outlives the pod")
		require.NoError(t, f.b.Unload(ctx, tinyRepo))
		_, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err))

		// What an older release recorded for the model, and an entry of
		// another directory bound to some cache.
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: DefaultCacheIndexConfigMap, Namespace: testServingNS},
			Data:       map[string]string{"tiny": stale(tinyRepo, "tiny", ""), "other": stale(bigRepo, "other", `,"claim":"hf-cache","volume":"pv-old"`)},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		f.b.index.set(nil)
		require.NoError(t, f.b.Load(ctx, backend.LoadRequest{Name: tinyRepo}))
		cm, err := cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, stale(tinyRepo, "tiny", ""), cm.Data["tiny"], "not rewritten: there is no cache to bind it to")
		require.NoError(t, f.b.Unload(ctx, tinyRepo))
		cm, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotContains(t, cm.Data, "tiny", "the unloaded model's entry names a directory in no cache")
		assert.Contains(t, cm.Data, "other", "another directory's entry is not this unload's to judge")
		f.b.forgetDir(ctx, "other")
		_, err = cms.Get(ctx, DefaultCacheIndexConfigMap, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "the ConfigMap goes with its last entry")
	}

	t.Run("the serving layer has no cache", func(t *testing.T) {
		f := newFixture(t)
		f.setDiscoveryOpts(context.Background(), discoveryOpts{cacheDisabled: true})
		run(t, f)
	})

	t.Run("the claim has no volume", func(t *testing.T) {
		f := newFixture(t)
		ctx := context.Background()
		pvcs := f.cs.CoreV1().PersistentVolumeClaims(testServingNS)
		pvc, err := pvcs.Get(ctx, DefaultCacheClaim, metav1.GetOptions{})
		require.NoError(t, err)
		pvc.Spec.VolumeName = ""
		_, err = pvcs.Update(ctx, pvc, metav1.UpdateOptions{})
		require.NoError(t, err)
		run(t, f)
	})
}

func TestServeAnAlreadyServedPreset(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	res, err := f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Node: testGPUNode})
	require.NoError(t, err)
	assert.False(t, res.AlreadyServing, "the first serve creates the object")

	// Served already: success naming the node it serves on, nothing created.
	for _, node := range []string{"", testGPUNode} {
		res, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Node: node})
		require.NoError(t, err)
		assert.True(t, res.AlreadyServing, "node %q", node)
		assert.Equal(t, []string{testGPUNode}, res.ServingNodes, "the node the object is pinned to")
	}

	// Pinned to another node: a copy there (copies_test.go), judged like
	// any — never a success on a node that cannot host it.
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Node: "gpu2"})
	assert.ErrorIs(t, err, backend.ErrUnfit)
	assert.ErrorContains(t, err, `node "gpu2" not found`)

	// Unpinned, the node is its predictor pod's.
	require.NoError(t, f.b.Unload(ctx, tinyRepo))
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny"})
	require.NoError(t, err)
	res, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny"})
	require.NoError(t, err)
	assert.True(t, res.AlreadyServing)
	assert.Empty(t, res.ServingNodes, "no pod yet: the node is unknown")
	// A pinned node while the object waits for one: no success it cannot keep.
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Node: "gpu2"})
	assert.ErrorIs(t, err, backend.ErrConflict)
	assert.ErrorContains(t, err, "tiny already serves and has no node yet; to serve it on gpu2, stop it first")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "tiny-kserve-workload-1", Namespace: testServingNS, Labels: map[string]string{"app.kubernetes.io/part-of": "llminferenceservice", llmisvcPodLabel: "tiny"}},
		Spec:       corev1.PodSpec{NodeName: testGPUNode},
	}
	_, err = f.cs.CoreV1().Pods(testServingNS).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	res, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny"})
	require.NoError(t, err)
	assert.Equal(t, []string{testGPUNode}, res.ServingNodes)
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Node: "gpu2"})
	assert.ErrorIs(t, err, backend.ErrUnfit)

	// Stopping: neither "already serving" nor a new object.
	llmisvcs := f.dyn.Resource(llmisvcGVR).Namespace(testServingNS)
	obj, err := llmisvcs.Get(ctx, "tiny", metav1.GetOptions{})
	require.NoError(t, err)
	now := metav1.Now()
	obj.SetDeletionTimestamp(&now)
	_, err = llmisvcs.Update(ctx, obj, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny"})
	assert.ErrorIs(t, err, backend.ErrConflict)
	assert.ErrorContains(t, err, "tiny is stopping; serve it again once it is gone")
}

// The tracing switch: spec.tracing composed on request and off by default,
// read back on the served model, and never flipped behind an "already
// serving" answer — switching restarts the model, so the preset is stopped
// first.
func TestServeTracingSwitch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	schema := loadLLMISVCSchema(t)

	// Composed: an empty spec.tracing, which KServe completes from its
	// tracing preset; nothing of it without the switch.
	for _, tracing := range []bool{false, true} {
		res, err := f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Tracing: tracing, DryRun: true})
		require.NoError(t, err)
		require.Len(t, res.Manifests, 1)
		obj := res.Manifests[0]
		schema.assertValid(t, obj)
		spec, has, _ := unstructured.NestedMap(obj.Object, "spec", "tracing")
		assert.Equal(t, tracing, has, "tracing %v", tracing)
		assert.Empty(t, spec, "empty: the endpoint and sampler are the controller's preset's, never the caller's")
		assert.Equal(t, tracing, tracingOn(obj))
	}

	// Served with tracing: the loaded entry says so, serving it again with
	// the switch is the no-op, without it a conflict.
	res, err := f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Tracing: true})
	require.NoError(t, err)
	assert.False(t, res.AlreadyServing)
	loaded, err := f.b.ListLoaded(ctx)
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.True(t, loaded[0].Tracing, "the served model reports the switch")
	res, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Tracing: true})
	require.NoError(t, err)
	assert.True(t, res.AlreadyServing)
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny"})
	assert.ErrorIs(t, err, backend.ErrConflict)
	assert.ErrorContains(t, err, "tiny already serves with tracing on, not off; stop it first")

	// The other way round, from the default.
	require.NoError(t, f.b.Unload(ctx, tinyRepo))
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny"})
	require.NoError(t, err)
	loaded, err = f.b.ListLoaded(ctx)
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	assert.False(t, loaded[0].Tracing, "off by default")
	_, err = f.b.Serve(ctx, backend.LoadRequest{Preset: "tiny", Tracing: true})
	assert.ErrorIs(t, err, backend.ErrConflict)
	assert.ErrorContains(t, err, "tiny already serves with tracing off, not on; stop it first")
}
