package kserve

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/backend"
)

var agentgatewayModelGVR = schema.GroupVersionResource{Group: "agentgateway.dev", Version: "v1alpha1", Resource: "agentgatewaymodels"}

const (
	kindAgentgatewayModel = "AgentgatewayModel"
	// servingAnnotation names the LLMInferenceService an AgentgatewayModel
	// puts on the endpoint; specHashAnnotation the digest of the spec the
	// driver wrote, so a sync rewrites an object only when its spec changed.
	servingAnnotation    = "model-manager.giantswarm.io/llminferenceservice"
	servingUIDAnnotation = "model-manager.giantswarm.io/llminferenceservice-uid"
	specHashAnnotation   = "model-manager.giantswarm.io/spec-hash"
)

const (
	// LLMEndpointLabel marks the platform's LLM endpoint document (value
	// "true"): a ConfigMap in model-manager's own namespace the platform
	// release renders with llmRouting on, whose llmEndpointKey holds an
	// LLMEndpoint. It is the platform's, not a serving slice's: a GPU node
	// pool's slice is a release of its own, and the endpoint's data plane
	// reaches the models of its own cluster only.
	LLMEndpointLabel    = "agent-platform.giantswarm.io/llm-endpoint"
	llmEndpointSelector = LLMEndpointLabel + "=true"
	llmEndpointKey      = "llm-endpoint.yaml"
	llmEndpointKind     = "LLMEndpoint"
)

// llmEndpointDoc is the LLMEndpoint document (docs/backends.md).
type llmEndpointDoc struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		// ParentRefs are the Gateway API parents every served model's
		// AgentgatewayModels attach to: the LLM listener, and the external
		// route when the installation publishes the endpoint.
		ParentRefs []map[string]any `json:"parentRefs"`
		// Endpoint is the listener's in-cluster URL.
		Endpoint string `json:"endpoint"`
		// ExternalEndpoint is the endpoint's public URL, when published.
		ExternalEndpoint string `json:"externalEndpoint"`
	} `json:"spec"`
}

// readLLMEndpoint reads the LLM endpoint document from model-manager's own
// namespace with the ServiceAccount's client (the platform's configuration,
// not per-caller data): nil when there is none, when the namespace is unknown,
// or when the backend serves another cluster — the endpoint's data plane
// reaches the models of its own cluster only. Several documents, or one that
// does not parse, are an error: nothing goes on the endpoint.
func (c *config) readLLMEndpoint(ctx context.Context) (*llmEndpoint, error) {
	o := c.opts
	if o.LLMEndpointNamespace == "" || o.Clientset == nil || o.Target.Identity() != nil {
		return nil, nil
	}
	list, err := o.Clientset.CoreV1().ConfigMaps(o.LLMEndpointNamespace).List(ctx, metav1.ListOptions{LabelSelector: llmEndpointSelector})
	if err != nil {
		return nil, fmt.Errorf("list LLM endpoint documents in %s: %w", o.LLMEndpointNamespace, err)
	}
	switch n := len(list.Items); n {
	case 0:
		return nil, nil
	case 1:
	default:
		names := make([]string, 0, n)
		for _, cm := range list.Items {
			names = append(names, cm.Name)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("%d LLM endpoint documents in %s (%s): exactly one is read", n, o.LLMEndpointNamespace, strings.Join(names, ", "))
	}
	cm := list.Items[0]
	raw, ok := cm.Data[llmEndpointKey]
	if !ok {
		return nil, fmt.Errorf("LLM endpoint document %s/%s has no %s key", cm.Namespace, cm.Name, llmEndpointKey)
	}
	var doc llmEndpointDoc
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("parse LLM endpoint document %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	if doc.Kind != llmEndpointKind {
		return nil, fmt.Errorf("LLM endpoint document %s/%s: kind %q, want %s", cm.Namespace, cm.Name, doc.Kind, llmEndpointKind)
	}
	ep, err := newLLMEndpoint(doc.Spec.ParentRefs, doc.Spec.Endpoint, doc.Spec.ExternalEndpoint, cm.Namespace)
	if err != nil {
		return nil, fmt.Errorf("LLM endpoint document %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return ep, nil
}

type llmEndpoint struct {
	ParentRefs []map[string]any
	Namespace  string
	Endpoint   string
	External   string
}

func (ep *llmEndpoint) clientURL() string {
	if ep.External != "" {
		return ep.External
	}
	return ep.Endpoint
}

// newLLMEndpoint validates the document's spec; a parent without a namespace
// is in the document's.
func newLLMEndpoint(parentRefs []map[string]any, endpoint, external, defaultNamespace string) (*llmEndpoint, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if len(parentRefs) == 0 || endpoint == "" {
		return nil, errors.New("no parentRefs or no endpoint")
	}
	ep := &llmEndpoint{Endpoint: endpoint, External: strings.TrimRight(strings.TrimSpace(external), "/")}
	for i, ref := range parentRefs {
		name, _ := ref["name"].(string)
		if name == "" {
			return nil, fmt.Errorf("parentRefs[%d] names no parent", i)
		}
		ns, _ := ref["namespace"].(string)
		if ns == "" {
			ns = defaultNamespace
		}
		if i == 0 {
			ep.Namespace = ns
		} else if ns != ep.Namespace {
			return nil, fmt.Errorf("parentRefs[%d] is in namespace %s, not %s: an AgentgatewayModel attaches to parents of its own namespace", i, ns, ep.Namespace)
		}
		ep.ParentRefs = append(ep.ParentRefs, ref)
	}
	return ep, nil
}

func (sv served) publicModelName() string {
	if !sv.manageable() {
		return ""
	}
	return sv.Preset
}

func workloadModelName(public string) string { return public + "-workload" }

// The public virtual model rewrites the preset name to the workload's served model ID.
func composeGatewayModels(model served, endpoint *llmEndpoint) []*unstructured.Unstructured {
	formats := make([]any, 0, len(model.API.Interfaces))
	for _, apiInterface := range model.API.Interfaces {
		formats = append(formats, map[string]any{"type": apiInterface.Type})
	}
	parentRefs := make([]any, 0, len(endpoint.ParentRefs))
	for _, parentRef := range endpoint.ParentRefs {
		parentRefs = append(parentRefs, parentRef)
	}
	concreteModel := map[string]any{
		"parentRefs": parentRefs,
		"match":      map[string]any{requestModelField: model.Model},
		"visibility": "Internal",
		"provider":   "Custom",
		// The upstream path is the baseURL's path plus the format's suffix:
		// /v1 makes /v1/chat/completions, /v1/messages, ...
		"baseURL": workloadURL(model.Name, model.Namespace) + "/v1",
		"custom":  map[string]any{"formats": formats},
		"policies": map[string]any{"headers": map[string]any{"request": map[string]any{
			"remove": []any{"authorization", "x-api-key", "api-key"},
		}}},
	}
	virtualModel := map[string]any{
		"parentRefs": parentRefs,
		"virtualModel": map[string]any{"weighted": map[string]any{"targets": []any{
			map[string]any{"modelRef": map[string]any{"name": workloadModelName(model.Preset)}},
		}}},
	}
	return []*unstructured.Unstructured{
		gatewayModelObject(model, endpoint, model.Preset, virtualModel),
		gatewayModelObject(model, endpoint, workloadModelName(model.Preset), concreteModel),
	}
}

func gatewayModelObject(sv served, ep *llmEndpoint, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": agentgatewayModelGVR.GroupVersion().String(),
		"kind":       kindAgentgatewayModel,
		"metadata": map[string]any{
			"name":      name,
			"namespace": ep.Namespace,
			"labels": map[string]any{
				ManagedByLabel: ManagedByValue,
				BackendLabel:   "kserve",
				PresetLabel:    sv.Preset,
			},
			"annotations": map[string]any{
				ModelAnnotation:      sv.Model,
				servingAnnotation:    sv.Namespace + "/" + sv.Name,
				servingUIDAnnotation: sv.UID,
				specHashAnnotation:   specHash(spec),
			},
		},
		"spec": spec,
	}}
}

// specHash is a short digest of a spec (encoding/json sorts map keys).
func specHash(spec map[string]any) string {
	raw, _ := json.Marshal(spec)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

var gatewayModelSelector = ManagedByLabel + "=" + ManagedByValue + "," + BackendLabel + "=kserve"

// Models retain their routes during restarts until their serving object is deleted.
func endpointReadinessReason(sv served) string {
	switch {
	case !sv.Ready:
		return "not on the LLM endpoint until the model is Ready"
	case !sv.API.read():
		return "not on the LLM endpoint until its server is read"
	case len(sv.API.Interfaces) == 0:
		return "not on the LLM endpoint: the server reports no API interfaces (" + sv.API.Reason + ")"
	case sv.API.Answer.At.IsZero() && sv.API.Answer.Skipped == "":
		return "the runtime has not passed its serving readiness probe"
	default:
		return ""
	}
}

func (b *Backend) observeGatewayModels(ctx context.Context, s settings, list []served) {
	if s.LLMEndpoint == nil || len(list) == 0 {
		return
	}
	resources := b.dyn.Resource(agentgatewayModelGVR).Namespace(s.LLMEndpoint.Namespace)
	existing, err := resources.List(ctx, metav1.ListOptions{LabelSelector: gatewayModelSelector})
	routes := map[string]*unstructured.Unstructured{}
	if err == nil {
		for i := range existing.Items {
			object := &existing.Items[i]
			if object.GetDeletionTimestamp() == nil {
				routes[object.GetName()] = object
			}
		}
	}
	for i := range list {
		sv := &list[i]
		name := sv.publicModelName()
		switch {
		case sv.Deleting:
		case name == "":
			sv.EndpointReason = "not on the LLM endpoint: the serving object was not created from a serving preset, whose name would be the public one"
		case gatewayModelFor(routes[name], *sv) && gatewayModelFor(routes[workloadModelName(name)], *sv):
			sv.OnEndpoint = gatewayModelAccepted(routes[name], s.LLMEndpoint) && gatewayModelAccepted(routes[workloadModelName(name)], s.LLMEndpoint)
			if !sv.OnEndpoint {
				sv.EndpointReason = "waiting for the gateway to accept both model routes and resolve their references"
			}
		case err != nil:
			sv.EndpointReason = "could not read the LLM endpoint routes"
		default:
			sv.EndpointReason = endpointReadinessReason(*sv)
			if sv.EndpointReason == "" {
				sv.EndpointReason = "not on the LLM endpoint: the serving routes have not been published"
			}
		}
	}
}

func gatewayModelFor(object *unstructured.Unstructured, model served) bool {
	if object == nil {
		return false
	}
	annotations := object.GetAnnotations()
	return annotations[servingAnnotation] == model.Namespace+"/"+model.Name &&
		annotations[servingUIDAnnotation] == model.UID
}

func gatewayModelAccepted(object *unstructured.Unstructured, endpoint *llmEndpoint) bool {
	var status struct {
		Parents []struct {
			ParentRef  map[string]any     `json:"parentRef"`
			Conditions []metav1.Condition `json:"conditions"`
		} `json:"parents"`
	}
	raw, found, err := unstructured.NestedMap(object.Object, "status")
	if err != nil || !found || runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &status) != nil {
		return false
	}
	for _, expected := range endpoint.ParentRefs {
		accepted := false
		for _, parent := range status.Parents {
			if !sameGatewayParent(parent.ParentRef, expected, endpoint.Namespace) {
				continue
			}
			conditions := map[string]bool{}
			for _, condition := range parent.Conditions {
				conditions[condition.Type] = condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == object.GetGeneration()
			}
			if conditions["Accepted"] && conditions["ResolvedRefs"] {
				accepted = true
				break
			}
		}
		if !accepted {
			return false
		}
	}
	return true
}

func sameGatewayParent(a, b map[string]any, namespace string) bool {
	for key, fallback := range map[string]string{"group": "gateway.networking.k8s.io", "kind": "Gateway", "namespace": namespace, "name": "", "sectionName": ""} {
		left, _ := a[key].(string)
		right, _ := b[key].(string)
		if cmp.Or(left, fallback) != cmp.Or(right, fallback) {
			return false
		}
	}
	return fmt.Sprint(a["port"]) == fmt.Sprint(b["port"])
}

func (b *Backend) syncGatewayModels(ctx context.Context, s settings, list []served) error {
	ep := s.LLMEndpoint
	if ep == nil {
		return nil
	}
	desired := map[string][]*unstructured.Unstructured{}
	present := map[string]served{}
	for _, sv := range list {
		name := sv.publicModelName()
		if sv.Deleting || name == "" {
			continue
		}
		present[name] = sv
		if endpointReadinessReason(sv) == "" {
			desired[name] = composeGatewayModels(sv, ep)
		}
	}
	return b.applyGatewayModels(ctx, ep, s.Namespace, desired, present)
}

// applyGatewayModels creates, updates and deletes the driver's
// AgentgatewayModels so they are desired, plus the existing ones whose
// serving object is still present. desired and present are keyed by public
// name (the preset); an object belongs to the public name of its preset label.
func (b *Backend) applyGatewayModels(ctx context.Context, ep *llmEndpoint, namespace string, desired map[string][]*unstructured.Unstructured, present map[string]served) error {
	res := b.dyn.Resource(agentgatewayModelGVR).Namespace(ep.Namespace)
	existing, err := res.List(ctx, metav1.ListOptions{LabelSelector: gatewayModelSelector})
	if err != nil {
		return fmt.Errorf("list gateway models in %s: %w", ep.Namespace, err)
	}
	have := map[string]*unstructured.Unstructured{}
	for i := range existing.Items {
		have[existing.Items[i].GetName()] = &existing.Items[i]
	}
	wanted := map[string]bool{}
	var failures []error
	for public, objs := range desired {
		for _, obj := range objs {
			wanted[obj.GetName()] = true
		}
		created := false
		for _, obj := range objs {
			name := obj.GetName()
			cur, ok := have[name]
			switch {
			case !ok:
				_, err = res.Create(ctx, obj, metav1.CreateOptions{FieldManager: ManagedByValue})
				created = true
			case cur.GetAnnotations()[servingAnnotation] != obj.GetAnnotations()[servingAnnotation]:
				err = fmt.Errorf("%w: gateway model %s belongs to another serving object", backend.ErrConflict, name)
			case cur.GetAnnotations()[specHashAnnotation] != obj.GetAnnotations()[specHashAnnotation] ||
				cur.GetAnnotations()[servingUIDAnnotation] != obj.GetAnnotations()[servingUIDAnnotation]:
				obj.SetResourceVersion(cur.GetResourceVersion())
				_, err = res.Update(ctx, obj, metav1.UpdateOptions{FieldManager: ManagedByValue})
			default:
				err = nil
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("publish gateway model %s/%s: %w", ep.Namespace, name, err))
				created = false
				break
			}
		}
		if created {
			b.log.InfoContext(ctx, "gateway model resources created", "name", public, "namespace", ep.Namespace)
		}
	}
	for name, cur := range have {
		ownerNamespace, _, _ := strings.Cut(cur.GetAnnotations()[servingAnnotation], "/")
		if ownerNamespace != namespace {
			continue
		}
		public := cur.GetLabels()[PresetLabel]
		model, remains := present[public]
		switch {
		case wanted[name]:
		case remains && (gatewayModelFor(cur, model) || cur.GetAnnotations()[servingUIDAnnotation] == ""):
		default:
			if err := b.deleteGatewayModelObject(ctx, ep, cur); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

// deleteGatewayModel takes a public name off the endpoint: its virtual and its
// concrete model; one that is not there is no error.
func (b *Backend) deleteGatewayModel(ctx context.Context, model served) error {
	ep, public := model.LLM, model.publicModelName()
	if ep == nil || public == "" {
		return nil
	}
	resources := b.dyn.Resource(agentgatewayModelGVR).Namespace(ep.Namespace)
	var failures []error
	for _, name := range []string{public, workloadModelName(public)} {
		object, err := resources.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			failures = append(failures, fmt.Errorf("read gateway model %s/%s: %w", ep.Namespace, name, err))
		case gatewayModelFor(object, model), object.GetAnnotations()[servingUIDAnnotation] == "" && object.GetAnnotations()[servingAnnotation] == model.Namespace+"/"+model.Name:
			failures = append(failures, b.deleteGatewayModelObject(ctx, ep, object))
		}
	}
	return errors.Join(failures...)
}

func (b *Backend) deleteGatewayModelObject(ctx context.Context, ep *llmEndpoint, object *unstructured.Unstructured) error {
	name, uid, version := object.GetName(), object.GetUID(), object.GetResourceVersion()
	err := b.dyn.Resource(agentgatewayModelGVR).Namespace(ep.Namespace).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %s/%s: %w", kindAgentgatewayModel, ep.Namespace, name, err)
	}
	if err == nil {
		b.log.InfoContext(ctx, "AgentgatewayModel taken off the LLM endpoint", "name", name, "namespace", ep.Namespace)
	}
	return nil
}
