// Package ollama implements the serving backend over a host Ollama API: a thin
// proxy of /api/tags, /api/ps, /api/pull, /api/delete and keep_alive-driven
// load/unload. Ollama does downloads and memory management itself, so there
// are no Jobs, presets or fit-checks here — those are kserve concerns. The
// node inventory is the proxied host itself (nodes.go).
package ollama

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/model-manager/internal/backend"
)

const (
	// DefaultKeepAlive is the driver's fallback keep-alive for a Load without
	// one; it mirrors Ollama's own default idle timeout. The service replaces
	// it with the configured --default-keep-alive.
	DefaultKeepAlive = "5m"
	// DefaultContextLength is the context window agents run models at when
	// the operator sets none: an agent turn carries its system prompt and
	// every tool schema (6–9k tokens) and grows past 24k once a large tool
	// result lands, while Ollama's own default below 24 GiB of VRAM is 4,096.
	DefaultContextLength = 32768
	// DefaultThink is the think agents send to thinking models when the
	// operator sets none (ParseThink): off, since a thinking model spends
	// 1.5–2k tokens reasoning before every answer — minutes per model call on
	// a CPU — and a small one such as qwen3.5:2b can put its whole answer
	// into the thinking, which the agent runtime does not read, and reply
	// with nothing.
	DefaultThink = "false"
	latestTag    = ":latest"
)

// ParseThink reads the operator's think setting: true or false, or empty
// for none (Ollama's default applies).
func ParseThink(v string) (*bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	think, err := strconv.ParseBool(v)
	if err != nil {
		return nil, fmt.Errorf("ollama think %q must be true, false or empty (empty leaves it to the server)", v)
	}
	return &think, nil
}

// loading is how Ollama manages memory: a model is loaded by the first
// /api/chat or /api/generate that names it, and evicted when its keep-alive
// runs out. The keep-alive is taken from each request (keep_alive, else the
// server's OLLAMA_KEEP_ALIVE) and re-armed on every hit, so a Load with a
// long keep-alive is overridden by the next agent turn: it pre-warms only.
var loading = backend.Loading{
	OnDemand:         true,
	IdleEviction:     true,
	KeepAliveDefault: DefaultKeepAlive,
	KeepAliveScope:   backend.KeepAliveScopeRequest,
}

// Backend is the ollama driver.
type Backend struct {
	backendInstance string
	client          *Client
	endpoint        string
	agentHost       string
	// meminfoPath is the /proc/meminfo the host node's budget is read from.
	meminfoPath string
	// memoryBudgetGiB is the operator's budget override for the host node
	// (OllamaOptions.MemoryBudgetGiB), raw; empty means none.
	memoryBudgetGiB string
	// contextLength is the num_ctx agents run models at
	// (OllamaOptions.ContextLength); 0 leaves it to the server.
	contextLength int64
	// think is the think field agents send to thinking models
	// (OllamaOptions.Think); nil leaves it to the server.
	think *bool
}

// Factory builds the driver from backend.Options.
func Factory(opts backend.Options) (backend.Backend, error) {
	opts.Ollama.Instance = opts.Instance
	return New(opts.Ollama)
}

// New builds the driver. AgentHost defaults to Endpoint.
func New(opts backend.OllamaOptions) (*Backend, error) {
	if opts.Instance == "" {
		opts.Instance = rand.Text()
	}
	if opts.ContextLength < 0 {
		return nil, fmt.Errorf("ollama context length %d must not be negative (0 leaves it to the server)", opts.ContextLength)
	}
	endpoint := strings.TrimRight(strings.TrimSpace(opts.Endpoint), "/")
	if endpoint == "" {
		return nil, fmt.Errorf("ollama endpoint is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("ollama endpoint %q must be an http(s) URL", opts.Endpoint)
	}
	agentHost := strings.TrimRight(strings.TrimSpace(opts.AgentHost), "/")
	if agentHost == "" {
		agentHost = endpoint
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	hc := &http.Client{Timeout: timeout, Transport: otelhttp.NewTransport(http.DefaultTransport.(*http.Transport).Clone())}
	return &Backend{backendInstance: opts.Instance, client: NewClient(endpoint, hc), endpoint: endpoint, agentHost: agentHost, meminfoPath: procMeminfo, memoryBudgetGiB: opts.MemoryBudgetGiB, contextLength: opts.ContextLength, think: opts.Think}, nil
}

// NewWithClient builds the driver around an existing client (tests).
func NewWithClient(c *Client, endpoint, agentHost string) *Backend {
	if agentHost == "" {
		agentHost = endpoint
	}
	return &Backend{backendInstance: rand.Text(), client: c, endpoint: endpoint, agentHost: agentHost, meminfoPath: procMeminfo}
}

// Instance identifies this configured backend instance.
func (b *Backend) Instance(context.Context) string { return b.backendInstance }

// Name implements backend.Backend.
func (b *Backend) Name() backend.Name { return backend.NameOllama }

// Capabilities implements backend.Backend. Wire is decided by the service.
// NodeInventory is the proxied host as one node (ListNodes).
func (b *Backend) Capabilities() backend.Capabilities {
	return backend.Capabilities{
		Pull:          true,
		PullProgress:  true,
		Delete:        true,
		Load:          true,
		Unload:        true,
		LoadedModels:  true,
		NodeInventory: true,
	}
}

// Info implements backend.Backend. AgentEndpoint is the host agents dial (the
// one written into ModelConfigs), Endpoint the one model-manager dials.
func (b *Backend) Info(ctx context.Context) backend.Info {
	info := backend.Info{Backend: backend.NameOllama, Endpoint: b.endpoint, AgentEndpoint: b.agentHost, Loading: loading}
	v, err := b.client.Version(ctx)
	if err != nil {
		info.Message = err.Error()
		return info
	}
	info.Version = v
	info.Healthy = true
	return info
}

// ListModels implements backend.Backend (downloaded models, /api/tags).
func (b *Backend) ListModels(ctx context.Context) ([]backend.Model, error) {
	tags, err := b.client.Tags(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]backend.Model, 0, len(tags))
	for _, t := range tags {
		out = append(out, toModel(t))
	}
	return out, nil
}

// GetModel implements backend.Backend. "name" and "name:latest" are the same
// model, as in Ollama itself.
func (b *Backend) GetModel(ctx context.Context, name string) (*backend.Model, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: empty model name", backend.ErrInvalid)
	}
	tags, err := b.client.Tags(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range tags {
		if sameRef(t.Name, name) {
			m := toModel(t)
			return &m, nil
		}
	}
	return nil, fmt.Errorf("%w: model %s", backend.ErrNotFound, name)
}

// ListLoaded implements backend.Backend (/api/ps).
func (b *Backend) ListLoaded(ctx context.Context) ([]backend.LoadedModel, error) {
	ps, err := b.client.PS(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]backend.LoadedModel, 0, len(ps))
	for _, p := range ps {
		lm := backend.LoadedModel{
			Name:          p.Name,
			Digest:        p.Digest,
			SizeBytes:     p.Size,
			VRAMBytes:     p.SizeVRAM,
			ContextLength: p.ContextLength,
			Status:        "loaded",
		}
		if p.ExpiresAt != nil && !p.ExpiresAt.IsZero() {
			t := *p.ExpiresAt
			lm.ExpiresAt = &t
		}
		out = append(out, lm)
	}
	return out, nil
}

// Pull implements backend.Backend. Ollama streams per-layer progress; the
// driver sums the layers so BytesCompleted/BytesTotal describe the whole pull.
func (b *Backend) Pull(ctx context.Context, req backend.PullRequest, progress func(backend.Progress)) error {
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		return fmt.Errorf("%w: empty model reference", backend.ErrInvalid)
	}
	type layer struct{ total, completed int64 }
	layers := map[string]*layer{}
	order := []string{}
	err := b.client.Pull(ctx, ref, func(ev pullEvent) {
		if ev.Digest != "" {
			l, ok := layers[ev.Digest]
			if !ok {
				l = &layer{}
				layers[ev.Digest] = l
				order = append(order, ev.Digest)
			}
			if ev.Total > 0 {
				l.total = ev.Total
			}
			if ev.Completed > l.completed {
				l.completed = ev.Completed
			}
		}
		if progress == nil {
			return
		}
		p := backend.Progress{Status: ev.Status}
		for _, d := range order {
			p.BytesTotal += layers[d].total
			p.BytesCompleted += layers[d].completed
		}
		if ev.Status == "success" {
			p.BytesCompleted = p.BytesTotal
		}
		progress(p)
	})
	if err != nil {
		return mapErr(err, ref)
	}
	return nil
}

// Delete implements backend.Backend.
func (b *Backend) Delete(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: empty model name", backend.ErrInvalid)
	}
	return mapErr(b.client.Delete(ctx, name), name)
}

// Load implements backend.Backend: a generate call with a positive keep_alive
// loads the model and keeps it resident for that long after the last request.
// It pre-warms only — every later request re-arms the timer with its own
// keep-alive (see loading). It loads at req.ContextLength, the num_ctx agents
// send: Ollama reloads a model whose num_ctx differs from the request's.
func (b *Backend) Load(ctx context.Context, req backend.LoadRequest) error {
	if strings.TrimSpace(req.Name) == "" {
		return fmt.Errorf("%w: empty model name", backend.ErrInvalid)
	}
	keepAlive := strings.TrimSpace(req.KeepAlive)
	if keepAlive == "" {
		keepAlive = DefaultKeepAlive
	}
	if keepAlive == "0" || keepAlive == "0s" {
		return fmt.Errorf("%w: keepAlive must be positive to load (use unload)", backend.ErrInvalid)
	}
	return mapErr(b.client.SetKeepAlive(ctx, req.Name, keepAlive, req.ContextLength), req.Name)
}

// Unload implements backend.Backend: keep_alive 0 evicts the model.
func (b *Backend) Unload(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: empty model name", backend.ErrInvalid)
	}
	return mapErr(b.client.SetKeepAlive(ctx, name, 0, 0), name)
}

// AgentEndpoint implements backend.Backend: kagent's native keyless Ollama
// provider pointed at the host as agent pods reach it, at the configured
// context window and think (the service fits both to the model: the window
// capped at the model's own, think only for a model with the thinking
// capability).
func (b *Backend) AgentEndpoint(model string) backend.AgentEndpoint {
	return backend.AgentEndpoint{Provider: "Ollama", Host: b.agentHost, Model: model, ContextLength: b.contextLength, Think: b.think}
}

func toModel(t apiModel) backend.Model {
	return backend.Model{
		Name:          t.Name,
		Digest:        t.Digest,
		SizeBytes:     t.Size,
		ModifiedAt:    t.ModifiedAt,
		Format:        t.Details.Format,
		Family:        t.Details.Family,
		ParameterSize: t.Details.ParameterSize,
		Quantization:  t.Details.QuantizationLevel,
		ContextLength: t.Details.ContextLength,
		Capabilities:  t.Capabilities,
	}
}

// sameRef reports whether two Ollama references name the same model,
// treating a missing tag as ":latest".
func sameRef(a, b string) bool {
	return canonical(a) == canonical(b)
}

func canonical(ref string) string {
	ref = strings.TrimSpace(ref)
	// The tag is after the last ':' that follows the last '/' (hf.co/org/repo:Q4).
	slash := strings.LastIndex(ref, "/")
	if strings.LastIndex(ref, ":") <= slash {
		ref += latestTag
	}
	return ref
}

func mapErr(err error, name string) error {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		msg := strings.ToLower(apiErr.Message)
		if apiErr.Status == http.StatusNotFound || strings.Contains(msg, "not found") || strings.Contains(msg, "file does not exist") {
			return fmt.Errorf("%w: model %s", backend.ErrNotFound, name)
		}
	}
	return err
}
