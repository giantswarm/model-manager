package api

import (
	"context"
	"fmt"
	"slices"

	"github.com/giantswarm/mcp-toolkit/k8s/organization"

	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-toolkit/toolpolicy"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/buildinfo"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/modelconfig"
	"github.com/giantswarm/model-manager/internal/registry"
	"github.com/giantswarm/model-manager/internal/service"
)

// operations are the service functions both transports register: an MCP tool
// and a REST route of one operation call the same function with the same
// input type and answer its output type. Both transports state the schema
// huma generates from the types' doc, enum, default and required tags
// (schemaOf).
type operations struct {
	policy       toolpolicy.Options
	elicitor     *urlelicitationmcpgo.Elicitor[*providers.UserInfo]
	svc          *service.Service
	build        buildinfo.Info
	store        *registry.Store      // nil: no Kubernetes access, registration refuses
	modelConfigs *modelconfig.Service // nil: no agent wiring, no place's ModelConfigs
}

// Option tunes NewMCPServer and NewREST.
type Option func(*operations)

// WithBackendStore enables add_serving_backend / remove_serving_backend over store; without
// it both answer that registration needs Kubernetes access.
func WithBackendStore(store *registry.Store) Option {
	return func(o *operations) { o.store = store }
}

// WithModelConfigs enables operations on installation and organization ModelConfigs.
func WithModelConfigs(modelConfigs *modelconfig.Service) Option {
	return func(o *operations) { o.modelConfigs = modelConfigs }
}

// WithToolPolicy supplies resolved tool limits, audit identity and telemetry.
func WithToolPolicy(options toolpolicy.Options) Option {
	return func(o *operations) { o.policy = options }
}

func newOperations(svc *service.Service, build buildinfo.Info, opts ...Option) *operations {
	o := &operations{svc: svc, build: build, policy: toolpolicy.Options{MaxResultBytes: 128 * 1024}}
	for _, option := range opts {
		option(o)
	}
	return o
}

// backendFailed is what an aggregate read reports for a backend that did not
// answer: the backend's own error can carry internal addresses.
const backendFailed = "backend request failed"

// BackendFailures are the backends an aggregate read could not read, each
// with backendFailed; the others' results are answered all the same.
type BackendFailures struct {
	Errors service.Errors `json:"errors,omitempty" doc:"Backends that failed to answer, by name; the other backends' results are returned"`
}

func failures(errs service.Errors) BackendFailures {
	if len(errs) == 0 {
		return BackendFailures{}
	}
	failed := make(service.Errors, len(errs))
	for name := range errs {
		failed[name] = backendFailed
	}
	return BackendFailures{Errors: failed}
}

// GetInfoInput is get_info's input: none.
type GetInfoInput struct{}

// Info is get_info's answer: the build this server runs, the tools it
// registers, the backends it holds and where it wires models into kagent.
type Info struct {
	// Version is the release (the image tag), dev for an untagged local
	// build; Commit and Built identify the source and the build time.
	Version string   `json:"version"`
	Commit  string   `json:"commit"`
	Built   string   `json:"built"`
	Tools   []string `json:"tools"`
	// Backends names every configured backend in order, the first being the
	// default; empty on an installation that has registered none yet.
	Backends []backend.Name `json:"backends"`
	// BackendsReason says why Backends is empty — the no_backend wording: no
	// backend is registered on this instance, the namespace it watches for
	// backend documents and how to register one. Absent while a backend is
	// configured, so an empty list is never left for the caller to guess at.
	BackendsReason string `json:"backendsReason,omitempty"`
	// Wiring describes where ModelConfigs are created; absent when agent
	// wiring is disabled.
	Wiring *service.WiringInfo `json:"wiring,omitempty"`
}

func (o *operations) getInfo(context.Context, GetInfoInput) (*Info, error) {
	info := Info{Version: o.build.Version, Commit: o.build.Commit, Built: o.build.Date, Tools: ToolNames(), Backends: o.svc.Names(), Wiring: o.svc.Wiring()}
	if len(info.Backends) == 0 {
		info.Backends = []backend.Name{}
		info.BackendsReason = o.svc.NoBackendReason()
	}
	return &info, nil
}

// GetBackendInput is get_serving_backend's input.
type GetBackendInput struct {
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend to describe, as list_serving_backends names it; optional with one backend"`
}

func (o *operations) getBackend(ctx context.Context, in GetBackendInput) (*service.BackendResponse, error) {
	resp, err := o.svc.Backend(ctx, in.Backend)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListBackendsInput is list_serving_backends' input: none.
type ListBackendsInput struct{}

// ListBackendsOutput is list_serving_backends' answer: the backends read and, when
// there is none, backendsReason — the no_backend wording — so an empty list
// says no backend is registered rather than leaving a caller to guess whether
// the read missed one.
type ListBackendsOutput struct {
	Backends       []service.BackendResponse `json:"backends"`
	BackendsReason string                    `json:"backendsReason,omitempty"`
	// Invalid are the backend documents that were refused, by ConfigMap.
	Invalid []service.InvalidDocument `json:"invalid,omitempty"`
}

func (o *operations) listBackends(ctx context.Context, _ ListBackendsInput) (*ListBackendsOutput, error) {
	backends, invalid := o.svc.Backends(ctx)
	out := ListBackendsOutput{Backends: backends, Invalid: invalid}
	if len(backends) == 0 {
		out.Backends = []service.BackendResponse{}
		out.BackendsReason = o.svc.NoBackendReason()
	}
	for i := range out.Invalid {
		out.Invalid[i].Error = "backend document is invalid"
	}
	return &out, nil
}

type ListDownloadedModelsInput struct {
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend to list, as list_serving_backends names it; optional with one backend"`
}

// Owner names whose ModelConfigs a call acts on, as mcp-toolkit's
// organization.Owner with its shared descriptions: the input schema reads
// these tags, which Go keeps literal.
type Owner struct {
	Organization string `json:"organization,omitempty" query:"organization" doc:"The organization's name (its Organization). Omit for the platform. Its ModelConfigs; without it, the platform's."`
	Public       bool   `json:"public,omitempty" query:"public" doc:"With organization: its public namespace, shared with every person on the installation, in place of its own (default false)."`
}

func (w Owner) owner() organization.Owner {
	return organization.Owner{Organization: w.Organization, Public: w.Public}
}

type ListDownloadedModelsOutput struct {
	Models []service.ModelView `json:"models"`
	BackendFailures
}

func (o *operations) listDownloadedModels(ctx context.Context, in ListDownloadedModelsInput) (*ListDownloadedModelsOutput, error) {
	models, errs, err := o.svc.ListModels(ctx, in.Backend)
	if err != nil {
		return nil, err
	}
	models = slices.DeleteFunc(models, func(model service.ModelView) bool {
		return model.Downloaded != nil && !*model.Downloaded
	})
	return &ListDownloadedModelsOutput{Models: models, BackendFailures: failures(errs)}, nil
}

func (o *operations) listAgentModels(ctx context.Context, in Owner) (*modelconfig.AgentModels, error) {
	place, err := o.modelPlace(ctx, in)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.ListAgentModels(ctx, place)
}

func (o *operations) modelPlace(ctx context.Context, owner Owner) (*modelconfig.Place, error) {
	if o.modelConfigs == nil {
		return nil, fmt.Errorf("%w: agent wiring is disabled on this model-manager, so it serves no ModelConfigs", backend.ErrUnsupported)
	}
	return o.modelConfigs.Place(ctx, owner.owner())
}

// GetModelInput is get_downloaded_model's input. On REST the model reference is one
// path segment, URL-encoded: a reference such as hf.co/org/repo:Q4_K_M
// carries slashes.
type GetModelInput struct {
	Model   string `json:"model" path:"name" doc:"Model reference, e.g. smollm2:135m or hf.co/org/repo:Q4_K_M"`
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend holding the model; else resolved across backends (conflict when several hold it), as list_serving_backends names it; optional with one backend"`
}

func (o *operations) getDownloadedModel(ctx context.Context, in GetModelInput) (*service.ModelView, error) {
	return o.svc.GetDownloadedModel(ctx, in.Backend, in.Model)
}

type GetAgentModelInput struct {
	Owner
	Name string `json:"name" path:"name" doc:"Name of the model agents call"`
}

func (o *operations) getAgentModel(ctx context.Context, in GetAgentModelInput) (*modelconfig.ModelDetail, error) {
	place, err := o.modelPlace(ctx, in.Owner)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.GetModel(ctx, place, in.Name, o.svc)
}

type CreateAgentModelInput struct {
	Owner
	modelconfig.CreateModel
	modelconfig.ModelWriteOptions
}

func (o *operations) createAgentModel(ctx context.Context, in CreateAgentModelInput) (*modelconfig.ModelCreationResult, error) {
	place, err := o.modelPlace(ctx, in.Owner)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.CreateModel(ctx, place, in.CreateModel, in.ModelWriteOptions)
}

type UpdateAgentModelInput struct {
	Owner
	Name string `json:"name" doc:"Name of the model agents call"`
	ETag string `json:"etag,omitempty" doc:"The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model"`
	modelconfig.ModelChanges
	modelconfig.ModelWriteOptions
}

func (o *operations) updateAgentModel(ctx context.Context, in UpdateAgentModelInput) (*modelconfig.ModelWriteResult, error) {
	place, err := o.modelPlace(ctx, in.Owner)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.UpdateModel(ctx, place, in.Name, in.ModelChanges, in.ETag, in.ModelWriteOptions)
}

type DeleteAgentModelInput struct {
	Owner
	Name   string `json:"name" path:"name" doc:"Name of the model agents call"`
	Mode   string `json:"mode,omitempty" query:"mode" enum:"apply,commit" default:"apply" doc:"Delete live or propose the removal in Git"`
	DryRun bool   `json:"dryRun,omitempty" query:"dryRun" doc:"Check the deletion without writing"`
}

func (o *operations) deleteAgentModel(ctx context.Context, in DeleteAgentModelInput) (*modelconfig.ModelDeletion, error) {
	place, err := o.modelPlace(ctx, in.Owner)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.DeleteModel(ctx, place, in.Name, in.Mode, in.DryRun)
}

// ListLoadedModelsInput is list_served_models' input.
type ListLoadedModelsInput struct {
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend to list, as list_serving_backends names it; optional with one backend"`
}

// ListLoadedModelsOutput is list_served_models' answer.
type ListLoadedModelsOutput struct {
	Loaded []service.LoadedView `json:"loaded"`
	BackendFailures
}

func (o *operations) listLoadedModels(ctx context.Context, in ListLoadedModelsInput) (*ListLoadedModelsOutput, error) {
	loaded, errs, err := o.svc.ListLoaded(ctx, in.Backend)
	if err != nil {
		return nil, err
	}
	return &ListLoadedModelsOutput{Loaded: loaded, BackendFailures: failures(errs)}, nil
}

// ListPresetsInput is list_serving_presets' input.
type ListPresetsInput struct {
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend to list presets of, as list_serving_backends names it; optional with one backend"`
}

// ListPresetsOutput is list_serving_presets' answer.
type ListPresetsOutput struct {
	Presets []backend.Preset `json:"presets"`
	BackendFailures
}

func (o *operations) listPresets(ctx context.Context, in ListPresetsInput) (*ListPresetsOutput, error) {
	presets, errs, err := o.svc.Presets(ctx, in.Backend)
	if err != nil {
		return nil, err
	}
	return &ListPresetsOutput{Presets: presets, BackendFailures: failures(errs)}, nil
}

// SearchModelsInput is search_model_catalog' input. On REST the search text is the
// q query parameter.
type SearchModelsInput struct {
	Query   string `json:"query" query:"q" required:"true" doc:"Search text"`
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend whose hub to search, as list_serving_backends names it; optional with one backend"`
	Limit   int    `json:"limit,omitempty" query:"limit" doc:"Maximum results (default 20, max 50)"`
}

// SearchModelsOutput is search_model_catalog' answer.
type SearchModelsOutput struct {
	Query   string                 `json:"query"`
	Results []backend.SearchResult `json:"results"`
	BackendFailures
}

func (o *operations) searchModels(ctx context.Context, in SearchModelsInput) (*SearchModelsOutput, error) {
	if in.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must be a non-negative integer", backend.ErrInvalid)
	}
	hits, errs, err := o.svc.Search(ctx, in.Backend, in.Query, in.Limit)
	if err != nil {
		return nil, err
	}
	return &SearchModelsOutput{Query: in.Query, Results: hits, BackendFailures: failures(errs)}, nil
}

// CheckFitInput is check_model_fit's input.
type CheckFitInput struct {
	Model     string   `json:"model,omitempty" doc:"Hugging Face repository owner/name (required unless preset is given)"`
	Backend   string   `json:"backend,omitempty" doc:"Backend to check on; required when several backends offer fit checks, as list_serving_backends names it; optional with one backend"`
	Preset    string   `json:"preset,omitempty" doc:"Serving preset (overhead, model id)"`
	Node      string   `json:"node,omitempty" doc:"Node to check against; default: the best eligible node"`
	Placement string   `json:"placement,omitempty" enum:"copies,split" doc:"kserve: copies (default; each holds the whole model) or split across one fast link's nodes (each its share); the answer recommends one"`
	Nodes     []string `json:"nodes,omitempty" doc:"kserve: split, the nodes to split across (default: the first fast link hosting the model); copies, one copy on each, fitting when every copy does"`
}

func (o *operations) checkFit(ctx context.Context, in CheckFitInput) (*backend.FitResult, error) {
	return o.svc.FitCheck(ctx, in.Backend, backend.FitRequest{Model: in.Model, Preset: in.Preset, Node: in.Node, Placement: in.Placement, Nodes: in.Nodes})
}

// ListNodesInput is list_serving_nodes' input.
type ListNodesInput struct {
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend to list nodes of, as list_serving_backends names it; optional with one backend"`
}

// ListNodesOutput is list_serving_nodes' answer.
type ListNodesOutput struct {
	Nodes []backend.NodeInfo `json:"nodes"`
	BackendFailures
}

func (o *operations) listNodes(ctx context.Context, in ListNodesInput) (*ListNodesOutput, error) {
	nodes, errs, err := o.svc.Nodes(ctx, in.Backend)
	if err != nil {
		return nil, err
	}
	return &ListNodesOutput{Nodes: nodes, BackendFailures: failures(errs)}, nil
}

// ListJobsInput is list_jobs' input.
type ListJobsInput struct {
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend to list jobs of, as list_serving_backends names it; optional with one backend"`
}

// ListJobsOutput is list_jobs' answer.
type ListJobsOutput struct {
	Jobs []jobs.Job `json:"jobs"`
}

func (o *operations) listJobs(ctx context.Context, in ListJobsInput) (*ListJobsOutput, error) {
	list, err := o.svc.Jobs(ctx, in.Backend)
	if err != nil {
		return nil, err
	}
	return &ListJobsOutput{Jobs: list}, nil
}

// GetJobInput is get_job's input.
type GetJobInput struct {
	ID string `json:"id" path:"id" doc:"Job id from download_model"`
}

func (o *operations) getJob(ctx context.Context, in GetJobInput) (*jobs.Job, error) {
	job, err := o.svc.Job(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

type SetDefaultAgentModelInput struct {
	Owner
	Name string `json:"name" doc:"Name of the existing ModelConfig to select"`
	ETag string `json:"etag,omitempty" doc:"The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model"`
	modelconfig.ModelWriteOptions
}

func (o *operations) setDefaultAgentModel(ctx context.Context, input SetDefaultAgentModelInput) (*modelconfig.DefaultModelResult, error) {
	place, err := o.modelPlace(ctx, input.Owner)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.SetDefaultModel(ctx, place, input.Name, input.ETag, input.ModelWriteOptions)
}

type ReplaceAgentModelKeyInput struct {
	Owner
	Name            string  `json:"name" doc:"Name of the existing ModelConfig whose key to replace"`
	NewKeyRequestID string  `json:"newKeyRequestId" maxLength:"128" doc:"Request ID for the key entry form. Repeat the same ID after saving the key"`
	BaseURL         *string `json:"baseUrl,omitempty" doc:"New address of an installation model's custom endpoint, changed together with the key. Empty returns to the provider's own. Omit to keep the address"`
	ETag            string  `json:"etag,omitempty" doc:"The etag get_model or list_models answered: refused (conflict) when the model changed since; read it again with get_model"`
	modelconfig.ModelWriteOptions
}

func (o *operations) replaceAgentModelKey(ctx context.Context, input ReplaceAgentModelKeyInput) (*modelconfig.ModelKeyReplacementResult, error) {
	place, err := o.modelPlace(ctx, input.Owner)
	if err != nil {
		return nil, err
	}
	return o.modelConfigs.ReplaceModelKey(ctx, place, input.Name, input.NewKeyRequestID, input.BaseURL, input.ETag, input.ModelWriteOptions)
}
