package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/registry"
	"github.com/giantswarm/model-manager/internal/service"
	"github.com/giantswarm/model-manager/internal/wiring"
)

// A write answers one type whatever its dryRun and mode: dryRun and mode say
// which members it carries. An applied write answers its result; a dry run
// or a commit answers plan, a commit also commit, and next says what follows.

// CommitTarget is the mode of a write that can commit and the explicit
// target of its pull request.
type CommitTarget struct {
	Mode       string `json:"mode,omitempty" enum:"apply,commit" doc:"apply (default): write live as you (gitops_owned where Flux applies it from git). commit: open a pull request as you in its GitOps repository"`
	Repository string `json:"repository,omitempty" doc:"mode commit: owner/name where Flux provenance gives none; else it, branch and path must name the target found (remote kserve: serving object only)"`
	Branch     string `json:"branch,omitempty" doc:"mode commit: the base branch of repository"`
	Path       string `json:"path,omitempty" doc:"mode commit: the directory in repository a Flux Kustomization builds from (default: the root); model-manager's files go under <path>/model-manager/"`
}

func (c CommitTarget) target() gitops.Target {
	return gitops.Target{Repository: c.Repository, Branch: c.Branch, Path: c.Path}
}

func (c CommitTarget) mode() string {
	if c.Mode == "" {
		return ModeApply
	}
	return c.Mode
}

// Why download_model and delete_downloaded_model never commit, and why backend
// registration does not yet.
const (
	noCommitPull     = "a download is no object of a GitOps repository; wire the model with wire_model mode commit"
	noCommitDelete   = "the weights are no object of a GitOps repository; remove a committed ModelConfig with unwire_model mode commit, then delete the weights alone (MCP deleteModelConfig=false, REST or legacy MCP unwire=false)"
	noCommitBackends = "a pull request through the broker grant is not available yet; use mode apply"
)

// refuseCommit refuses mode commit on a write that never commits, naming
// what to do instead.
func refuseCommit(mode, tool, why string) error {
	if mode == ModeCommit {
		return fmt.Errorf("%w: mode commit on %s: %s", backend.ErrUnsupported, tool, why)
	}
	return nil
}

// commitNext is what follows a commit: the pull request to merge, or why
// there is none.
func commitNext(c *gitops.Result, dryRun bool) string {
	switch {
	case dryRun:
		return "re-run without dryRun to open the pull request as " + c.Author + " in " + c.Repository
	case c.PullRequest == "":
		return c.Repository + " already carries the change: nothing to commit"
	default:
		return "review and merge " + c.PullRequest + "; Flux applies it after the merge"
	}
}

// PullModelInput is download_model's input.
type PullModelInput struct {
	Model             string `json:"model" doc:"Model reference to pull"`
	Backend           string `json:"backend,omitempty" doc:"Backend to pull on; default: the first configured, as list_serving_backends names it; optional with one backend"`
	CreateModelConfig *bool  `json:"createModelConfig,omitempty" doc:"Create a kagent ModelConfig once downloaded (ollama, lemonade, lmstudio; default: the server's autoWire setting)"`
	Preset            string `json:"preset,omitempty" doc:"kserve: the serving preset the download is for, whose serving object mounts the cache; default: the one preset serving the model"`
	Node              string `json:"node,omitempty" doc:"kserve: node whose cache receives the download; default: the cache node or the node with the largest budget"`
	DryRun            bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: whether the model is there, on kserve the fit verdict and target node, and the ModelConfig it would wire"`
	Mode              string `json:"mode,omitempty" enum:"apply,commit" doc:"apply only: mode commit answers unsupported, naming what to do instead"`
}

// PullModelOutput is download_model's answer: the pull job and whether this call
// started it (false: it joined a running one), or on a dry run the plan.
type PullModelOutput struct {
	DryRun  bool            `json:"dryRun"`
	Job     *jobs.Job       `json:"job,omitempty"`
	Created bool            `json:"created"`
	Plan    *service.OpPlan `json:"plan,omitempty"`
}

// accepted: an applied pull answers 202 over REST, the download running on.
func (o *PullModelOutput) accepted() bool { return !o.DryRun }

func (o *operations) pullModel(ctx context.Context, in PullModelInput) (*PullModelOutput, error) {
	if err := refuseCommit(in.Mode, ToolDownloadModel, noCommitPull); err != nil {
		return nil, err
	}
	opts := service.PullOptions{Backend: in.Backend, Model: in.Model, Wire: in.CreateModelConfig, Preset: in.Preset, Node: in.Node}
	if in.DryRun {
		plan, err := o.svc.PlanPull(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &PullModelOutput{DryRun: true, Plan: plan}, nil
	}
	job, created, err := o.svc.Pull(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &PullModelOutput{Job: &job, Created: created}, nil
}

// LoadModelInput is serve_model's input.
type LoadModelInput struct {
	Model     string   `json:"model,omitempty" doc:"Model reference (required unless preset is given)"`
	Backend   string   `json:"backend,omitempty" doc:"Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend"`
	KeepAlive string   `json:"keepAlive,omitempty" doc:"Keep the model loaded this long after the last request: ollama a duration (10m) or -1 forever; lemonade only -1 (pins it); lmstudio ignores it"`
	Preset    string   `json:"preset,omitempty" doc:"kserve: serving preset to compose the LLMInferenceService from; default: the single preset serving the model"`
	Node      string   `json:"node,omitempty" doc:"kserve: pin the workload to this node"`
	Placement string   `json:"placement,omitempty" enum:"copies,split" doc:"kserve: copies (default: one per node in nodes, else on node or the fit check's pick) or split: one model across one fast link's nodes"`
	Nodes     []string `json:"nodes,omitempty" doc:"kserve: split, the nodes in rank order, the first serving the API (default: the first fast link hosting the model); copies, one copy on each"`
	Tracing   bool     `json:"tracing,omitempty" doc:"kserve: export the served model's traces under the caller's trace (default false: costs throughput); switching on a served preset answers conflict"`
	DryRun    bool     `json:"dryRun,omitempty" doc:"Write nothing; return the plan: the fit verdict, the serving object it would create or where it serves already, and the ModelConfig it would wire"`
	CommitTarget
}

// LoadModelOutput is serve_model's answer: the backend and the model reference
// (as given, else the preset's model), and the loaded model (result) or, on a
// dry run or in mode commit, the plan.
type LoadModelOutput struct {
	DryRun  bool               `json:"dryRun"`
	Mode    string             `json:"mode"`
	Backend backend.Name       `json:"backend"`
	Model   string             `json:"model"`
	Result  *service.ModelView `json:"result,omitempty"`
	Plan    *service.OpPlan    `json:"plan,omitempty"`
	Commit  *gitops.Result     `json:"commit,omitempty"`
	Next    string             `json:"next,omitempty"`
}

func (o *operations) loadModel(ctx context.Context, in LoadModelInput) (*LoadModelOutput, error) {
	if in.Model == "" && in.Preset == "" {
		return nil, fmt.Errorf("%w: model or preset is required", backend.ErrInvalid)
	}
	opts := service.LoadOptions{Backend: in.Backend, Model: in.Model, KeepAlive: in.KeepAlive, Preset: in.Preset, Node: in.Node, Placement: in.Placement, Nodes: in.Nodes, Tracing: in.Tracing}
	out := &LoadModelOutput{DryRun: in.DryRun, Mode: in.mode()}
	switch {
	case out.Mode == ModeCommit:
		plan, err := o.svc.CommitLoad(ctx, opts, in.target(), in.DryRun)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Model = plan.Backend, plan.Model
		out.Plan, out.Commit, out.Next = splitCommit(plan, in.DryRun, "the preset serves already: nothing to commit")
	case in.DryRun:
		plan, err := o.svc.PlanLoad(ctx, opts)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Model, out.Plan = plan.Backend, plan.Model, plan
	default:
		m, err := o.svc.Load(ctx, opts)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Model, out.Result = m.Backend, m.Name, m
	}
	if in.Model != "" {
		out.Model = in.Model
	}
	return out, nil
}

// splitCommit splits a load or unload plan in mode commit into the plan, the
// pull request and what follows; serving says why nothing is committed for a
// preset that serves already.
func splitCommit(plan *service.OpPlan, dryRun bool, serving string) (*service.OpPlan, *gitops.Result, string) {
	c := plan.Commit
	plan.Commit = nil
	switch {
	case c != nil:
		return plan, c, commitNext(c, dryRun)
	case plan.AlreadyServing:
		return plan, nil, serving
	default:
		return plan, nil, "nothing to commit"
	}
}

// UnloadModelInput is stop_serving_model's input.
type UnloadModelInput struct {
	Model   string `json:"model" doc:"Model reference"`
	Backend string `json:"backend,omitempty" doc:"Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend"`
	DryRun  bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: on kserve the serving objects it would delete and the ModelConfig to unwire, elsewhere whether it is loaded"`
	CommitTarget
}

// UnloadModelOutput is stop_serving_model's answer. Applied: loaded false, on
// kserve status Terminating, the cache inventory's refresh and the
// ModelConfig left because this model-manager did not create it. On a dry
// run or in mode commit: loaded as it is now, and the plan.
type UnloadModelOutput struct {
	DryRun          bool                      `json:"dryRun"`
	Mode            string                    `json:"mode"`
	Backend         backend.Name              `json:"backend"`
	Model           string                    `json:"model"`
	Loaded          bool                      `json:"loaded"`
	Status          string                    `json:"status,omitempty"`
	Inventory       *backend.InventoryRefresh `json:"inventory,omitempty"`
	ModelConfigLeft *wiring.NotOwnedError     `json:"modelConfigLeft,omitempty"`
	Plan            *service.OpPlan           `json:"plan,omitempty"`
	Commit          *gitops.Result            `json:"commit,omitempty"`
	Next            string                    `json:"next,omitempty"`
}

func (o *operations) unloadModel(ctx context.Context, in UnloadModelInput) (*UnloadModelOutput, error) {
	out := &UnloadModelOutput{DryRun: in.DryRun, Mode: in.mode(), Model: in.Model}
	switch {
	case out.Mode == ModeCommit:
		plan, err := o.svc.CommitUnload(ctx, in.Backend, in.Model, in.target(), in.DryRun)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Loaded = plan.Backend, plan.Loaded
		out.Plan, out.Commit, out.Next = splitCommit(plan, in.DryRun, "nothing to commit")
		return out, nil
	case in.DryRun:
		plan, err := o.svc.PlanUnload(ctx, in.Backend, in.Model)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Loaded, out.Plan = plan.Backend, plan.Loaded, plan
		return out, nil
	}
	view, err := o.svc.Unload(ctx, in.Backend, in.Model)
	if err != nil {
		return nil, err
	}
	out.Backend, out.ModelConfigLeft = view.Backend, view.ModelConfigLeft
	if view.Backend.Kind() == backend.NameKServe {
		// The serving object is deleted, not gone: the list shows it as
		// Terminating until Kubernetes has removed it and its pod.
		out.Status = "Terminating"
		out.Next = "the serving object is being deleted; list_served_models shows it with status Terminating (phase terminating) until it is gone, then no longer"
		if inv := view.Inventory; inv != nil {
			out.Inventory = inv
			if inv.Refreshing {
				out.Next += "; the cache inventory is rescanned in the background — list_downloaded_models answers from the new scan once it is done"
			} else {
				out.Next += "; the cache inventory is not rescanned (" + inv.Reason + ") — list_downloaded_models answers from the last scan"
			}
		}
	}
	return out, nil
}

// DeleteModelInput is delete_downloaded_model's input. On REST the model reference is
// one path segment, URL-encoded, and the other members are query
// parameters.
type DeleteModelInput struct {
	Model             string `json:"model" path:"name" doc:"Model reference"`
	Backend           string `json:"backend,omitempty" query:"backend" doc:"Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend"`
	DeleteModelConfig bool   `json:"deleteModelConfig,omitempty" query:"deleteModelConfig" default:"true" doc:"Also delete the kagent ModelConfig (default true)"`
	DryRun            bool   `json:"dryRun,omitempty" query:"dryRun" doc:"Write nothing; return the plan: whether the model is loaded and the ModelConfig the delete would unwire, or the backend's refusal"`
	Mode              string `json:"mode,omitempty" query:"mode" enum:"apply,commit" doc:"apply only: mode commit answers unsupported, naming what to do instead"`
}

// UnmarshalJSON defaults deleteModelConfig to true.
func (in *DeleteModelInput) UnmarshalJSON(data []byte) error {
	type plain DeleteModelInput
	decoded := plain{DeleteModelConfig: true}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*in = DeleteModelInput(decoded)
	return nil
}

// DeleteModelOutput is delete_downloaded_model's answer: what was deleted, nothing on a
// dry run, which answers the plan.
type DeleteModelOutput struct {
	DryRun  bool            `json:"dryRun"`
	Backend backend.Name    `json:"backend"`
	Model   string          `json:"model"`
	Deleted bool            `json:"deleted"`
	Unwired bool            `json:"unwired"`
	Plan    *service.OpPlan `json:"plan,omitempty"`
}

func (o *operations) deleteModel(ctx context.Context, in DeleteModelInput) (*DeleteModelOutput, error) {
	if err := refuseCommit(in.Mode, ToolDeleteDownloadedModel, noCommitDelete); err != nil {
		return nil, err
	}
	if in.DryRun {
		plan, err := o.svc.PlanDelete(ctx, in.Backend, in.Model, in.DeleteModelConfig)
		if err != nil {
			return nil, err
		}
		return &DeleteModelOutput{DryRun: true, Backend: plan.Backend, Model: in.Model, Plan: plan}, nil
	}
	b, err := o.svc.Delete(ctx, in.Backend, in.Model, in.DeleteModelConfig)
	if err != nil {
		return nil, err
	}
	return &DeleteModelOutput{Backend: b, Model: in.Model, Deleted: true, Unwired: in.DeleteModelConfig}, nil
}

// WireModelInput is wire_model's input.
type WireModelInput struct {
	Model             string `json:"model" doc:"Model reference or the KServe preset name of the serving endpoint"`
	Backend           string `json:"backend,omitempty" doc:"Backend holding the model; without it the model is resolved across backends, as list_serving_backends names it; optional with one backend"`
	APIKeyPassthrough bool   `json:"apiKeyPassthrough,omitempty" doc:"Forward the Bearer token of the agent's request as the API key, for an endpoint that admits the person's token (the models Gateway); no Secret"`
	APIKeySecret      string `json:"apiKeySecret,omitempty" doc:"Name of an existing Secret in the kagent namespace holding a static API key the endpoint checks; model-manager never creates or deletes it"`
	APIKeySecretKey   string `json:"apiKeySecretKey,omitempty" doc:"Key within apiKeySecret holding the API key (default OPENAI_API_KEY)"`
	DryRun            bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: the manifests, the Flux object applying the ModelConfig from git, another owner's ModelConfig wiring it"`
	CommitTarget
}

// WireModelOutput is wire_model's answer: the ModelConfig written, or on a
// dry run or in mode commit the plan.
type WireModelOutput struct {
	DryRun      bool                   `json:"dryRun"`
	Mode        string                 `json:"mode"`
	Backend     backend.Name           `json:"backend"`
	Model       string                 `json:"model"`
	ModelConfig *wiring.ModelConfigRef `json:"modelConfig,omitempty"`
	Plan        *service.WirePlan      `json:"plan,omitempty"`
	Commit      *gitops.Result         `json:"commit,omitempty"`
	Next        string                 `json:"next,omitempty"`
}

func (o *operations) wireModel(ctx context.Context, in WireModelInput) (*WireModelOutput, error) {
	opts := backend.WireOptions{APIKeyPassthrough: in.APIKeyPassthrough, APIKeySecret: in.APIKeySecret, APIKeySecretKey: in.APIKeySecretKey}
	out := &WireModelOutput{DryRun: in.DryRun, Mode: in.mode(), Model: in.Model}
	switch {
	case out.Mode == ModeCommit:
		view, err := o.svc.CommitWire(ctx, in.Backend, in.Model, opts, in.target(), in.DryRun)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Plan, out.Commit, out.Next = view.Backend, view.WirePlan, view.Commit, commitViewNext(view, in.DryRun)
	case in.DryRun:
		plan, err := o.svc.PlanWire(ctx, in.Backend, in.Model, opts)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Plan = plan.Backend, plan
	default:
		ref, err := o.svc.Wire(ctx, in.Backend, in.Model, opts)
		if err != nil {
			return nil, err
		}
		out.Backend, out.ModelConfig = ref.Backend, ref
	}
	return out, nil
}

// commitViewNext is what follows a wire or unwire in mode commit.
func commitViewNext(view *service.CommitView, dryRun bool) string {
	switch {
	case view.Commit != nil:
		return commitNext(view.Commit, dryRun)
	case view.AlreadyWired != nil:
		return "the served model is wired already by " + view.AlreadyWired.Namespace + "/" + view.AlreadyWired.Name + ": nothing to commit"
	default:
		return "nothing is wired: nothing to commit"
	}
}

// UnwireModelInput is unwire_model's input.
type UnwireModelInput struct {
	Model   string `json:"model" doc:"Model reference"`
	Backend string `json:"backend,omitempty" doc:"Backend the ModelConfig belongs to, as list_serving_backends names it; else found among the wired ones (conflict when ambiguous)"`
	DryRun  bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: the ModelConfig and Secret it would delete and the Flux object applying the ModelConfig from git"`
	CommitTarget
}

// UnwireModelOutput is unwire_model's answer: the ModelConfig deleted
// (removed false when nothing was wired), or on a dry run or in mode commit
// the plan. backend is absent when nothing is wired or downloaded under the
// reference.
type UnwireModelOutput struct {
	DryRun      bool               `json:"dryRun"`
	Mode        string             `json:"mode"`
	Backend     backend.Name       `json:"backend,omitempty"`
	Model       string             `json:"model"`
	ModelConfig *service.ObjectRef `json:"modelConfig,omitempty"`
	Removed     bool               `json:"removed"`
	Plan        *service.WirePlan  `json:"plan,omitempty"`
	Commit      *gitops.Result     `json:"commit,omitempty"`
	Next        string             `json:"next,omitempty"`
}

func (o *operations) unwireModel(ctx context.Context, in UnwireModelInput) (*UnwireModelOutput, error) {
	out := &UnwireModelOutput{DryRun: in.DryRun, Mode: in.mode(), Model: in.Model}
	switch {
	case out.Mode == ModeCommit:
		view, err := o.svc.CommitUnwire(ctx, in.Backend, in.Model, in.target(), in.DryRun)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Plan, out.Commit, out.Next = view.Backend, view.WirePlan, view.Commit, commitViewNext(view, in.DryRun)
	case in.DryRun:
		plan, err := o.svc.PlanUnwire(ctx, in.Backend, in.Model)
		if err != nil {
			return nil, err
		}
		out.Backend, out.Plan = plan.Backend, plan
	default:
		u, err := o.svc.Unwire(ctx, in.Backend, in.Model)
		if err != nil {
			return nil, err
		}
		out.Backend, out.ModelConfig, out.Removed = u.Backend, u.ModelConfig, u.ModelConfig != nil
	}
	return out, nil
}

// CancelJobInput is cancel_job's input; on REST dryRun is a query
// parameter.
type CancelJobInput struct {
	ID     string `json:"id" path:"id" doc:"Job id"`
	DryRun bool   `json:"dryRun,omitempty" query:"dryRun" doc:"Write nothing; return the plan: the job it would cancel"`
}

// CancelJobOutput is cancel_job's answer: the job, cancelled unless a dry
// run.
type CancelJobOutput struct {
	jobs.Job
	DryRun bool `json:"dryRun"`
}

func (o *operations) cancelJob(ctx context.Context, in CancelJobInput) (*CancelJobOutput, error) {
	cancel := o.svc.CancelJob
	if in.DryRun {
		cancel = o.svc.PlanCancel
	}
	job, err := cancel(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	return &CancelJobOutput{Job: job, DryRun: in.DryRun}, nil
}

// StopDownloadInput is stop_model_download's input.
type StopDownloadInput struct {
	Model          string `json:"model" doc:"Repository (owner/name[:revision]) or preset name, as download_model took it"`
	Backend        string `json:"backend,omitempty" doc:"Backend running the download, as list_serving_backends names it; optional with one backend"`
	Preset         string `json:"preset,omitempty" doc:"Only the download for this preset"`
	Node           string `json:"node,omitempty" doc:"Only the download to this node's cache; required when the model downloads to several"`
	DownloadJobUID string `json:"downloadJobUid,omitempty" doc:"Stop only this download, as get_job reports it (object.uid): never one started again under the same name"`
	DryRun         bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: the download Job it would delete, with the cluster checking your delete permission"`
}

// StopDownloadOutput is stop_model_download's answer: the download Job deleted, or
// on a dry run the one the cluster admits deleting.
type StopDownloadOutput struct {
	DryRun   bool                     `json:"dryRun"`
	Backend  backend.Name             `json:"backend"`
	Download *backend.StoppedDownload `json:"download"`
	Stopped  bool                     `json:"stopped"`
	Next     string                   `json:"next"`
}

func (o *operations) stopDownload(ctx context.Context, in StopDownloadInput) (*StopDownloadOutput, error) {
	b, stopped, err := o.svc.StopDownload(ctx, in.Backend, backend.StopDownloadRequest{Ref: in.Model, Preset: in.Preset, Node: in.Node, UID: in.DownloadJobUID, DryRun: in.DryRun})
	if err != nil {
		return nil, err
	}
	out := &StopDownloadOutput{DryRun: stopped.DryRun, Backend: b, Download: stopped, Stopped: !stopped.DryRun}
	if stopped.DryRun {
		out.Next = "the cluster admits your delete; re-run without dryRun to stop the download for every task observing it"
	} else {
		out.Next = "the download Job is being deleted; tasks observing it fail with download stopped, and download_model starts it again"
	}
	return out, nil
}

func (o *operations) noStore() error {
	return fmt.Errorf("%w: backend registration needs Kubernetes access (run in-cluster or with a kubeconfig, and set --namespace)", backend.ErrUnsupported)
}

// AddBackendInput is add_serving_backend's input: the members of the
// backend's kind under host or kserve.
type AddBackendInput struct {
	Kind   string            `json:"kind" doc:"Backend kind: ollama|lmstudio|lemonade|kserve"`
	Name   string            `json:"name,omitempty" doc:"Backend name (default: the kind); kserve also takes kserve-<cluster>, one backend per serving cluster"`
	Host   *HostBackendInput `json:"host,omitempty" doc:"ollama, lmstudio and lemonade: where the server runs"`
	KServe *KServeInput      `json:"kserve,omitempty" doc:"kserve: the cluster and namespace models are served in"`
	DryRun bool              `json:"dryRun,omitempty" doc:"Render the document and the ConfigMap without writing (default false)"`
	Mode   string            `json:"mode,omitempty" enum:"apply,commit" doc:"apply (default): write the ConfigMap as you. commit is not available yet"`
}

// HostBackendInput is a host backend's address.
type HostBackendInput struct {
	Endpoint      string `json:"endpoint" doc:"Base URL as reached by model-manager"`
	AgentEndpoint string `json:"agentEndpoint,omitempty" doc:"Base URL as reached by agent pods (default: endpoint)"`
}

// KServeInput is a kserve backend's serving cluster.
type KServeInput struct {
	Cluster                   string                   `json:"cluster,omitempty" doc:"Target cluster name; local (default) is the cluster model-manager runs on"`
	ClusterOrganization       string                   `json:"clusterOrganization,omitempty" doc:"Organization owning the target cluster, naming Secret org-<organization>/<cluster>-kubeconfig (none: no commit target)"`
	APIServer                 string                   `json:"apiServer,omitempty" doc:"The target apiserver URL (required unless cluster is local)"`
	CABundle                  string                   `json:"caBundle,omitempty" doc:"The target apiserver's CA bundle, PEM (required unless cluster is local)"`
	ServingNamespace          string                   `json:"servingNamespace" doc:"The serving namespace on the target"`
	Discovery                 *DiscoveryInput          `json:"discovery,omitempty" doc:"The model-serving discovery ConfigMap (default: agent-platform-model-serving in the serving namespace)"`
	GPUPool                   *GPUPoolInput            `json:"gpuPool,omitempty" doc:"The GPU pool, replacing the discovery ConfigMap's gpuPool"`
	HuggingFaceTokenSecretRef *SecretKeyReferenceInput `json:"huggingFaceTokenSecretRef,omitempty" doc:"Secret in the serving namespace holding the Hugging Face token"`
}

// DiscoveryInput names the model-serving discovery ConfigMap.
type DiscoveryInput struct {
	Namespace string `json:"namespace,omitempty" doc:"Its namespace (default: the serving namespace)"`
	Name      string `json:"name,omitempty" doc:"Its name (default agent-platform-model-serving)"`
}

// GPUPoolInput is the taint and node labels of the GPU pool.
type GPUPoolInput struct {
	Taint        string            `json:"taint,omitempty" doc:"key[=value][:effect] (nvidia.com/gpu:NoSchedule)"`
	NodeSelector map[string]string `json:"nodeSelector,omitempty" doc:"Node labels (giantswarm.io/machine-pool: <cluster>-<pool>)"`
}

// SecretKeyReferenceInput names a key of a Secret.
type SecretKeyReferenceInput struct {
	Name string `json:"name" doc:"Secret name"`
	Key  string `json:"key,omitempty" doc:"Key in the Secret (default token)"`
}

// ConfigMapRef names a backend document's ConfigMap.
type ConfigMapRef struct {
	Namespace string            `json:"namespace"`
	Name      string            `json:"name"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// AddBackendOutput is add_serving_backend's answer: the document and its ConfigMap
// and, unless a dry run, whether the ConfigMap was created (false:
// replaced), whether the backend registered from it in time, error when it
// was refused, and the backend as registered.
type AddBackendOutput struct {
	DryRun     bool                     `json:"dryRun"`
	Document   string                   `json:"document"`
	ConfigMap  ConfigMapRef             `json:"configMap"`
	Created    bool                     `json:"created"`
	Registered bool                     `json:"registered"`
	Error      string                   `json:"error,omitempty"`
	Backend    *service.BackendResponse `json:"backend,omitempty"`
}

func (o *operations) addBackend(ctx context.Context, in AddBackendInput) (*AddBackendOutput, error) {
	return o.registerBackend(ctx, in, backend.SourcePerson)
}

// registerBackend writes the backend document in describes, registered by
// source.
func (o *operations) registerBackend(ctx context.Context, in AddBackendInput, source string) (*AddBackendOutput, error) {
	if err := refuseCommit(in.Mode, ToolAddServingBackend, noCommitBackends); err != nil {
		return nil, err
	}
	doc, err := documentFrom(in, source)
	if err != nil {
		return nil, err
	}
	if src, has := o.svc.Has(doc.Name()); has && src == backend.SourceStatic {
		return nil, fmt.Errorf("%w: backend %s is configured statically by the chart values (--backends); remove it there to register it at runtime", backend.ErrConflict, doc.Name())
	}
	if o.store == nil {
		return nil, o.noStore()
	}
	if err := o.store.RefuseOtherManager(ctx, doc.Name()); err != nil {
		return nil, err
	}
	rendered, err := doc.Render()
	if err != nil {
		return nil, err
	}
	cm, err := doc.ConfigMap(o.store.Namespace())
	if err != nil {
		return nil, err
	}
	out := &AddBackendOutput{DryRun: in.DryRun, Document: string(rendered), ConfigMap: ConfigMapRef{Namespace: cm.Namespace, Name: cm.Name, Labels: cm.Labels}}
	if in.DryRun {
		return out, nil
	}
	if out.Created, err = o.store.Apply(ctx, doc); err != nil {
		return nil, err
	}
	out.Registered = registry.WaitFor(ctx, o.svc, doc.Name(), true, registrationWait)
	if !out.Registered {
		// Refused when it was read (a remote target without downstream
		// OAuth, the daemonset inventory there): the answer says why. A
		// registered document edited into a refusal is dropped and reported
		// by the registry in one step; list_serving_backends shows it.
		for _, d := range o.svc.InvalidDocuments() {
			if d.ConfigMap == cm.Name {
				out.Error = "backend document is invalid"
			}
		}
	}
	if b, err := o.svc.Backend(ctx, string(doc.Name())); err == nil {
		out.Backend = &b
	}
	return out, nil
}

// documentFrom builds the backend document in describes, registered by
// source.
func documentFrom(in AddBackendInput, source string) (*backend.Document, error) {
	trim := strings.TrimSpace
	spec := backend.DocumentSpec{Kind: backend.Name(trim(in.Kind)), Source: source}
	if in.Host != nil {
		spec.Endpoint, spec.AgentEndpoint = trim(in.Host.Endpoint), trim(in.Host.AgentEndpoint)
	}
	if k := in.KServe; k != nil {
		if spec.Kind != backend.NameKServe {
			return nil, fmt.Errorf("%w: kserve is for kind kserve, not %s", backend.ErrInvalid, spec.Kind)
		}
		if t := k.HuggingFaceTokenSecretRef; t != nil && trim(t.Name) != "" {
			spec.Credentials = &backend.CredentialsRef{SecretRef: backend.SecretKeyRef{Name: trim(t.Name), Key: trim(t.Key)}}
		}
		spec.KServe = &backend.KServeSpec{Target: backend.Target{
			Cluster:          trim(k.Cluster),
			Organization:     trim(k.ClusterOrganization),
			APIServer:        trim(k.APIServer),
			CABundle:         trim(k.CABundle),
			ServingNamespace: trim(k.ServingNamespace),
		}}
		if d := k.Discovery; d != nil {
			spec.KServe.Discovery = backend.DiscoveryRef{Namespace: trim(d.Namespace), Name: trim(d.Name)}
		}
		if p := k.GPUPool; p != nil {
			pool, err := gpuPoolFrom(trim(p.Taint), p.NodeSelector)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", backend.ErrInvalid, err)
			}
			spec.KServe.GPUPool = pool
		}
	} else if spec.Kind == backend.NameKServe {
		spec.KServe = &backend.KServeSpec{}
	}
	doc := backend.NewDocument(spec)
	if name := trim(in.Name); name != "" {
		doc.Metadata.Name = name
	}
	if err := doc.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", backend.ErrInvalid, err)
	}
	return doc, nil
}

// RemoveBackendInput is remove_serving_backend's input. On REST the name is the
// path segment and the other members are query parameters.
type RemoveBackendInput struct {
	Name   string `json:"name,omitempty" path:"name" doc:"Backend name as list_serving_backends shows it (kserve, kserve-<cluster>, ollama, ...); required unless kind is given"`
	Kind   string `json:"kind,omitempty" query:"kind" doc:"Backend kind, the name of a backend registered under its kind (ollama|lmstudio|lemonade|kserve)"`
	DryRun bool   `json:"dryRun,omitempty" query:"dryRun" doc:"Report the ConfigMap and ModelConfigs that would be removed (default false)"`
	Mode   string `json:"mode,omitempty" query:"mode" enum:"apply,commit" doc:"apply (default): delete as you. commit is not available yet"`
}

// RemoveBackendOutput is remove_serving_backend's answer. A dry run reports the
// model references whose ModelConfigs would go (modelConfigs) and what
// blocks the removal (blockedBy, error); a removal the ModelConfigs unwired,
// whether the document was removed and whether the backend deregistered in
// time.
type RemoveBackendOutput struct {
	DryRun       bool                          `json:"dryRun"`
	ConfigMap    ConfigMapRef                  `json:"configMap"`
	ModelConfigs []string                      `json:"modelConfigs,omitempty"`
	BlockedBy    []service.BlockingModelConfig `json:"blockedBy,omitempty"`
	Error        string                        `json:"error,omitempty"`
	Unwired      []string                      `json:"unwired,omitempty"`
	Removed      bool                          `json:"removed"`
	Deregistered bool                          `json:"deregistered"`
}

func (o *operations) removeBackend(ctx context.Context, in RemoveBackendInput) (*RemoveBackendOutput, error) {
	if err := refuseCommit(in.Mode, ToolRemoveServingBackend, noCommitBackends); err != nil {
		return nil, err
	}
	name := backend.Name(strings.TrimSpace(in.Name))
	if name == "" {
		name = backend.Name(strings.TrimSpace(in.Kind))
	}
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", backend.ErrInvalid)
	}
	if src, has := o.svc.Has(name); has && src == backend.SourceStatic {
		return nil, fmt.Errorf("%w: backend %s is configured statically by the chart values (--backends) and cannot be removed here", backend.ErrConflict, name)
	}
	if o.store == nil {
		return nil, o.noStore()
	}
	out := &RemoveBackendOutput{DryRun: in.DryRun, ConfigMap: ConfigMapRef{Namespace: o.store.Namespace(), Name: backend.DocumentName(name)}}
	// Before the ModelConfigs go: Remove refuses too, but after the unwiring.
	if err := o.store.RefuseOtherManager(ctx, name); err != nil {
		return nil, err
	}
	if _, err := o.store.Get(ctx, name); err != nil {
		return nil, err
	}
	// A ModelConfig no model-manager deletes would outlive the backend and
	// point at nothing: the removal is refused before anything goes.
	plan, err := o.svc.PlanBackendRemoval(ctx, name)
	if err != nil {
		return nil, err
	}
	if in.DryRun {
		out.ModelConfigs, out.BlockedBy = plan.Unwires, plan.Blocking
		if len(plan.Blocking) > 0 {
			out.Error = plan.Err(name).Error()
		}
		return out, nil
	}
	if err := plan.Err(name); err != nil {
		return nil, err
	}
	if out.Unwired, err = o.svc.UnwireBackend(ctx, name); err != nil {
		return nil, err
	}
	if out.Removed, err = o.store.Remove(ctx, name); err != nil {
		return nil, err
	}
	if !out.Removed {
		return nil, fmt.Errorf("%w: no %s backend document in %s", backend.ErrNotFound, name, o.store.Namespace())
	}
	out.Deregistered = registry.WaitFor(ctx, o.svc, name, false, registrationWait)
	return out, nil
}
