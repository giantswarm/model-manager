package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/giantswarm/model-manager/internal/backend"
)

type legacyPullInput struct {
	Model   string `json:"model" doc:"Model reference to pull"`
	Backend string `json:"backend,omitempty" doc:"Backend to pull on; default: the first configured, as list_backends names it; optional with one backend"`
	Wire    *bool  `json:"wire,omitempty" doc:"Create a kagent ModelConfig when the pull completes (ollama, lemonade, lmstudio; default: the server's autoWire setting)"`
	Preset  string `json:"preset,omitempty" doc:"kserve: the serving preset the download is for, whose serving object mounts the cache; default: the one preset serving the model"`
	Node    string `json:"node,omitempty" doc:"kserve: node whose cache receives the download; default: the cache node or the node with the largest budget"`
	DryRun  bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: whether the model is there, on kserve the fit verdict and target node, and the ModelConfig it would wire"`
	Mode    string `json:"mode,omitempty" enum:"apply,commit" doc:"apply only: mode commit answers unsupported, naming what to do instead"`
}

type legacyDeleteInput struct {
	Model   string `json:"model" path:"name" doc:"Model reference"`
	Backend string `json:"backend,omitempty" query:"backend" doc:"Backend holding the model; without it the model is resolved across backends, as list_backends names it; optional with one backend"`
	Unwire  bool   `json:"unwire,omitempty" query:"unwire" default:"true" doc:"Also remove the ModelConfig (default true)"`
	DryRun  bool   `json:"dryRun,omitempty" query:"dryRun" doc:"Write nothing; return the plan: whether the model is loaded and the ModelConfig the delete would unwire, or the backend's refusal"`
	Mode    string `json:"mode,omitempty" query:"mode" enum:"apply,commit" doc:"apply only: mode commit answers unsupported, naming what to do instead"`
}

// UnmarshalJSON defaults unwire to true.
func (in *legacyDeleteInput) UnmarshalJSON(data []byte) error {
	type plain legacyDeleteInput
	decoded := plain{Unwire: true}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*in = legacyDeleteInput(decoded)
	return nil
}

type legacyStopDownloadInput struct {
	Model   string `json:"model" doc:"Repository (owner/name[:revision]) or preset name, as pull_model took it"`
	Backend string `json:"backend,omitempty" doc:"Backend running the download, as list_backends names it; optional with one backend"`
	Preset  string `json:"preset,omitempty" doc:"Only the download for this preset"`
	Node    string `json:"node,omitempty" doc:"Only the download to this node's cache; required when the model downloads to several"`
	UID     string `json:"uid,omitempty" doc:"Stop only the download Job with this uid (a job's object.uid)"`
	DryRun  bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan: the download Job it would delete, with the cluster checking your delete permission"`
}

// legacyAddBackendInput is add_backend's input: every member flat, and
// source, the provenance label the document records.
type legacyAddBackendInput struct {
	Kind                string `json:"kind" doc:"Backend kind: ollama|lmstudio|lemonade|kserve"`
	Name                string `json:"name,omitempty" doc:"Backend name (default: the kind); kserve also takes kserve-<cluster>, one backend per serving cluster"`
	Endpoint            string `json:"endpoint,omitempty" doc:"Host backend base URL as reached by model-manager (ollama, lmstudio, lemonade)"`
	AgentEndpoint       string `json:"agentEndpoint,omitempty" doc:"Host backend base URL as reached by agent pods (default: endpoint)"`
	Source              string `json:"source,omitempty" doc:"Who registers it: person (default) or cluster-manager"`
	CredentialsSecret   string `json:"credentialsSecret,omitempty" doc:"kserve: Secret in the serving namespace holding the Hugging Face token (optional)"`
	CredentialsKey      string `json:"credentialsKey,omitempty" doc:"Key in that Secret (default token)"`
	Cluster             string `json:"cluster,omitempty" doc:"kserve: target cluster name; local (default) is the cluster model-manager runs on"`
	Organization        string `json:"organization,omitempty" doc:"kserve: target organization, naming Secret org-<organization>/<cluster>-kubeconfig (none: no commit target; Flux-labelled objects not unloaded live)"`
	APIServer           string `json:"apiServer,omitempty" doc:"kserve: the target apiserver URL (required unless cluster is local)"`
	CABundle            string `json:"caBundle,omitempty" doc:"kserve: the target apiserver's CA bundle, PEM (required unless cluster is local)"`
	ServingNamespace    string `json:"servingNamespace,omitempty" doc:"kserve: the serving namespace on the target (required)"`
	DiscoveryNamespace  string `json:"discoveryNamespace,omitempty" doc:"kserve: namespace of the model-serving discovery ConfigMap (default: the serving namespace)"`
	DiscoveryName       string `json:"discoveryName,omitempty" doc:"kserve: name of the discovery ConfigMap (default agent-platform-model-serving)"`
	GPUPoolTaint        string `json:"gpuPoolTaint,omitempty" doc:"kserve: the GPU pool's taint, key[=value][:effect] (nvidia.com/gpu:NoSchedule); replaces the discovery ConfigMap's gpuPool.taint"`
	GPUPoolNodeSelector string `json:"gpuPoolNodeSelector,omitempty" doc:"kserve: the GPU pool's node labels, key=value[,key=value] (giantswarm.io/machine-pool=<cluster>-<pool>); replaces the discovery's gpuPool.nodeSelector"`
	DryRun              bool   `json:"dryRun,omitempty" doc:"Render the document and the ConfigMap without writing (default false)"`
	Mode                string `json:"mode,omitempty" enum:"apply,commit" doc:"apply (default): write the ConfigMap as you. commit is not available yet"`
}

func (in legacyAddBackendInput) servingBackend() (AddBackendInput, error) {
	out := AddBackendInput{Kind: in.Kind, Name: in.Name, DryRun: in.DryRun, Mode: in.Mode}
	if in.Endpoint != "" || in.AgentEndpoint != "" {
		out.Host = &HostBackendInput{Endpoint: in.Endpoint, AgentEndpoint: in.AgentEndpoint}
	}
	if strings.TrimSpace(in.Kind) != string(backend.NameKServe) {
		if strings.TrimSpace(in.CredentialsSecret) != "" {
			return out, fmt.Errorf("%w: credentialsSecret is supported only for KServe backends", backend.ErrInvalid)
		}
		return out, nil
	}
	k := &KServeInput{
		Cluster: in.Cluster, ClusterOrganization: in.Organization, APIServer: in.APIServer,
		CABundle: in.CABundle, ServingNamespace: in.ServingNamespace,
	}
	if in.CredentialsSecret != "" {
		k.HuggingFaceTokenSecretRef = &SecretKeyReferenceInput{Name: in.CredentialsSecret, Key: in.CredentialsKey}
	}
	if in.DiscoveryNamespace != "" || in.DiscoveryName != "" {
		k.Discovery = &DiscoveryInput{Namespace: in.DiscoveryNamespace, Name: in.DiscoveryName}
	}
	selector, err := parseSelector(in.GPUPoolNodeSelector)
	if err != nil {
		return out, err
	}
	if in.GPUPoolTaint != "" || selector != nil {
		k.GPUPool = &GPUPoolInput{Taint: in.GPUPoolTaint, NodeSelector: selector}
	}
	out.KServe = k
	return out, nil
}

// parseSelector reads key=value[,key=value]; nil when empty.
func parseSelector(selector string) (map[string]string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return nil, nil
	}
	out := map[string]string{}
	for pair := range strings.SplitSeq(selector, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("%w: gpuPoolNodeSelector: must be key=value[,key=value], got %q", backend.ErrInvalid, selector)
		}
		out[key] = value
	}
	return out, nil
}

// registerLegacyTools registers the deprecated tools that keep arguments of
// their own, with their replacement's annotations.
func (o *operations) registerLegacyTools(s *mcpserver.MCPServer) {
	legacy := func(name string) mcp.Tool {
		tool := s.GetTool(deprecatedTools[name]).Tool
		tool.Name = name
		tool.Description = deprecationNotice(deprecatedTools[name])
		return tool
	}
	addTool(o, s, legacy("list_models"), o.listModels)
	addTool(o, s, legacy("get_model"), o.getModel)
	addTool(o, s, legacy("pull_model"), o.legacyPullModel)
	addTool(o, s, legacy("delete_model"), o.legacyDeleteModel)
	addTool(o, s, legacy("stop_download"), o.legacyStopDownload)
	addTool(o, s, legacy("add_backend"), o.legacyAddBackend)
}

func (o *operations) legacyPullModel(ctx context.Context, in legacyPullInput) (*PullModelOutput, error) {
	return o.pullModel(ctx, PullModelInput{Model: in.Model, Backend: in.Backend, CreateModelConfig: in.Wire, Preset: in.Preset, Node: in.Node, DryRun: in.DryRun, Mode: in.Mode})
}

func (o *operations) legacyDeleteModel(ctx context.Context, in legacyDeleteInput) (*DeleteModelOutput, error) {
	return o.deleteModel(ctx, DeleteModelInput{Model: in.Model, Backend: in.Backend, DeleteModelConfig: in.Unwire, DryRun: in.DryRun, Mode: in.Mode})
}

func (o *operations) legacyStopDownload(ctx context.Context, in legacyStopDownloadInput) (*StopDownloadOutput, error) {
	return o.stopDownload(ctx, StopDownloadInput{Model: in.Model, Backend: in.Backend, Preset: in.Preset, Node: in.Node, DownloadJobUID: in.UID, DryRun: in.DryRun})
}

func (o *operations) legacyAddBackend(ctx context.Context, in legacyAddBackendInput) (*AddBackendOutput, error) {
	servingBackend, err := in.servingBackend()
	if err != nil {
		return nil, err
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = backend.SourcePerson
	}
	return o.registerBackend(ctx, servingBackend, source)
}
