// Package service orchestrates the backend drivers, the job manager and the
// agent wiring behind one backend-agnostic API that both the REST and the MCP
// surfaces expose. One process runs one or several serving backends at once:
// every object the service returns says which backend it belongs to, every
// request may name one, and an unqualified model reference is resolved to the
// one backend that holds it.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/wiring"
)

// ErrWiringDisabled is returned for wire operations when no Kubernetes access
// was configured.
var ErrWiringDisabled = fmt.Errorf("%w: agent wiring is disabled (no Kubernetes access)", backend.ErrUnsupported)

// Config tunes the service.
type Config struct {
	// AutoWire creates a ModelConfig when a pull completes or a model is
	// loaded, unless the request opts out.
	AutoWire bool
	// DefaultKeepAlive is passed to Load when the request has none.
	DefaultKeepAlive string
	// ReconcileInterval schedules gateway publication and, when authorized,
	// cache metadata and ModelConfig reconciliation (0 disables).
	ReconcileInterval time.Duration
	// CallerOnly keeps download adoption and ModelConfig writes on the caller's
	// credentials. The gateway reconciler uses its own scoped permissions.
	CallerOnly bool
	// Instance, Version and DocumentNamespace name this model-manager in
	// the no_backend answer: its --instance, its build and the namespace
	// it watches for backend documents (empty: runtime registration off).
	Instance          string
	Version           string
	DocumentNamespace string
}

// BackendResponse is one backend's identity plus effective capabilities.
type BackendResponse struct {
	backend.Info
	// Source says where the backend came from: static (--backends), person
	// or cluster-manager (a registered document).
	Source       string               `json:"source"`
	Capabilities backend.Capabilities `json:"capabilities"`
	// Wiring describes where ModelConfigs are created, when wiring is enabled.
	Wiring *WiringInfo `json:"wiring,omitempty"`
	// Backends names every configured backend in order, the first being the
	// default backend. Only on the descriptor GET /api/v1/backend answers, so
	// a client of that route learns that there is more to read.
	Backends []backend.Name `json:"backends,omitempty"`
}

// WiringInfo describes the agent-wiring target.
type WiringInfo struct {
	Namespace  string `json:"namespace"`
	APIVersion string `json:"apiVersion,omitempty"`
	// Instance is the model-manager.giantswarm.io/instance value this
	// model-manager creates ModelConfigs under, the only ones it deletes.
	Instance string `json:"instance,omitempty"`
	AutoWire bool   `json:"autoWire"`
}

// ModelView is a downloaded model enriched with loaded state and wiring.
type ModelView struct {
	backend.Model
	Loaded      bool                   `json:"loaded"`
	Running     *backend.LoadedModel   `json:"running,omitempty"`
	ModelConfig *wiring.ModelConfigRef `json:"modelConfig,omitempty"`
	// Fit is the verdict a load judged the model by (backend.Server); only
	// a load's answer carries it.
	Fit *backend.FitResult `json:"fit,omitempty"`
	// AlreadyServing says a load found the model served already and created
	// nothing; ServingNodes are the nodes it serves on (empty while unknown).
	// Only a load's answer carries them.
	AlreadyServing bool     `json:"alreadyServing,omitempty"`
	ServingNodes   []string `json:"servingNodes,omitempty"`
	// Wiring is what a load did about the ModelConfig on a serve-lifecycle
	// backend — created in the same call, before the model is ready; only a
	// load's answer carries it.
	Wiring *WiringResult `json:"wiring,omitempty"`
	// ReadinessJobReason reports why a created workload could not be tracked.
	ReadinessJobReason string `json:"readinessJobReason,omitempty"`
}

// LoadedView is a loaded / served model as the loaded list answers it: the
// backend's entry plus, on a serve-lifecycle backend, its kagent ModelConfig
// when one exists, or a wiring status when a managed model needs repair.
type LoadedView struct {
	backend.LoadedModel
	ModelConfig *wiring.ModelConfigRef `json:"modelConfig,omitempty"`
	Wiring      *WiringResult          `json:"wiring,omitempty"`
}

// WiringResult says what a call did about a served model's ModelConfig, so a
// wiring the caller did not ask for by name is never silent: Wired with the
// ModelConfig and the occasion as Reason, or not wired and why.
type WiringResult struct {
	Wired  bool   `json:"wired"`
	Reason string `json:"reason"`
	// ModelConfig is the ModelConfig the model is wired to — model-manager's
	// own, or the one someone else already pointed at the model.
	ModelConfig *wiring.ModelConfigRef `json:"modelConfig,omitempty"`
	Error       string                 `json:"error,omitempty"`
}

// The occasions a WiringResult names.
const (
	// WiredOnLoad: load created (or refreshed) the ModelConfig in the same
	// call, before the model is ready.
	WiredOnLoad = "wired on load"
	// ModelConfigMissing: the managed serving object has no ModelConfig.
	ModelConfigMissing = "model config missing"
	// AlreadyWired: a ModelConfig someone else created already points at the
	// served model; it is reported, never duplicated.
	AlreadyWired = "already wired"
	// WiringFailed: the ModelConfig could not be written; Error says why.
	WiringFailed = "wiring failed"
)

// PullOptions describe an import request.
type PullOptions struct {
	// Backend names the driver to pull on; empty is the default backend (a
	// pull names a model that does not exist yet, so nothing else can pick).
	Backend string
	Model   string
	// Wire nil means the AutoWire default.
	Wire *bool
	// Preset / Node are kserve concerns (cache directory and target node).
	Preset string
	Node   string
}

// LoadOptions describe a load / serve request.
type LoadOptions struct {
	// Backend names the driver; empty resolves the model across backends.
	Backend   string
	Model     string
	KeepAlive string
	Preset    string
	Node      string
	// Placement and Nodes place the model (kserve): split across the nodes
	// of a fast link, or copies (the default).
	Placement string
	Nodes     []string
	// Tracing switches the served model's trace export on (kserve); off by
	// default.
	Tracing bool
}

// Errors are the per-backend failures of an aggregate read, keyed by backend
// name: the items of the other backends were read.
type Errors map[backend.Name]string

// Service is the orchestration layer.
type Service struct {
	mu sync.RWMutex
	// backends holds the static backends in the operator's order, then the
	// registered ones sorted by name; byName indexes them; sources records
	// where each came from (static, person, cluster-manager).
	backends []backend.Backend
	byName   map[backend.Name]backend.Backend
	sources  map[backend.Name]string
	problems map[string]string // invalid backend documents by ConfigMap name
	static   int               // how many of backends are static

	jobs   *jobs.Manager
	wirer  wiring.Wirer
	commit *gitops.Committer // nil: commit mode not offered
	// catalog answers a kserve preset's declaration while no backend is
	// registered (FitCheck); nil without Kubernetes access.
	catalog backend.FitChecker
	wiring  *WiringInfo
	cfg     Config
	log     *slog.Logger
	// models serialises a load's serving-object creation and a delete's
	// weight removal on the same model.
	models modelLocks
}

// WithCatalog gives the service the preset catalog FitCheck answers from
// while no backend is registered.
func (s *Service) WithCatalog(c backend.FitChecker) *Service {
	s.catalog = c
	return s
}

// New builds a Service over the static backends, in the operator's order:
// the first is the default backend. The list may be empty — backends are
// then registered at runtime (RegisterDocument) and every backend-scoped call
// answers backend.ErrNoBackend (a backend.NoBackendError) until one is. wirer may be nil (wiring
// disabled).
func New(backends []backend.Backend, jm *jobs.Manager, wirer wiring.Wirer, info *WiringInfo, cfg Config, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	if info != nil {
		info.AutoWire = cfg.AutoWire
	}
	s := &Service{byName: make(map[backend.Name]backend.Backend, len(backends)), sources: map[backend.Name]string{}, problems: map[string]string{}, jobs: jm, wirer: wirer, wiring: info, cfg: cfg, log: log}
	for _, b := range backends {
		if _, dup := s.byName[b.Name()]; dup {
			panic(fmt.Sprintf("service.New: backend %s configured twice", b.Name()))
		}
		s.backends = append(s.backends, b)
		s.byName[b.Name()] = b
		s.sources[b.Name()] = backend.SourceStatic
	}
	s.static = len(s.backends)
	if jm != nil {
		jm.SetSharedAuthorizer(s.authorizeSharedJob)
	}
	return s
}

// ErrStaticBackend: a document names a kind --backends already configures.
var ErrStaticBackend = errors.New("configured statically by --backends; remove it from the chart values to register it at runtime")

// RegisterDocument adds the backend a document builds at runtime (source
// person or cluster-manager) and clears the document's report in the same
// step, so no reader sees the backend registered while its ConfigMap is still
// listed as invalid — the window in which list_serving_backends answered both for a
// document that had just been fixed (giantswarm/model-manager#101). A
// registered backend of the same name is replaced, a static one is refused
// with ErrStaticBackend; a refused registration leaves the report untouched,
// the caller records the refusal.
func (s *Service) RegisterDocument(b backend.Backend, source, configMap string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := b.Name()
	if s.sources[name] == backend.SourceStatic {
		return fmt.Errorf("%w: backend %s is %w", backend.ErrConflict, name, ErrStaticBackend)
	}
	s.byName[name] = b
	s.sources[name] = source
	s.rebuildLocked()
	delete(s.problems, configMap)
	return nil
}

// DeregisterDocument drops the backend a document registered and records the
// document's problem (with an empty problem, clears its report) in the same
// step, the mirror of RegisterDocument: no reader sees the backend still
// registered while its broken document is already listed as invalid
// (giantswarm/model-manager#101). list_serving_backends lists the reports as
// invalid. An empty, static or unknown name drops nothing; it reports whether
// a backend was dropped.
func (s *Service) DeregisterDocument(name backend.Name, configMap, problem string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if problem == "" {
		delete(s.problems, configMap)
	} else {
		s.problems[configMap] = problem
	}
	if src, ok := s.sources[name]; !ok || src == backend.SourceStatic {
		return false
	}
	delete(s.byName, name)
	delete(s.sources, name)
	s.rebuildLocked()
	return true
}

// rebuildLocked recomputes the ordered list: static first (operator order,
// kept in place), then the registered backends sorted by name.
func (s *Service) rebuildLocked() {
	static := s.backends[:s.static]
	registered := make([]backend.Backend, 0, len(s.byName)-s.static)
	for name, b := range s.byName {
		if s.sources[name] != backend.SourceStatic {
			registered = append(registered, b)
		}
	}
	sort.Slice(registered, func(i, j int) bool { return registered[i].Name() < registered[j].Name() })
	s.backends = append(static[:len(static):len(static)], registered...)
}

// InvalidDocument is a backend document that failed the read-time schema.
type InvalidDocument struct {
	ConfigMap string `json:"configMap"`
	Error     string `json:"error"`
}

// InvalidDocuments lists the documents that were reported, by ConfigMap name.
func (s *Service) InvalidDocuments() []InvalidDocument {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.invalidLocked()
}

func (s *Service) invalidLocked() []InvalidDocument {
	out := make([]InvalidDocument, 0, len(s.problems))
	for cm, p := range s.problems {
		out = append(out, InvalidDocument{ConfigMap: cm, Error: p})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ConfigMap < out[j].ConfigMap })
	return out
}

// all is a snapshot of the backends in order.
func (s *Service) all() []backend.Backend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.backends
}

// lookup returns the backend called name, if any.
func (s *Service) lookup(name backend.Name) (backend.Backend, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.byName[name]
	return b, ok
}

// Has reports whether a backend called name is configured, and its source.
func (s *Service) Has(name backend.Name) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src, ok := s.sources[name]
	return src, ok
}

// Source says where a backend came from: static, person or cluster-manager.
func (s *Service) Source(name backend.Name) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sources[name]
}

// Wiring describes where ModelConfigs are created, nil when agent wiring is
// disabled. The API version is the wirer's current one when it follows the
// served version (wiring.Kagent re-discovers it).
func (s *Service) Wiring() *WiringInfo {
	if s.wiring == nil {
		return nil
	}
	info := *s.wiring
	if v, ok := s.wirer.(interface{ APIVersion() string }); ok {
		info.APIVersion = v.APIVersion()
	}
	return &info
}

// Names lists the configured backends in order.
func (s *Service) Names() []backend.Name {
	all := s.all()
	names := make([]backend.Name, 0, len(all))
	for _, b := range all {
		names = append(names, b.Name())
	}
	return names
}

// Default is the first configured backend, nil when none is.
func (s *Service) Default() backend.Backend {
	all := s.all()
	if len(all) == 0 {
		return nil
	}
	return all[0]
}

// named returns the backend called name; "" is the default backend.
func (s *Service) named(name string) (backend.Backend, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		if b := s.Default(); b != nil {
			return b, nil
		}
		return nil, s.noBackend()
	}
	if b, ok := s.lookup(backend.Name(name)); ok {
		return b, nil
	}
	if len(s.all()) == 0 {
		return nil, s.noBackend()
	}
	return nil, fmt.Errorf("%w: unknown backend %q (configured: %s)", backend.ErrInvalid, name, joinNames(s.Names()))
}

// noBackend is backend.ErrNoBackend naming this instance and the fix.
func (s *Service) noBackend() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &backend.NoBackendError{Instance: s.cfg.Instance, Version: s.cfg.Version, Namespace: s.cfg.DocumentNamespace, Invalid: len(s.problems)}
}

// NoBackendReason is the no_backend answer's wording for a reader that found
// the backend list empty (get_info, list_serving_backends): this instance, the
// namespace it watches for backend documents and how to register one.
func (s *Service) NoBackendReason() string { return s.noBackend().Error() }

// targets are the backends a read addresses: the named one, or all of them.
func (s *Service) targets(name string) ([]backend.Backend, error) {
	if strings.TrimSpace(name) == "" {
		all := s.all()
		if len(all) == 0 {
			return nil, s.noBackend()
		}
		return all, nil
	}
	b, err := s.named(name)
	if err != nil {
		return nil, err
	}
	return []backend.Backend{b}, nil
}

// targetsWith narrows targets to the backends offering a capability; none
// left (or the named one lacking it) is ErrUnsupported for op.
func (s *Service) targetsWith(name string, has func(backend.Capabilities) bool, op string) ([]backend.Backend, error) {
	targets, err := s.targets(name)
	if err != nil {
		return nil, err
	}
	out := make([]backend.Backend, 0, len(targets))
	for _, b := range targets {
		if has(b.Capabilities()) {
			out = append(out, b)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s", backend.ErrUnsupported, op)
	}
	return out, nil
}

func joinNames(names []backend.Name) string {
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, string(n))
	}
	return strings.Join(parts, ", ")
}

// capabilities returns a backend's effective flags: the driver's plus Wire.
func (s *Service) capabilities(b backend.Backend) backend.Capabilities {
	caps := b.Capabilities()
	caps.Wire = s.wirer != nil
	caps.Commit = s.wirer != nil && s.commit != nil
	return caps
}

func (s *Service) describe(ctx context.Context, b backend.Backend, source string) BackendResponse {
	resp := BackendResponse{Info: b.Info(ctx), Source: source, Capabilities: s.capabilities(b)}
	resp.Endpoint = publicEndpoint(resp.Endpoint)
	resp.AgentEndpoint = publicEndpoint(resp.AgentEndpoint)
	if resp.Message != "" {
		resp.Message = "backend reported a warning"
		if !resp.Healthy {
			resp.Message = backend.ErrUnavailable.Error()
		}
	}
	// Load applies cfg.DefaultKeepAlive before the driver sees the request, so
	// that is the default a client should report — not the driver's fallback.
	if resp.Loading.KeepAliveDefault != "" && s.cfg.DefaultKeepAlive != "" {
		resp.Loading.KeepAliveDefault = s.cfg.DefaultKeepAlive
	}
	if s.wirer != nil {
		resp.Wiring = s.Wiring()
	}
	return resp
}

// Backends describes every configured backend, in order, and lists the
// documents reported invalid, both read under one lock: the answer is a state
// the service held, never a registration paired with a report made after it
// (giantswarm/model-manager#101). The backends are described after the lock
// is released, since describing one asks the backend itself.
func (s *Service) Backends(ctx context.Context) ([]BackendResponse, []InvalidDocument) {
	s.mu.RLock()
	all := s.backends
	sources := make([]string, len(all))
	for i, b := range all {
		sources[i] = s.sources[b.Name()]
	}
	invalid := s.invalidLocked()
	s.mu.RUnlock()
	out := make([]BackendResponse, 0, len(all))
	for i, b := range all {
		out = append(out, s.describe(ctx, b, sources[i]))
	}
	return out, invalid
}

// Backend describes one backend — the named one, else the default — and names
// every configured backend next to it.
func (s *Service) Backend(ctx context.Context, name string) (BackendResponse, error) {
	b, err := s.named(name)
	if err != nil {
		return BackendResponse{}, err
	}
	resp := s.describe(ctx, b, s.Source(b.Name()))
	resp.Backends = s.Names()
	return resp, nil
}

// Ready reports whether every backend answers.
func (s *Service) Ready(ctx context.Context) error {
	var problems []string
	for _, b := range s.all() {
		info := b.Info(ctx)
		if !info.Healthy {
			problems = append(problems, fmt.Sprintf("backend %s not healthy: %s", info.Backend, info.Message))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// serveLifecycle reports whether a backend's endpoints exist only while a
// model is loaded (wire on ready, unwire on unload, never wire after a pull).
func serveLifecycle(b backend.Backend) (backend.ServeLifecycle, bool) {
	sl, ok := b.(backend.ServeLifecycle)
	return sl, ok
}

// aggregateError is the failure of an aggregate read on every backend; it
// unwraps to the first failure so the API maps it as that backend would.
type aggregateError struct {
	first error
}

// ErrAllBackendsFailed identifies an aggregate failure without upstream details.
var ErrAllBackendsFailed = errors.New("every backend failed")

func (e *aggregateError) Error() string   { return ErrAllBackendsFailed.Error() }
func (e *aggregateError) Unwrap() []error { return []error{ErrAllBackendsFailed, e.first} }

// aggregate reads from every target and collects per-backend failures. A
// single target's failure is returned as is; all targets failing is an
// aggregateError; otherwise the items read plus the failures of the rest.
func aggregate[T any](targets []backend.Backend, fetch func(backend.Backend) ([]T, error)) ([]T, Errors, error) {
	out := []T{}
	errs := Errors{}
	var first error
	for _, b := range targets {
		items, err := fetch(b)
		if err != nil {
			if first == nil {
				first = err
			}
			errs[b.Name()] = err.Error()
			continue
		}
		out = append(out, items...)
	}
	if len(targets) > 0 && len(errs) == len(targets) {
		if len(targets) == 1 {
			return nil, nil, first
		}
		return nil, nil, &aggregateError{first: first}
	}
	if len(errs) == 0 {
		errs = nil
	}
	return out, errs, nil
}

// resolve finds the backend holding ref: the named one, or — unqualified —
// the only one that has it. Several holding it is ErrConflict (name the
// backend); none is ErrNotFound unless a backend failed to answer, which is
// then the error.
func (s *Service) resolve(ctx context.Context, name, ref string) (backend.Backend, *backend.Model, error) {
	return s.resolveModel(ctx, name, ref, backend.Backend.GetModel)
}

func (s *Service) resolveModel(ctx context.Context, name, ref string, lookup func(backend.Backend, context.Context, string) (*backend.Model, error)) (backend.Backend, *backend.Model, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, nil, fmt.Errorf("%w: model reference is required", backend.ErrInvalid)
	}
	if strings.TrimSpace(name) != "" || len(s.all()) == 1 {
		b, err := s.named(name)
		if err != nil {
			return nil, nil, err
		}
		m, err := lookup(b, ctx, ref)
		if err != nil {
			return nil, nil, err
		}
		return b, m, nil
	}
	type hit struct {
		b backend.Backend
		m *backend.Model
	}
	var hits []hit
	var failure error
	for _, b := range s.all() {
		m, err := lookup(b, ctx, ref)
		switch {
		case err == nil:
			hits = append(hits, hit{b, m})
		case errors.Is(err, backend.ErrNotFound):
		case errors.Is(err, backend.ErrInvalid):
			return nil, nil, err
		default:
			if failure == nil {
				failure = fmt.Errorf("%s: %w", b.Name(), err)
			}
		}
	}
	switch len(hits) {
	case 1:
		return hits[0].b, hits[0].m, nil
	case 0:
		if failure != nil {
			return nil, nil, failure
		}
		return nil, nil, fmt.Errorf("%w: %s is on none of the backends (%s)", backend.ErrNotFound, ref, joinNames(s.Names()))
	default:
		names := make([]backend.Name, 0, len(hits))
		for _, h := range hits {
			names = append(names, h.b.Name())
		}
		return nil, nil, fmt.Errorf("%w: %s exists on %s; name the backend", backend.ErrConflict, ref, joinNames(names))
	}
}

// ListModels returns the models of the named backend, or of every
// backend, enriched with loaded state and ModelConfig references. Enrichment
// failures are logged, not fatal; a backend that fails to list is reported in
// Errors while the others' models are returned.
func (s *Service) ListModels(ctx context.Context, name string) ([]ModelView, Errors, error) {
	targets, err := s.targets(name)
	if err != nil {
		return nil, nil, err
	}
	return aggregate(targets, func(b backend.Backend) ([]ModelView, error) {
		models, err := b.ListModels(ctx)
		if err != nil {
			return nil, err
		}
		loaded := s.loadedIndex(ctx, b)
		wired := s.wiredIndex(ctx, b)
		out := make([]ModelView, 0, len(models))
		for _, m := range models {
			out = append(out, s.view(b, m, loaded, wired))
		}
		return out, nil
	})
}

// GetModel returns one enriched model, resolved to its backend.
func (s *Service) GetModel(ctx context.Context, name, ref string) (*ModelView, error) {
	return s.getModel(ctx, name, ref, backend.Backend.GetModel)
}

// GetDownloadedModel resolves across backends that have the weights.
func (s *Service) GetDownloadedModel(ctx context.Context, name, ref string) (*ModelView, error) {
	return s.getModel(ctx, name, ref, func(b backend.Backend, ctx context.Context, ref string) (*backend.Model, error) {
		if lookup, ok := b.(interface {
			GetDownloadedModel(context.Context, string) (*backend.Model, error)
		}); ok {
			return lookup.GetDownloadedModel(ctx, ref)
		}
		model, err := b.GetModel(ctx, ref)
		if err == nil && model.Downloaded != nil && !*model.Downloaded {
			return nil, fmt.Errorf("%w: %s is not downloaded on %s", backend.ErrNotFound, ref, b.Name())
		}
		return model, err
	})
}

func (s *Service) getModel(ctx context.Context, name, ref string, lookup func(backend.Backend, context.Context, string) (*backend.Model, error)) (*ModelView, error) {
	b, m, err := s.resolveModel(ctx, name, ref, lookup)
	if err != nil {
		return nil, err
	}
	v := s.view(b, *m, s.loadedIndex(ctx, b), s.wiredIndex(ctx, b))
	return &v, nil
}

// ListLoaded returns the loaded/running models of the named backend, or of
// every backend that lists them, together with their ModelConfigs.
func (s *Service) ListLoaded(ctx context.Context, name string) ([]LoadedView, Errors, error) {
	targets, err := s.targetsWith(name, func(c backend.Capabilities) bool { return c.LoadedModels }, "listing loaded models")
	if err != nil {
		return nil, nil, err
	}
	return aggregate(targets, func(b backend.Backend) ([]LoadedView, error) {
		loaded, err := b.ListLoaded(ctx)
		if err != nil {
			return nil, err
		}
		return s.loadedViews(ctx, b, loaded), nil
	})
}

func (s *Service) loadedViews(ctx context.Context, b backend.Backend, loaded []backend.LoadedModel) []LoadedView {
	out := make([]LoadedView, 0, len(loaded))
	_, serves := serveLifecycle(b)
	joins := serves && s.wirer != nil
	var wired wiredView
	if joins {
		wired = s.wiredIndex(ctx, b)
	}
	for _, l := range loaded {
		l.Backend = b.Name()
		v := LoadedView{LoadedModel: l}
		if joins {
			if mc, ok := wired.lookup(l.Name, &l); ok {
				v.ModelConfig = &mc
			} else if s.cfg.AutoWire && l.ManagedBy == wiring.ManagedByValue && !terminating(l) {
				v.Wiring = &WiringResult{Reason: ModelConfigMissing}
			}
		}
		out = append(out, v)
	}
	return out
}

// terminating reports whether a served model's object is being deleted.
func terminating(l backend.LoadedModel) bool {
	return l.Phase == backend.PhaseTerminating || l.Status == "Terminating"
}

// Pull starts (or joins) an import job on the named backend, else the default
// backend.
func (s *Service) Pull(ctx context.Context, opts PullOptions) (jobs.Job, bool, error) {
	b, err := s.named(opts.Backend)
	if err != nil {
		return jobs.Job{}, false, err
	}
	if !b.Capabilities().Pull {
		return jobs.Job{}, false, fmt.Errorf("%w: pull on %s", backend.ErrUnsupported, b.Name())
	}
	ref := strings.TrimSpace(opts.Model)
	if ref == "" {
		return jobs.Job{}, false, fmt.Errorf("%w: model reference is required", backend.ErrInvalid)
	}
	_, servesOnLoad := serveLifecycle(b)
	doWire := s.cfg.AutoWire && s.wirer != nil && !servesOnLoad
	if opts.Wire != nil {
		doWire = *opts.Wire
	}
	if doWire && s.wirer == nil {
		return jobs.Job{}, false, ErrWiringDisabled
	}
	if doWire && servesOnLoad {
		return jobs.Job{}, false, fmt.Errorf("%w: models on %s are wired when loaded (served), not when pulled", backend.ErrInvalid, b.Name())
	}
	req := backend.PullRequest{Ref: ref, Preset: strings.TrimSpace(opts.Preset), Node: strings.TrimSpace(opts.Node)}
	job, created, err := s.startPull(ctx, b, req, doWire, false)
	if err != nil {
		return jobs.Job{}, false, err
	}
	if created {
		s.log.Info("pull started", "backend", b.Name(), "model", ref, "job", job.ID, "wire", doWire, "preset", req.Preset, "node", req.Node, userAttr(ctx))
	}
	return job, created, nil
}

func (s *Service) startPull(ctx context.Context, b backend.Backend, req backend.PullRequest, doWire, applicationOwned bool) (jobs.Job, bool, error) {
	return s.jobs.Start(jobs.StartRequest{Type: jobs.TypePull, Backend: b.Name(), Model: req.Ref, Wire: doWire, Node: req.Node, Preset: req.Preset, Context: ctx, Authorize: jobAuthorizer(b), ApplicationOwned: applicationOwned, Scope: b.JobScope(ctx)},
		func(jobCtx context.Context, report func(backend.Progress)) (any, error) {
			if err := b.Pull(jobCtx, req, report); err != nil {
				return nil, err
			}
			if !doWire {
				return nil, nil
			}
			mcRef, err := s.wireModel(jobCtx, b, req.Ref, backend.WireOptions{})
			if err != nil {
				return nil, fmt.Errorf("pulled %s but wiring failed: %w", req.Ref, err)
			}
			return mcRef, nil
		})
}

// Load loads/serves a model. With AutoWire the ModelConfig is ensured in the
// same call — on ServeLifecycle backends too, at the address the served
// model will answer on, before it is ready; there a `load` job then follows
// the model to readiness and refreshes the ModelConfig from the address the
// backend published.
func (s *Service) Load(ctx context.Context, opts LoadOptions) (*ModelView, error) {
	b, m, req, err := s.loadTarget(ctx, opts)
	if err != nil {
		return nil, err
	}
	autoWire := s.cfg.AutoWire && s.wirer != nil
	if _, serves := serveLifecycle(b); serves && autoWire {
		if err := s.jobs.CheckUser(ctx); err != nil {
			return nil, err
		}
	}
	keepAlive := req.KeepAlive
	res := &backend.LoadResult{}
	unlock, err := s.models.lock(ctx, b.Name(), m.Name)
	if err != nil {
		return nil, err
	}
	srv, isServer := b.(backend.Server)
	if isServer {
		served, err := srv.Serve(ctx, req)
		if err != nil {
			unlock()
			return nil, err
		}
		if served != nil {
			res = served
		}
	} else if err := b.Load(ctx, req); err != nil {
		unlock()
		return nil, err
	}
	unlock()
	if res.AlreadyServing {
		s.log.InfoContext(ctx, "model already serving", "backend", b.Name(), "model", m.Name, "preset", req.Preset, "nodes", strings.Join(res.ServingNodes, ","), userAttr(ctx))
		view := s.loadedView(ctx, b, m)
		view.Fit, view.AlreadyServing, view.ServingNodes = res.Fit, true, res.ServingNodes
		if autoWire {
			ref := servedRef(m.Name, req.Preset)
			if err := checkWiringEndpoint(ctx, b, ref); err != nil {
				view.Wiring = &WiringResult{Reason: WiringFailed, Error: backend.PublicErrorMessage(err)}
			} else {
				s.wireServingView(ctx, b, ref, view)
			}
		}
		return view, nil
	}
	fit := res.Fit
	if isServer {
		// A Server serves until stopped: keep-alive is an in-memory
		// backend's notion.
		s.log.Info("model loaded", "backend", b.Name(), "model", m.Name, "preset", req.Preset, "node", req.Node, userAttr(ctx))
	} else {
		s.log.Info("model loaded", "backend", b.Name(), "model", m.Name, "keepAlive", keepAlive, "preset", req.Preset, "node", req.Node, userAttr(ctx))
	}
	if sl, ok := serveLifecycle(b); ok {
		view := s.loadedView(ctx, b, m)
		view.Fit = fit
		ref := servedRef(m.Name, req.Preset)
		if autoWire {
			s.wireServingView(ctx, b, ref, view)
			if err := s.startLoadJob(ctx, b, sl, m.Name, ref, view.Running, req); err != nil {
				view.ReadinessJobReason = backend.PublicErrorMessage(err)
				s.log.WarnContext(ctx, "readiness job could not start", "backend", b.Name(), "model", m.Name, "reason", view.ReadinessJobReason)
			}
		}
		return view, nil
	}
	if s.cfg.AutoWire && s.wirer != nil {
		if _, err := s.wireModel(ctx, b, m.Name, backend.WireOptions{}); err != nil {
			s.log.Warn("auto-wire after load failed", "backend", b.Name(), "model", m.Name, "error", err)
		}
	}
	view := s.loadedView(ctx, b, m)
	view.Fit = fit
	return view, nil
}

func (s *Service) wireServingView(ctx context.Context, b backend.Backend, ref string, view *ModelView) {
	view.Wiring = s.wire(ctx, b, ref, WiredOnLoad)
	if view.Wiring.ModelConfig != nil {
		view.ModelConfig = view.Wiring.ModelConfig
	}
}

// loadTarget resolves a load: the backend, the model and the request the
// backend is asked with.
func (s *Service) loadTarget(ctx context.Context, opts LoadOptions) (backend.Backend, *backend.Model, backend.LoadRequest, error) {
	if strings.TrimSpace(opts.Backend) != "" {
		b, err := s.named(opts.Backend)
		if err != nil {
			return nil, nil, backend.LoadRequest{}, err
		}
		if !b.Capabilities().Load {
			return nil, nil, backend.LoadRequest{}, fmt.Errorf("%w: load on %s", backend.ErrUnsupported, b.Name())
		}
	}
	name := strings.TrimSpace(opts.Model)
	if name == "" && opts.Preset != "" {
		name = strings.TrimSpace(opts.Preset)
	}
	b, m, err := s.resolve(ctx, opts.Backend, name)
	if err != nil {
		return nil, nil, backend.LoadRequest{}, err
	}
	if !b.Capabilities().Load {
		return nil, nil, backend.LoadRequest{}, fmt.Errorf("%w: load on %s", backend.ErrUnsupported, b.Name())
	}
	keepAlive := opts.KeepAlive
	if keepAlive == "" {
		keepAlive = s.cfg.DefaultKeepAlive
	}
	req := backend.LoadRequest{Name: m.Name, KeepAlive: keepAlive, Preset: strings.TrimSpace(opts.Preset), Node: strings.TrimSpace(opts.Node), Placement: strings.TrimSpace(opts.Placement), Nodes: trimAll(opts.Nodes), Tracing: opts.Tracing}
	// Loaded at the context window agents will ask for, so their first turn
	// does not reload the model at another size.
	req.ContextLength = b.AgentEndpoint(m.Name).FitTo(*m).ContextLength
	if req.Preset == "" && m.Preset != "" {
		req.Preset = m.Preset
	}
	return b, m, req, nil
}

// wire wires model on b as the caller and says what it did: Wired with the
// ModelConfig and reason as the occasion — or
// AlreadyWired when a ModelConfig someone else created already points at
// the served model, which is reported and left alone — else WiringFailed
// with the error. Never silent: the answer carries the result, the log the
// failure.
func (s *Service) wire(ctx context.Context, b backend.Backend, model, reason string) *WiringResult {
	ref, err := s.wireModel(ctx, b, model, backend.WireOptions{})
	if err != nil {
		message := backend.PublicErrorMessage(err)
		s.log.WarnContext(ctx, "wiring failed", "backend", b.Name(), "model", model, "occasion", reason, "reason", message, userAttr(ctx))
		return &WiringResult{Reason: WiringFailed, Error: message}
	}
	if !ref.Managed {
		reason = AlreadyWired
	}
	return &WiringResult{Wired: true, Reason: reason, ModelConfig: ref}
}

// loadedView is what a load answers: the model as the backend lists it right
// after the load (running.status / running.reason of the serving object), or
// — when that read fails, the caller's deadline having run out after the
// object was created — the model as resolved. A load that succeeded never
// answers as a cancelled call (giantswarm/model-manager#104).
func (s *Service) loadedView(ctx context.Context, b backend.Backend, m *backend.Model) *ModelView {
	view, err := s.GetModel(ctx, string(b.Name()), m.Name)
	if err != nil {
		s.log.WarnContext(ctx, "reading serving state failed", "backend", b.Name(), "model", m.Name, "reason", backend.PublicErrorMessage(err), userAttr(ctx))
		model := *m
		model.Backend = b.Name()
		return &ModelView{Model: model}
	}
	return view
}

// startLoadJob follows a served model to readiness and then refreshes its
// ModelConfig from the address the backend published — the same ModelConfig
// the load wired, updated in place (Ensure is idempotent), never a second
// one. running is the serving object as the backend lists it right after
// the load, nil when it lists none. The job lives in this process: a
// restart drops it, and loses nothing but its progress entry. ref is what
// the wiring resolves the endpoint by (servedRef).
func (s *Service) startLoadJob(ctx context.Context, b backend.Backend, sl backend.ServeLifecycle, model, ref string, running *backend.LoadedModel, request backend.LoadRequest) error {
	parameters, _ := json.Marshal(request)
	start := jobs.StartRequest{Type: jobs.TypeLoad, Backend: b.Name(), Model: model, Wire: true, Context: ctx, Authorize: jobAuthorizer(b), Scope: b.JobScope(ctx), Parameters: string(parameters)}
	object := model
	if running != nil {
		start.Resource, start.Preset = running.Resource, running.Preset
		start.Object = running.Object
		if running.Kind != "" && running.Resource != "" {
			object = running.Kind + " " + running.Resource
		}
	}
	job, created, err := s.jobs.Start(start,
		func(jobCtx context.Context, report func(backend.Progress)) (any, error) {
			report(backend.Progress{Status: "waiting for " + object + " to become ready"})
			if err := sl.WaitReady(jobCtx, ref); err != nil {
				return nil, err
			}
			if err := jobCtx.Err(); err != nil {
				return nil, err // an unload ended the job after its last readiness read
			}
			report(backend.Progress{Status: "ready; refreshing the ModelConfig from the published address"})
			mc, err := s.wireModel(jobCtx, b, ref, backend.WireOptions{})
			if err != nil {
				return nil, fmt.Errorf("%s is ready but refreshing its ModelConfig failed: %w", model, err)
			}
			report(backend.Progress{Status: "wired"})
			return mc, nil
		})
	if err != nil {
		return err
	}
	if created {
		s.log.Info("load job started", "backend", b.Name(), "model", model, "job", job.ID, userAttr(ctx))
	}
	return nil
}

// UnloadView is what an unload answers: the backend the model was on, the
// reference as the caller gave it, — on a backend.Stopper (kserve) — what
// follows the deletion in the cache inventory, and the model's ModelConfig
// the unload left in place because this model-manager did not create it.
type UnloadView struct {
	Backend         backend.Name              `json:"backend"`
	Model           string                    `json:"model"`
	Loaded          bool                      `json:"loaded"`
	Inventory       *backend.InventoryRefresh `json:"inventory,omitempty"`
	ModelConfigLeft *wiring.NotOwnedError     `json:"modelConfigLeft,omitempty"`
}

// Unload evicts a model and reports the backend it was on. On ServeLifecycle
// backends the ModelConfig this model-manager created goes with the
// endpoint; any other is left and reported. A backend.Stopper named by
// the caller — or the only backend — is asked to stop by the reference
// directly: it finds the served object itself, so no inventory read stands
// between the call and the deletion, and the answer carries what follows
// (giantswarm/model-manager#119); every other backend is resolved first.
func (s *Service) Unload(ctx context.Context, name, ref string) (*UnloadView, error) {
	b, model, res, err := s.stop(ctx, name, ref)
	if err != nil {
		return nil, err
	}
	s.log.Info("model unloaded", "backend", b.Name(), "model", model, userAttr(ctx))
	view := &UnloadView{Backend: b.Name(), Model: strings.TrimSpace(ref)}
	if _, ok := serveLifecycle(b); ok && s.wirer != nil {
		if err := s.endLoadJob(ctx, b, model); err != nil {
			return nil, err
		}
		var left *wiring.NotOwnedError
		switch err := s.wirer.Remove(ctx, b.Name(), model, wiring.CreatedHere); {
		case errors.As(err, &left):
			view.ModelConfigLeft = left
			s.log.Info("ModelConfig left in place", "backend", b.Name(), "model", model, "modelConfig", left.Namespace+"/"+left.Name, "createdBy", left.CreatedBy, userAttr(ctx))
		case err != nil:
			s.log.Warn("unwire after unload failed", "backend", b.Name(), "model", model, "error", err)
		default:
			s.log.Info("model unwired", "backend", b.Name(), "model", model, userAttr(ctx))
		}
	}
	if res != nil {
		view.Inventory = &res.Inventory
	}
	return view, nil
}

// stop unloads ref and returns the backend, the model's name on it and, on
// a backend.Stopper, its answer. The Stopper is addressed by the reference as
// given when the caller named its backend or it is the only one; unqualified
// among several, the reference is resolved across backends as every other
// call does.
func (s *Service) stop(ctx context.Context, name, ref string) (backend.Backend, string, *backend.UnloadResult, error) {
	if strings.TrimSpace(name) != "" || len(s.all()) == 1 {
		b, err := s.named(name)
		if err != nil {
			return nil, "", nil, err
		}
		if st, ok := b.(backend.Stopper); ok {
			if err := unloadable(b); err != nil {
				return nil, "", nil, err
			}
			res, err := st.Stop(ctx, ref)
			if err != nil {
				return nil, "", nil, err
			}
			return b, res.Model, res, nil
		}
	}
	b, m, err := s.resolve(ctx, name, ref)
	if err != nil {
		return nil, "", nil, err
	}
	if err := unloadable(b); err != nil {
		return nil, "", nil, err
	}
	if err := b.Unload(ctx, m.Name); err != nil {
		return nil, "", nil, err
	}
	return b, m.Name, nil, nil
}

// unloadable is the error for a backend without the unload capability; nil
// for one with it.
func unloadable(b backend.Backend) error {
	if b.Capabilities().Unload {
		return nil
	}
	return fmt.Errorf("%w: unload on %s", backend.ErrUnsupported, b.Name())
}

// Delete removes a downloaded model and, when unwire, its ModelConfig, and
// reports the backend it was on. A ModelConfig it may not remove stops it
// before anything changes; the weights go before the ModelConfig, so a
// delete the backend refuses or fails leaves the model wired.
func (s *Service) Delete(ctx context.Context, name, ref string, unwire bool) (backend.Name, error) {
	unwire = unwire && s.wirer != nil
	b, m, err := s.resolve(ctx, name, ref)
	if errors.Is(err, backend.ErrNotFound) && unwire {
		return s.unwireDeleted(ctx, name, ref, err)
	}
	if err != nil {
		return "", err
	}
	if !b.Capabilities().Delete {
		return b.Name(), fmt.Errorf("%w: delete on %s", backend.ErrUnsupported, b.Name())
	}
	unlock, err := s.models.lock(ctx, b.Name(), m.Name)
	if err != nil {
		return b.Name(), err
	}
	defer unlock()
	if unwire {
		w, err := s.unwiring(ctx, b.Name(), m.Name)
		if err != nil {
			return b.Name(), fmt.Errorf("unwire %s: %w", m.Name, err)
		}
		if err := deleteRefusal(m.Name, w); err != nil {
			return b.Name(), err
		}
	}
	if err := b.Delete(ctx, m.Name); err != nil {
		return b.Name(), err
	}
	if unwire {
		if err := s.wirer.Remove(ctx, b.Name(), m.Name, wiring.CreatedHere); err != nil {
			return b.Name(), fmt.Errorf("%s was deleted but its ModelConfig was not: unwire %s: %w; repeat the delete to remove it", m.Name, m.Name, err)
		}
	}
	s.log.Info("model deleted", "backend", b.Name(), "model", m.Name, "unwired", unwire, userAttr(ctx))
	return b.Name(), nil
}

// unwireDeleted completes a delete whose weights are already gone: it
// removes the ModelConfig this instance created for ref, so repeating a
// delete that failed after removing the weights finishes it. With nothing
// wired either, the answer is notFound.
func (s *Service) unwireDeleted(ctx context.Context, name, ref string, notFound error) (backend.Name, error) {
	plan, err := s.planUnwireDeleted(ctx, name, ref, notFound)
	if err != nil {
		return "", err
	}
	if err := s.wirer.Remove(ctx, plan.Backend, plan.Model, wiring.CreatedHere); err != nil {
		return plan.Backend, fmt.Errorf("unwire %s: %w", plan.Model, err)
	}
	s.log.Info("model deleted", "backend", plan.Backend, "model", plan.Model, "unwired", true, "weightsAlreadyGone", true, userAttr(ctx))
	return plan.Backend, nil
}

// deleteRefusal is the refusal delete_downloaded_model answers, with nothing deleted,
// for the ModelConfig w would unwire: one Flux applies from git, or one this
// instance leaves in place. One Flux applies from a source that is not git
// (Owner.Source) is not removed with unwire_model mode commit either.
func deleteRefusal(model string, w *WirePlan) error {
	switch {
	case w == nil:
		return nil
	case w.GitOps != nil:
		way := "remove the ModelConfig with unwire_model mode commit, or repeat with deleteModelConfig=false to delete the weights alone (unwire=false on REST and legacy MCP)"
		if w.GitOps.Source != "" {
			way = "repeat with deleteModelConfig=false to delete the weights alone (unwire=false on REST and legacy MCP)"
		}
		return fmt.Errorf("unwire %s: %w: %s; nothing was deleted — %s", model, backend.ErrGitOpsOwned, gitops.Refusal("ModelConfig", w.Namespace, w.ModelConfig, w.GitOps), way)
	case w.Left != nil:
		return fmt.Errorf("unwire %s: %w; nothing was deleted — repeat with deleteModelConfig=false to delete the weights alone (unwire=false on REST and legacy MCP)", model, w.Left)
	}
	return nil
}

// checkDelete is the refusal b's Delete would answer for model; a backend
// that cannot tell up front answers nil.
func checkDelete(ctx context.Context, b backend.Backend, model string) error {
	dc, ok := b.(backend.DeleteChecker)
	if !ok {
		return nil
	}
	return dc.DeleteCheck(ctx, model)
}

// Wire creates the ModelConfig for an existing model.
func (s *Service) Wire(ctx context.Context, name, ref string, opts backend.WireOptions) (*wiring.ModelConfigRef, error) {
	if s.wirer == nil {
		return nil, ErrWiringDisabled
	}
	b, m, err := s.resolve(ctx, name, ref)
	if err != nil {
		return nil, err
	}
	reference := wireReference(m, ref)
	if err := checkWiringEndpoint(ctx, b, reference); err != nil {
		return nil, err
	}
	return s.wireModel(ctx, b, reference, opts)
}

func checkWiringEndpoint(ctx context.Context, b backend.Backend, reference string) error {
	if ready, ok := b.(interface {
		CheckWiringEndpoint(context.Context, string) error
	}); ok {
		return ready.CheckWiringEndpoint(ctx, reference)
	}
	return nil
}

func wireReference(model *backend.Model, ref string) string {
	if model.Preset != "" {
		return strings.TrimSpace(ref)
	}
	return model.Name
}

// ObjectRef names a Kubernetes object.
type ObjectRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// Unwired is what Unwire removed: the backend the ModelConfig belonged to
// (empty when nothing is wired or downloaded under the reference) and the
// ModelConfig it deleted, nil when there was none.
type Unwired struct {
	Backend     backend.Name
	ModelConfig *ObjectRef
}

// Unwire removes the ModelConfig for a model (which need not exist anymore,
// nor its backend) and reports the backend it belonged to and the
// ModelConfig it deleted. Unqualified, the managed ModelConfigs are consulted
// first — the model may be gone from its backend.
func (s *Service) Unwire(ctx context.Context, name, ref string) (*Unwired, error) {
	b, ref, err := s.unwireTarget(ctx, name, ref)
	if err != nil {
		return nil, err
	}
	out := &Unwired{Backend: b}
	if b == "" {
		return out, nil
	}
	mc, err := s.wirer.Lookup(ctx, b, ref)
	if err != nil {
		return nil, err
	}
	if err := s.wirer.Remove(ctx, b, ref, wiring.Unclaimed); err != nil {
		return nil, err
	}
	if mc != nil {
		out.ModelConfig = &ObjectRef{Name: mc.Name, Namespace: mc.Namespace}
		s.log.Info("model unwired", "backend", b, "model", ref, "modelConfig", mc.Namespace+"/"+mc.Name, userAttr(ctx))
	}
	return out, nil
}

// unwireTarget is the backend and canonical reference an unwire of ref
// addresses; an empty backend without error when nothing is wired or
// downloaded under ref, which counts as unwired. The backend is the one the
// ModelConfig's label names, registered or not: a ModelConfig model-manager
// created outlives the backend it was wired for (kserve's, once the last GPU
// pool is gone), and is removed under that name.
func (s *Service) unwireTarget(ctx context.Context, name, ref string) (backend.Name, string, error) {
	if s.wirer == nil {
		return "", "", ErrWiringDisabled
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", fmt.Errorf("%w: model name is required", backend.ErrInvalid)
	}
	owners, err := s.wiredBackends(ctx, ref)
	if err != nil {
		return "", "", err
	}
	var target backend.Name
	var b backend.Backend
	switch name = strings.TrimSpace(name); {
	case name != "":
		target = backend.Name(name)
		if b, err = s.named(name); err != nil && !slices.Contains(owners, target) {
			return "", "", err
		}
	case len(owners) == 1:
		target = owners[0]
		b, _ = s.lookup(target)
	case len(owners) > 1:
		return "", "", fmt.Errorf("%w: %s is wired on %s; name the backend", backend.ErrConflict, ref, joinNames(owners))
	default:
		// Nothing wired: the downloaded model names its backend, and absent
		// counts as unwired.
		resolved, _, err := s.resolve(ctx, "", ref)
		switch {
		case err == nil:
			b, target = resolved, resolved.Name()
		case errors.Is(err, backend.ErrNotFound):
			return "", "", nil
		default:
			return "", "", err
		}
	}
	if b != nil {
		if m, err := b.GetModel(ctx, ref); err == nil {
			ref = m.Name
		}
	}
	return target, ref, nil
}

// wiredBackends lists the backends holding a managed ModelConfig for ref —
// as their labels name them, registered or not; a label-less ModelConfig
// counts for the default backend.
func (s *Service) wiredBackends(ctx context.Context, ref string) ([]backend.Name, error) {
	refs, err := s.wirer.List(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[backend.Name]bool{}
	var out []backend.Name
	for _, r := range refs {
		if r.Model != ref {
			continue
		}
		owner := r.Backend
		if owner == "" {
			if d := s.Default(); d != nil {
				owner = d.Name()
			}
		}
		if !seen[owner] {
			seen[owner] = true
			out = append(out, owner)
		}
	}
	return out, nil
}

// Presets lists the serving presets of the named backend, or of every backend
// offering them (capability presets).
func (s *Service) Presets(ctx context.Context, name string) ([]backend.Preset, Errors, error) {
	targets, err := s.targetsWith(name, func(c backend.Capabilities) bool { return c.Presets }, "presets")
	if err != nil {
		return nil, nil, err
	}
	return aggregate(targets, func(b backend.Backend) ([]backend.Preset, error) {
		pl, ok := b.(backend.PresetLister)
		if !ok {
			return nil, fmt.Errorf("%w: presets on %s", backend.ErrUnsupported, b.Name())
		}
		presets, err := pl.ListPresets(ctx)
		if err != nil {
			return nil, err
		}
		presets = slices.Clone(presets)
		for i := range presets {
			presets[i].Backend = b.Name()
			presets[i].Target = backend.TargetOf(b)
		}
		return presets, nil
	})
}

// Search proxies the model hub of the named backend, or of every backend
// offering one (capability search).
func (s *Service) Search(ctx context.Context, name, query string, limit int) ([]backend.SearchResult, Errors, error) {
	targets, err := s.targetsWith(name, func(c backend.Capabilities) bool { return c.Search }, "search")
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(query) == "" {
		return nil, nil, fmt.Errorf("%w: query is required", backend.ErrInvalid)
	}
	return aggregate(targets, func(b backend.Backend) ([]backend.SearchResult, error) {
		sr, ok := b.(backend.Searcher)
		if !ok {
			return nil, fmt.Errorf("%w: search on %s", backend.ErrUnsupported, b.Name())
		}
		hits, err := sr.Search(ctx, query, limit)
		if err != nil {
			return nil, err
		}
		if hits == nil {
			hits = []backend.SearchResult{}
		}
		return hits, nil
	})
}

// FitCheck sizes a model against node budgets (capability fitCheck) on the
// named backend, else on the one backend that offers fit checks. With no
// backend registered, a kserve preset is answered from the catalog
// (catalogFit) instead of no_backend alone.
func (s *Service) FitCheck(ctx context.Context, name string, req backend.FitRequest) (*backend.FitResult, error) {
	if strings.TrimSpace(req.Model) == "" && strings.TrimSpace(req.Preset) == "" {
		return nil, fmt.Errorf("%w: model or preset is required", backend.ErrInvalid)
	}
	targets, err := s.targetsWith(name, func(c backend.Capabilities) bool { return c.FitCheck }, "fit check")
	if err != nil {
		if errors.Is(err, backend.ErrNoBackend) && s.catalog != nil && catalogBackend(name) {
			return s.catalogFit(ctx, req, err)
		}
		return nil, err
	}
	if len(targets) > 1 {
		return nil, fmt.Errorf("%w: several backends offer fit checks (%s); name the backend", backend.ErrConflict, joinNames(namesOf(targets)))
	}
	b := targets[0]
	fc, ok := b.(backend.FitChecker)
	if !ok {
		return nil, fmt.Errorf("%w: fit check on %s", backend.ErrUnsupported, b.Name())
	}
	res, err := fc.FitCheck(ctx, req)
	if err != nil {
		return nil, err
	}
	res.Backend = b.Name()
	return res, nil
}

// catalogBackend reports whether a fit check naming backend name may be
// answered from the kserve preset catalog: no name, or a kserve backend.
func catalogBackend(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || backend.Name(name).Kind() == backend.NameKServe
}

// catalogFit answers a fit check from the preset catalog while no backend is
// registered: the preset's declaration with verdict unverified, the reason
// opening with the no_backend answer (noBackend) a person registers a
// backend from — so what the preset needs is learned before a GPU pool
// exists (giantswarm/model-manager#274). What the catalog cannot answer — no
// preset published, a model no preset serves, a catalog it could not read —
// is the no_backend answer, naming why.
func (s *Service) catalogFit(ctx context.Context, req backend.FitRequest, noBackend error) (*backend.FitResult, error) {
	res, err := s.catalog.FitCheck(ctx, req)
	switch {
	case errors.Is(err, backend.ErrNoBackend):
		return nil, fmt.Errorf("%w; %s", noBackend, strings.TrimPrefix(err.Error(), backend.ErrNoBackend.Error()+": "))
	case errors.Is(err, backend.ErrNotFound), errors.Is(err, backend.ErrInvalid):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w; the preset catalog could not be read: %v", noBackend, err)
	}
	res.Fits = false
	res.Verdict = backend.VerdictUnverified
	res.Reason = "no_backend: " + noBackend.Error() + " — " + res.Reason
	return res, nil
}

// Nodes lists node budgets and caches (capability nodeInventory) of the named
// backend, or of every backend reporting nodes.
func (s *Service) Nodes(ctx context.Context, name string) ([]backend.NodeInfo, Errors, error) {
	targets, err := s.targetsWith(name, func(c backend.Capabilities) bool { return c.NodeInventory }, "node inventory")
	if err != nil {
		return nil, nil, err
	}
	return aggregate(targets, func(b backend.Backend) ([]backend.NodeInfo, error) {
		nl, ok := b.(backend.NodeLister)
		if !ok {
			return nil, fmt.Errorf("%w: node inventory on %s", backend.ErrUnsupported, b.Name())
		}
		nodes, err := nl.ListNodes(ctx)
		if err != nil {
			return nil, err
		}
		for i := range nodes {
			nodes[i].Backend = b.Name()
			nodes[i].Target = backend.TargetOf(b)
		}
		return nodes, nil
	})
}

func namesOf(bs []backend.Backend) []backend.Name {
	out := make([]backend.Name, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.Name())
	}
	return out
}

// Jobs lists jobs, newest first, of the named backend or of all.
func (s *Service) Jobs(ctx context.Context, name string) ([]jobs.Job, error) {
	var selected backend.Name
	if strings.TrimSpace(name) != "" {
		driver, err := s.named(name)
		if err != nil {
			return nil, err
		}
		selected = driver.Name()
	}
	return s.jobs.ListFor(ctx, selected)
}

// Job returns one job.
func (s *Service) Job(ctx context.Context, id string) (jobs.Job, error) {
	return s.jobs.GetFor(ctx, id)
}

// CancelJob cancels a running job.
func (s *Service) CancelJob(ctx context.Context, id string) (jobs.Job, error) {
	return s.jobs.CancelFor(ctx, id)
}

// StopDownload stops a running shared download on the named backend, else
// the default backend, for every task observing it.
func (s *Service) StopDownload(ctx context.Context, name string, req backend.StopDownloadRequest) (backend.Name, *backend.StoppedDownload, error) {
	b, err := s.named(name)
	if err != nil {
		return "", nil, err
	}
	stopper, ok := b.(backend.DownloadStopper)
	if !ok {
		return b.Name(), nil, fmt.Errorf("%w: stop_model_download on %s: its downloads are no shared cluster objects", backend.ErrUnsupported, b.Name())
	}
	req.Ref, req.Preset, req.Node, req.UID = strings.TrimSpace(req.Ref), strings.TrimSpace(req.Preset), strings.TrimSpace(req.Node), strings.TrimSpace(req.UID)
	stopped, err := stopper.StopDownload(ctx, req)
	if err != nil {
		return b.Name(), nil, err
	}
	return b.Name(), stopped, nil
}

// Run performs the background duties until ctx ends: adopting pulls that
// survived a restart (PullAdopter backends); on ServeLifecycle backends,
// wiring served models that became ready without a load job watching them
// (model-manager restarted, or the LLMInferenceService was created by someone
// else with the preset label); on the others, bringing the context window and
// think of the ModelConfigs model-manager owns to the configured ones
// (refreshModelConfigs).
func (s *Service) Run(ctx context.Context) {
	if s.cfg.CallerOnly {
		s.log.InfoContext(ctx, "caller-only mode: retry serve_model or use wire_model to repair missing ModelConfigs")
	} else {
		for _, b := range s.all() {
			s.adoptPulls(ctx, b)
		}
	}
	if s.cfg.ReconcileInterval <= 0 {
		return
	}
	ticker := time.NewTicker(s.cfg.ReconcileInterval)
	defer ticker.Stop()
	for {
		// Recomputed every tick: a backend registered at runtime joins.
		for _, b := range s.all() {
			rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			var err error
			if s.cfg.CallerOnly {
				if reconciler, ok := b.(interface{ ReconcileGatewayModels(context.Context) error }); ok {
					err = reconciler.ReconcileGatewayModels(rctx)
				}
			} else if reconciler, ok := b.(interface{ ReconcileServing(context.Context) error }); ok {
				err = reconciler.ReconcileServing(rctx)
			}
			if err != nil {
				s.log.WarnContext(rctx, "serving reconciliation failed", "backend", b.Name(), "reason", backend.PublicErrorMessage(err))
			}
			cancel()
			if s.cfg.CallerOnly || s.wirer == nil || !s.cfg.AutoWire {
				continue
			}
			if _, ok := serveLifecycle(b); ok {
				s.reconcileWiring(ctx, b)
			} else {
				s.refreshModelConfigs(ctx, b)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) adoptPulls(ctx context.Context, b backend.Backend) {
	pa, ok := b.(backend.PullAdopter)
	if !ok {
		return
	}
	pulls, err := pa.RunningPulls(ctx)
	if err != nil {
		s.log.Warn("listing running pulls for adoption failed", "backend", b.Name(), "error", err)
		return
	}
	for _, req := range pulls {
		job, created, err := s.startPull(ctx, b, req, false, true)
		if err != nil {
			s.log.Warn("adopting running pull failed", "backend", b.Name(), "model", req.Ref, "error", err)
			return
		}
		if created {
			s.log.Info("adopted running pull", "backend", b.Name(), "model", req.Ref, "job", job.ID)
		}
	}
}

// reconcileWiring ensures a ModelConfig for every ready served model of b that
// has none. It never touches ModelConfigs of models that are not served:
// unload removes those explicitly.
func (s *Service) reconcileWiring(ctx context.Context, b backend.Backend) {
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	loaded, err := b.ListLoaded(rctx)
	if err != nil {
		s.log.Warn("reconcile: listing served models failed", "backend", b.Name(), "error", err)
		return
	}
	wired := s.wiredIndex(rctx, b)
	for _, l := range loaded {
		if l.Status != "Ready" || l.PublicNameReason != "" {
			continue
		}
		if _, ok := wired.lookup(l.Name, &l); ok {
			continue // model-manager's own, or someone else's (the portal)
		}
		if s.hasActiveJob(rctx, jobs.TypeLoad, b, l.Name) {
			continue
		}
		if _, err := s.wireModel(rctx, b, servedRef(l.Name, l.Preset), backend.WireOptions{}); err != nil {
			s.log.Warn("reconcile: wiring served model failed", "backend", b.Name(), "model", l.Name, "error", err)
		}
	}
}

// refreshModelConfigs re-wires every ModelConfig model-manager owns on b
// whose agent settings — the context window and think — are not the ones a
// wiring writes now: one written before a setting existed, under another
// value, or edited by hand. So a changed ollama.contextLength or ollama.think
// reaches the agents of models wired long ago, which on Ollama are loaded by
// the agents' own requests and never by a load that would re-wire them. The
// re-wire is the one a load does: the backend's own endpoint, fitted to the
// model. The comparison is against what the served ModelConfig schema can
// carry (Wirer.Writable), so a field the apiserver prunes never re-wires on
// every pass. Up-to-date ModelConfigs are not touched; one whose model is gone
// from b is left to unwire.
func (s *Service) refreshModelConfigs(ctx context.Context, b backend.Backend) {
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	refs, err := s.wirer.List(rctx)
	if err != nil {
		s.log.Warn("refresh: listing ModelConfigs failed", "backend", b.Name(), "error", err)
		return
	}
	for _, r := range refs {
		if r.Backend != "" && r.Backend != b.Name() {
			continue
		}
		if r.GitOps != nil {
			continue // its file in git is what it carries; Flux would revert a re-wire
		}
		if s.wiring != nil && r.CreatedBy != "" && r.CreatedBy != s.wiring.Instance {
			continue // another model-manager's: it refreshes its own
		}
		if ep := b.AgentEndpoint(r.Model); ep.ContextLength == 0 && ep.Think == nil && r.ContextLength == 0 && r.Think == nil {
			continue // nothing to write, nothing written
		}
		m, err := b.GetModel(rctx, r.Model)
		if err != nil {
			continue
		}
		want, err := s.wirer.Writable(rctx, b.AgentEndpoint(m.Name).FitTo(*m))
		if err != nil {
			s.log.Warn("refresh: reading what a ModelConfig carries failed", "backend", b.Name(), "error", err)
			return
		}
		if r.Carries(want) {
			continue
		}
		if _, err := s.wireModel(rctx, b, m.Name, backend.WireOptions{}); err != nil {
			s.log.Warn("refresh: re-wiring for the agent settings failed", "backend", b.Name(), "model", m.Name, "modelConfig", r.Namespace+"/"+r.Name, "error", err)
			continue
		}
		s.log.Info("ModelConfig agent settings refreshed", "backend", b.Name(), "model", m.Name, "modelConfig", r.Namespace+"/"+r.Name,
			"contextLength", fmt.Sprintf("%d → %d", r.ContextLength, want.ContextLength), "think", thinkString(r.Think)+" → "+thinkString(want.Think))
	}
}

// thinkString renders a think setting for the log: true, false or unset.
func thinkString(think *bool) string {
	if think == nil {
		return "unset"
	}
	return strconv.FormatBool(*think)
}

// endLoadJob cancels the load job following model on b, if one runs, and
// waits for it to end: a readiness poll that read the object before the
// unload deleted it would otherwise re-wire the ModelConfig the unload is
// about to remove.
func (s *Service) endLoadJob(ctx context.Context, b backend.Backend, model string) error {
	scope := b.JobScope(ctx)
	active, err := s.jobs.CoordinationJobs(ctx)
	if err != nil {
		return err
	}
	for _, job := range active {
		if job.Type != jobs.TypeLoad || job.Backend != b.Name() || job.Scope != scope || job.Model != model || job.Done() {
			continue
		}
		if _, err := s.jobs.CancelContext(ctx, job.ID); err != nil {
			if errors.Is(err, jobs.ErrNotFound) {
				continue
			}
			return err
		}
		if _, err := s.jobs.Await(ctx, job.ID); err != nil && !errors.Is(err, jobs.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Service) hasActiveJob(ctx context.Context, t jobs.Type, b backend.Backend, model string) bool {
	scope := b.JobScope(ctx)
	active, err := s.jobs.CoordinationJobs(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "cannot check for active serving jobs", "error", err)
		return true
	}
	for _, j := range active {
		if j.Type == t && j.Backend == b.Name() && j.Scope == scope && j.Model == model && !j.Done() {
			return true
		}
	}
	return false
}

// servedRef is the reference a wiring of a served model resolves its
// endpoint by: the preset it is served from — the serving object's name, one
// of possibly several serving the model — or the model without one.
func servedRef(model, preset string) string {
	if preset != "" {
		return preset
	}
	return model
}

// wireModel wires model on b: the backend's endpoint with the caller's
// WireOptions laid over it (the API-key shape), refused before anything is
// written when the shape is not one the ModelConfig can carry.
func (s *Service) wireModel(ctx context.Context, b backend.Backend, model string, opts backend.WireOptions) (*wiring.ModelConfigRef, error) {
	model, ep, existing, err := s.endpointFor(ctx, b, model, opts)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		s.log.Info("model already wired by another owner", "backend", b.Name(), "model", model, "modelConfig", existing.Namespace+"/"+existing.Name)
		return existing, nil
	}
	ref, err := s.wirer.Ensure(ctx, model, ep)
	if err != nil {
		return nil, err
	}
	s.log.Info("model wired", "backend", b.Name(), "model", model, "modelConfig", ref.Namespace+"/"+ref.Name)
	return ref, nil
}

// endpointFor is what a wiring of model on b writes: the canonical model
// name, the endpoint the ModelConfig carries, or — on a serve-lifecycle
// backend — the ModelConfig someone else created for the served model, which
// counts as the wiring and is never duplicated or touched.
func (s *Service) endpointFor(ctx context.Context, b backend.Backend, model string, opts backend.WireOptions) (string, backend.AgentEndpoint, *wiring.ModelConfigRef, error) {
	// Resolve the canonical name so "smollm2:135m" and "smollm2:135m" pulled
	// as "smollm2" end up in one ModelConfig, and the model the endpoint is
	// fitted to: its own context length caps the window the ModelConfig asks
	// for, and think is written only for a model with the thinking
	// capability.
	// A model served from a preset keeps the caller's reference for the
	// endpoint: several presets may serve one model, and only the preset —
	// the serving object's name — says which object's route to wire.
	var fit backend.Model
	ref := model
	if m, err := b.GetModel(ctx, model); err == nil {
		model, fit = m.Name, *m
		if m.Preset == "" {
			ref = m.Name
		}
	}
	ep := opts.Apply(b.AgentEndpoint(ref)).FitTo(fit)
	ep.Backend = b.Name()
	if err := ep.Validate(); err != nil {
		return "", ep, nil, err
	}
	if _, ok := serveLifecycle(b); ok {
		if existing := s.foreignForEndpoint(ctx, ep); existing != nil {
			return model, ep, existing, nil
		}
	}
	return model, ep, nil, nil
}

// foreignForEndpoint finds a ModelConfig not created by model-manager that
// already points at the endpoint (same host, same served model name).
func (s *Service) foreignForEndpoint(ctx context.Context, ep backend.AgentEndpoint) *wiring.ModelConfigRef {
	all, err := s.wirer.ListAll(ctx)
	if err != nil {
		s.log.Warn("listing ModelConfigs for dedupe failed", "error", err)
		return nil
	}
	target := ep.BaseURL
	if target == "" {
		target = ep.Host
	}
	for i := range all {
		r := all[i]
		if !r.Managed && sameEndpoint(r.Endpoint, target) && r.ProviderModel == ep.Model {
			return &r
		}
	}
	return nil
}

// sameEndpoint compares two provider endpoints by host name (scheme, port
// and path such as /v1 do not matter: one predictor Service, one model).
func sameEndpoint(a, b string) bool {
	return endpointHost(a) != "" && endpointHost(a) == endpointHost(b)
}

func endpointHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return strings.ToLower(raw)
	}
	return strings.ToLower(u.Hostname())
}

// endpointKey indexes ModelConfigs by served endpoint and provider model.
func endpointKey(endpoint, providerModel string) string {
	return endpointHost(endpoint) + "|" + providerModel
}

func (s *Service) loadedIndex(ctx context.Context, b backend.Backend) map[string]backend.LoadedModel {
	idx := map[string]backend.LoadedModel{}
	if !b.Capabilities().LoadedModels {
		return idx
	}
	loaded, err := b.ListLoaded(ctx)
	if err != nil {
		s.log.Warn("listing loaded models failed", "backend", b.Name(), "error", err)
		return idx
	}
	for _, l := range loaded {
		l.Backend = b.Name()
		idx[l.Name] = l
		if l.Resource != "" {
			idx[l.Resource] = l
		}
	}
	return idx
}

// wiredView is what the model views join against: model-manager's own
// ModelConfigs of one backend by model reference and, on serve-lifecycle
// backends, every ModelConfig by served endpoint so a portal-wired model
// shows its config.
type wiredView struct {
	byModel    map[string]wiring.ModelConfigRef
	byEndpoint map[string]wiring.ModelConfigRef
}

// lookup finds a model's ModelConfig: model-manager's own by model reference,
// else — for a served model l — anyone's by served endpoint and the name the
// provider serves the model under (the object's `spec.model.name` for a
// InferenceService, the model id for an LLMInferenceService: both are tried).
func (w wiredView) lookup(model string, l *backend.LoadedModel) (wiring.ModelConfigRef, bool) {
	if mc, ok := w.byModel[model]; ok {
		return mc, true
	}
	if l == nil || w.byEndpoint == nil {
		return wiring.ModelConfigRef{}, false
	}
	for _, servedAs := range []string{l.Resource, l.Name} {
		if mc, ok := w.byEndpoint[endpointKey(l.Endpoint, servedAs)]; ok {
			return mc, true
		}
	}
	return wiring.ModelConfigRef{}, false
}

func (s *Service) wiredIndex(ctx context.Context, b backend.Backend) wiredView {
	out := wiredView{}
	if s.wirer == nil {
		return out
	}
	refs, err := s.wirer.List(ctx)
	if err != nil {
		s.log.Warn("listing ModelConfigs failed", "error", err)
		return out
	}
	out.byModel = make(map[string]wiring.ModelConfigRef, len(refs))
	for _, r := range refs {
		// A ModelConfig without the backend label (written before the label
		// existed) counts for every backend.
		if r.Backend != "" && r.Backend != b.Name() {
			continue
		}
		out.byModel[r.Model] = r
	}
	if _, ok := serveLifecycle(b); !ok {
		return out
	}
	all, err := s.wirer.ListAll(ctx)
	if err != nil {
		s.log.Warn("listing all ModelConfigs failed", "error", err)
		return out
	}
	out.byEndpoint = map[string]wiring.ModelConfigRef{}
	for _, r := range all {
		if r.Endpoint != "" && r.ProviderModel != "" {
			out.byEndpoint[endpointKey(r.Endpoint, r.ProviderModel)] = r
		}
	}
	return out
}

func (s *Service) view(b backend.Backend, m backend.Model, loaded map[string]backend.LoadedModel, wired wiredView) ModelView {
	m.Backend = b.Name()
	m.Target = backend.TargetOf(b)
	v := ModelView{Model: m}
	l, ok := loaded[m.Name]
	if !ok && m.Path != "" {
		l, ok = loaded[m.Path]
	}
	if ok {
		v.Loaded = true
		lc := l
		lc.Backend = b.Name()
		v.Running = &lc
	}
	if mc, ok := wired.lookup(m.Name, v.Running); ok {
		v.ModelConfig = &mc
	}
	return v
}

// IsNotFound reports whether err is a not-found from the backend or jobs.
func IsNotFound(err error) bool {
	return errors.Is(err, backend.ErrNotFound) || errors.Is(err, jobs.ErrNotFound)
}

// UnwireBackend removes every ModelConfig of backend name this
// model-manager created — what remove_serving_backend does before the document goes;
// one it did not create is left. Nothing wired, or wiring disabled, is not an
// error; the removed model references are returned.
func (s *Service) UnwireBackend(ctx context.Context, name backend.Name) ([]string, error) {
	if s.wirer == nil {
		return nil, nil
	}
	refs, err := s.wirer.List(ctx)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, r := range refs {
		if r.Backend != name {
			continue
		}
		var left *wiring.NotOwnedError
		if err := s.wirer.Remove(ctx, name, r.Model, wiring.CreatedHere); errors.As(err, &left) {
			s.log.Info("ModelConfig left in place with its backend", "backend", name, "model", r.Model, "modelConfig", left.Namespace+"/"+left.Name, "createdBy", left.CreatedBy, userAttr(ctx))
			continue
		} else if err != nil {
			return removed, fmt.Errorf("unwire %s on %s: %w", r.Model, name, err)
		}
		removed = append(removed, r.Model)
		s.log.Info("model unwired with its backend", "backend", name, "model", r.Model, userAttr(ctx))
	}
	return removed, nil
}

// BackendRemoval is what removing a backend does to its ModelConfigs: the
// models it unwires, and the ModelConfigs that would outlive the backend
// pointing at nothing, which refuse the removal.
type BackendRemoval struct {
	// Unwires are the model references whose ModelConfigs the removal deletes.
	Unwires []string `json:"modelConfigs"`
	// Blocking are the backend's ModelConfigs the removal cannot delete and
	// no one else would: one without a recorded creator (unwire_model removes
	// it), or one Flux applies (the reason names the call that removes it,
	// or why mode commit cannot). One another instance created is that
	// instance's to remove.
	Blocking []BlockingModelConfig `json:"blockedBy,omitempty"`
}

// BlockingModelConfig is a ModelConfig that refuses its backend's removal.
type BlockingModelConfig struct {
	Model     string `json:"model"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Reason    string `json:"reason"`
}

// Err is the removal's refusal: a conflict naming every blocking ModelConfig,
// nil when nothing blocks.
func (r BackendRemoval) Err(name backend.Name) error {
	if len(r.Blocking) == 0 {
		return nil
	}
	parts := make([]string, 0, len(r.Blocking))
	for _, b := range r.Blocking {
		parts = append(parts, fmt.Sprintf("%s (ModelConfig %s/%s: %s)", b.Model, b.Namespace, b.Name, b.Reason))
	}
	return fmt.Errorf("%w: backend %s still has models wired that removing it would leave pointing at nothing: %s; nothing was removed", backend.ErrConflict, name, strings.Join(parts, "; "))
}

// PlanBackendRemoval decides what removing backend name does to its
// ModelConfigs; nothing is written. Empty when wiring is disabled.
func (s *Service) PlanBackendRemoval(ctx context.Context, name backend.Name) (BackendRemoval, error) {
	var out BackendRemoval
	if s.wirer == nil {
		return out, nil
	}
	refs, err := s.wirer.List(ctx)
	if err != nil {
		return out, err
	}
	for _, r := range refs {
		if r.Backend != name {
			continue
		}
		rendered, err := s.wirer.Removal(ctx, name, r.Model, wiring.CreatedHere)
		if err != nil {
			return out, fmt.Errorf("plan unwiring %s on %s: %w", r.Model, name, err)
		}
		blocking := BlockingModelConfig{Model: r.Model, Namespace: r.Namespace, Name: r.Name}
		switch {
		case rendered.Left != nil && rendered.Left.CreatedBy != "":
			// Another instance's: left in place, as UnwireBackend does.
		case rendered.Left != nil:
			blocking.Reason = "it carries no " + wiring.InstanceLabel + " label, so only unwire_model removes it, once nothing references it; unwire it first"
			out.Blocking = append(out.Blocking, blocking)
		case rendered.GitOps != nil:
			if blocking.Reason, err = s.gitOpsReason(ctx, rendered); err != nil {
				return out, fmt.Errorf("plan unwiring %s on %s: %w", r.Model, name, err)
			}
			out.Blocking = append(out.Blocking, blocking)
		default:
			out.Unwires = append(out.Unwires, r.Model)
		}
	}
	return out, nil
}

// gitOpsReason is why a ModelConfig that Flux applies blocks its backend's
// removal, and the way out. With mode commit it is that mode's own answer
// to the unwire_model call CommitUnwire makes (Committer.TargetRefusal): the
// call where it goes ahead, else its refusal, quoted as unwire_model's, so
// the reason never sends the caller to a call that refuses. Without mode
// commit it names no mode: Flux applies the ModelConfig again after any live
// removal. A read that failed is an error, not a reason.
func (s *Service) gitOpsReason(ctx context.Context, rendered *wiring.Rendered) (string, error) {
	o := rendered.GitOps
	if s.commit == nil {
		switch {
		case o.Kind == gitops.KindHelmRelease:
			return fmt.Sprintf("%s renders it; change the release's values in git first", o), nil
		case o.Source != "":
			return fmt.Sprintf("%s applies it from the %s, which is not a git source; remove it from that source first", o, o.Source), nil
		}
		return fmt.Sprintf("%s applies it; remove it where Flux applies it from first (this server offers no mode commit)", o), nil
	}
	err := s.commit.TargetRefusal(ctx, gitops.Request{Namespace: s.wiring.Namespace, Remove: rendered.Objects, Existing: rendered.Existing})
	if err == nil {
		return fmt.Sprintf("%s applies it from git; unwire it in mode commit first", o), nil
	}
	for _, refusal := range []error{backend.ErrConflict, backend.ErrInvalid, backend.ErrForbidden} {
		if errors.Is(err, refusal) {
			return "unwire_model in mode commit refuses it: " + strings.TrimPrefix(err.Error(), refusal.Error()+": "), nil
		}
	}
	return "", err
}

// trimAll trims every item and drops the empty ones; nil for none.
func trimAll(in []string) []string {
	var out []string
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
