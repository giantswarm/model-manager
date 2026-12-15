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

// The inputs of the deprecated tools whose replacement renamed or regrouped
// arguments: each keeps its old members and answers as its replacement.

// legacyPullInput is pull_model's input.
type legacyPullInput struct {
	PullModelInput
	Wire *bool `json:"wire,omitempty" doc:"Same as download_model's createModel"`
}

// legacyDeleteInput is delete_model's input.
type legacyDeleteInput struct {
	Model   string `json:"model" doc:"Model reference"`
	Backend string `json:"backend,omitempty" doc:"Backend holding the model, as list_serving_backends names it; optional with one backend"`
	Unwire  bool   `json:"unwire,omitempty" doc:"Same as delete_downloaded_model's deleteModels (default true)"`
	DryRun  bool   `json:"dryRun,omitempty" doc:"Write nothing; return the plan"`
	Mode    string `json:"mode,omitempty" enum:"apply,commit" doc:"apply only"`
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

// legacyStopDownloadInput is stop_download's input.
type legacyStopDownloadInput struct {
	StopDownloadInput
	UID string `json:"uid,omitempty" doc:"Same as stop_model_download's downloadId"`
}

// legacyAddBackendInput is add_backend's input: every member flat, and
// source, the provenance label the document records.
type legacyAddBackendInput struct {
	Kind                string `json:"kind" doc:"Backend kind: ollama|lmstudio|lemonade|kserve"`
	Name                string `json:"name,omitempty" doc:"Backend name (default: the kind)"`
	Endpoint            string `json:"endpoint,omitempty" doc:"Same as add_serving_backend's host.endpoint"`
	AgentEndpoint       string `json:"agentEndpoint,omitempty" doc:"Same as host.agentEndpoint"`
	Source              string `json:"source,omitempty" doc:"Who registers it: person (default) or cluster-manager"`
	CredentialsSecret   string `json:"credentialsSecret,omitempty" doc:"Same as kserve.huggingFaceToken.secret"`
	CredentialsKey      string `json:"credentialsKey,omitempty" doc:"Same as kserve.huggingFaceToken.key"`
	Cluster             string `json:"cluster,omitempty" doc:"Same as kserve.cluster"`
	Organization        string `json:"organization,omitempty" doc:"Same as kserve.clusterOrganization"`
	APIServer           string `json:"apiServer,omitempty" doc:"Same as kserve.apiServer"`
	CABundle            string `json:"caBundle,omitempty" doc:"Same as kserve.caBundle"`
	ServingNamespace    string `json:"servingNamespace,omitempty" doc:"Same as kserve.servingNamespace"`
	DiscoveryNamespace  string `json:"discoveryNamespace,omitempty" doc:"Same as kserve.discovery.namespace"`
	DiscoveryName       string `json:"discoveryName,omitempty" doc:"Same as kserve.discovery.name"`
	GPUPoolTaint        string `json:"gpuPoolTaint,omitempty" doc:"Same as kserve.gpuPool.taint"`
	GPUPoolNodeSelector string `json:"gpuPoolNodeSelector,omitempty" doc:"Same as kserve.gpuPool.nodeSelector, as key=value[,key=value]"`
	DryRun              bool   `json:"dryRun,omitempty" doc:"Render without writing"`
	Mode                string `json:"mode,omitempty" enum:"apply,commit" doc:"apply only"`
}

// current is in as add_serving_backend takes it.
func (in legacyAddBackendInput) current() (AddBackendInput, error) {
	out := AddBackendInput{Kind: in.Kind, Name: in.Name, DryRun: in.DryRun, Mode: in.Mode}
	if in.Endpoint != "" || in.AgentEndpoint != "" {
		out.Host = &HostBackendInput{Endpoint: in.Endpoint, AgentEndpoint: in.AgentEndpoint}
	}
	if strings.TrimSpace(in.Kind) != string(backend.NameKServe) {
		return out, nil
	}
	k := &KServeInput{
		Cluster: in.Cluster, ClusterOrganization: in.Organization, APIServer: in.APIServer,
		CABundle: in.CABundle, ServingNamespace: in.ServingNamespace,
	}
	if in.CredentialsSecret != "" {
		k.HuggingFaceToken = &SecretKeyInput{Secret: in.CredentialsSecret, Key: in.CredentialsKey}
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
	for _, pair := range strings.Split(selector, ",") {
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
	addTool(s, legacy("pull_model"), func(ctx context.Context, in legacyPullInput) (*PullModelOutput, error) {
		if in.Wire != nil && in.CreateModel == nil {
			in.CreateModel = in.Wire
		}
		return o.pullModel(ctx, in.PullModelInput)
	})
	addTool(s, legacy("delete_model"), func(ctx context.Context, in legacyDeleteInput) (*DeleteModelOutput, error) {
		return o.deleteModel(ctx, DeleteModelInput{Model: in.Model, Backend: in.Backend, DeleteModels: in.Unwire, DryRun: in.DryRun, Mode: in.Mode})
	})
	addTool(s, legacy("stop_download"), func(ctx context.Context, in legacyStopDownloadInput) (*StopDownloadOutput, error) {
		if in.DownloadID == "" {
			in.DownloadID = in.UID
		}
		return o.stopDownload(ctx, in.StopDownloadInput)
	})
	addTool(s, legacy("add_backend"), func(ctx context.Context, in legacyAddBackendInput) (*AddBackendOutput, error) {
		current, err := in.current()
		if err != nil {
			return nil, err
		}
		source := strings.TrimSpace(in.Source)
		if source == "" {
			source = backend.SourcePerson
		}
		return o.registerBackend(ctx, current, source)
	})
}
