package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/dryrun"
	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/manifest"
	"github.com/giantswarm/gitops-commit/provenance"
	"github.com/giantswarm/gitops-commit/target"
	fluxtarget "github.com/giantswarm/gitops-commit/target/flux"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/backend"
)

// Directory is the directory model-manager writes its files to, under the
// directory the owning Flux Kustomization builds from (gitops-commit's
// layout: its own kustomization.yaml, the parent's entry).
const Directory = "model-manager"

// fieldManager is the field manager of the dry run's server-side apply; it
// is the one model-manager's live writes use (kserve.ManagedByValue).
const fieldManager = "model-manager"

// The Flux objects commit mode follows to the repository that owns a
// namespace.
var (
	KustomizationGVR = fluxtarget.KustomizationGVR
	GitRepositoryGVR = fluxtarget.GitRepositoryGVR
	HelmReleaseGVR   = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	namespaceGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// ErrAuthRequired is a commit without the person's GitHub authorization, or
// with one GitHub no longer accepts; the message names the consent that gives one.
var ErrAuthRequired = errors.New("GitHub authorization required")

// ErrGrantRequired is a commit the person has not granted the GitHub App
// for: the call needs their grant of App, which muster keeps. The MCP answer
// names App so muster turns it into the App's sign-in. It is an
// ErrAuthRequired.
type ErrGrantRequired struct {
	// App is the provider App, by muster's name for it.
	App string
	// Reason says what the grant is for.
	Reason string
}

func (e *ErrGrantRequired) Error() string { return e.Reason }

func (e *ErrGrantRequired) Unwrap() error { return ErrAuthRequired }

// GitHubUserAccessToken is a GitHub App user access token for one commit,
// obtained through muster's broker, with the login GET /user answered for
// it. Commit mode opens the pull request with that token.
type GitHubUserAccessToken struct {
	Login string
	Token string
}

// GitHubUser fetches the person's GitHub App user access token for one
// commit.
type GitHubUser func(context.Context) (*GitHubUserAccessToken, error)

// Target is an explicit location for a commit: the repository (owner/name),
// its branch and the directory model-manager's directory goes under. Empty:
// the location follows from Flux provenance.
type Target struct {
	Repository string
	Branch     string
	Path       string
}

// Empty reports whether no field is set.
func (t Target) Empty() bool { return t.Repository == "" && t.Branch == "" && t.Path == "" }

// RemoteFor builds the remote from the person's App user token.
type RemoteFor func(token string) (Remote, error)

// Committer lands rendered objects in the repository that owns their
// namespace, as one pull request opened as the person.
type Committer struct {
	remote RemoteFor
	// user fetches the person's user access token per commit (nil: every
	// commit is refused); grantApp is muster's name for the provider App the
	// person granted.
	user      GitHubUser
	grantApp  string
	dyn       func(ctx context.Context) (dynamic.Interface, error)
	discovery func(ctx context.Context) (discovery.DiscoveryInterface, error)
	// own is model-manager's own client on its cluster, which reads the
	// Kustomizations of fluxNamespace and their GitRepositories
	// (WithOrganizationsFluxNamespace); nil, or fluxNamespace empty: none.
	own           dynamic.Interface
	fluxNamespace string
}

// NewCommitter builds a Committer; dyn and disc are the Kubernetes clients of
// the call on model-manager's own cluster (the caller's own under downstream
// OAuth): dyn reads the Flux objects, and both dry-run each part that lands
// there as the caller before the pull request. It commits once WithGitHubUser
// says how to fetch the person's user access token.
func NewCommitter(remote RemoteFor, dyn func(ctx context.Context) (dynamic.Interface, error), disc func(ctx context.Context) (discovery.DiscoveryInterface, error)) *Committer {
	return &Committer{remote: remote, dyn: dyn, discovery: disc}
}

// WithGitHubUser fetches the person's user access token on demand for
// every commit; app is muster's name for the provider App the grant is of,
// named in refusals.
func (c *Committer) WithGitHubUser(app string, user GitHubUser) *Committer {
	c.grantApp, c.user = app, user
	return c
}

// WithOrganizationsFluxNamespace has commit mode follow a namespace on
// model-manager's own cluster that carries no Flux labels, such as an
// organization namespace, to the one Kustomization of namespace whose
// spec.targetNamespace names it (gitops-commit's
// flux.WithKustomizationNamespaces). An organization's members may not read
// those Kustomizations, so own, model-manager's own client, reads them, and
// reads the Kustomization of namespace that an existing object's labels name
// where the caller's read is refused; its inventory still has to list the
// object. Every other read, and the dry run, stays the caller's. An empty
// namespace changes nothing.
func (c *Committer) WithOrganizationsFluxNamespace(own dynamic.Interface, namespace string) *Committer {
	c.own, c.fluxNamespace = own, namespace
	return c
}

// organizations reports whether r, a reader of the cluster a part lands on,
// is one that WithOrganizationsFluxNamespace applies to: model-manager's own
// cluster, with a Flux namespace and model-manager's own client.
func (c *Committer) organizations(r reader) bool {
	return c.own != nil && c.fluxNamespace != "" && r.kubeConfig == nil
}

// Result is the pull request a commit opened — or, dry run, would open —
// in the repository that owns the target: cluster-manager's commit answer.
type Result struct {
	PartResult
	// Also are the request's further parts, each in its own location — a
	// remote target's ModelConfig on model-manager's own cluster; a part in
	// another repository has its own pull request.
	Also []PartResult `json:"also,omitempty"`
}

// PartResult is one part of a commit at its location. A part has no further
// parts, which keeps the type non-recursive for schema generators.
type PartResult struct {
	Repository string `json:"repository"`
	Base       string `json:"base"`
	Directory  string `json:"directory"`
	// Kustomization is the Flux Kustomization (namespace/name) that lands the
	// files after the merge, Prune its spec.prune; empty for an explicit
	// target no Kustomization was found for.
	Kustomization string `json:"kustomization,omitempty"`
	Prune         bool   `json:"prune"`
	Branch        string `json:"branch"`
	Files         []File `json:"files"`
	// PullRequest is the URL of the pull request opened as the caller, empty
	// on a dry run and when nothing changes.
	PullRequest string `json:"pullRequest,omitempty"`
	Number      int    `json:"number,omitempty"`
	// Author is the GitHub login the pull request is opened as.
	Author string `json:"author,omitempty"`
	// Unavailable is, on a dry run, why the commit would be refused here: the
	// App's token does not reach the repository. Nothing is planned for it.
	Unavailable string `json:"unavailable,omitempty"`
	// LiveSteps are what the merge alone does not do on the installation.
	LiveSteps []string `json:"liveSteps,omitempty"`
	// Cluster is the remote cluster the files land on, empty for
	// model-manager's own.
	Cluster string `json:"cluster,omitempty"`
}

// File is one file of a commit. Content is shown on a dry run, never for a
// secret file.
type File struct {
	Path    string `json:"path"`
	Action  string `json:"action"`
	Content string `json:"content,omitempty"`
}

// Request is one commit: its first part (the objects written, all in
// Namespace, the objects removed, the object it changes as it exists — nil:
// a new one — and the remote cluster they land on), the explicit target of
// that part, the further parts, and the pull request's text.
type Request struct {
	Namespace string
	Write     []*unstructured.Unstructured
	Remove    []*unstructured.Unstructured
	// Existing is the object the first part changes or removes as it exists
	// on the cluster, nil for a new one: its Flux provenance gives the target.
	Existing *unstructured.Unstructured
	// Cluster is the remote cluster the first part lands on; nil is
	// model-manager's own.
	Cluster *Cluster
	// Target is the first part's explicit location; the further parts
	// follow their Flux provenance.
	Target Target
	// Also are the further parts: objects that land elsewhere — a remote
	// target's ModelConfig in the kagent namespace of model-manager's own
	// cluster.
	Also []Part
	// Verb and Subject make the branch (model-manager/<verb>-<subject>) and
	// the title; Summary opens the body; Tool names the tool in it.
	Verb, Subject, Summary, Tool string
	DryRun                       bool
	// RequireMatchingRemoval checks that each removed file defines exactly the object being removed.
	RequireMatchingRemoval bool
	// ModelWrite checks the source files of ModelConfigs in one GitOps location.
	ModelWrite *ModelWrite
}

// ModelWrite keeps an edit in Git based on the manifest at the planned revision.
// A nil Transform denotes a create, which requires a free path.
type ModelWrite struct {
	EncryptedKey *EncryptedModelKey
	Others       []*unstructured.Unstructured
	Transform    func(*unstructured.Unstructured) error
}

// Part is one location's share of a commit: the objects written (all in
// Namespace) and removed, the object it changes as it exists (nil: a new
// one), and the remote cluster they land on (nil: model-manager's own).
type Part struct {
	Namespace string
	Write     []*unstructured.Unstructured
	Remove    []*unstructured.Unstructured
	Existing  *unstructured.Unstructured
	Cluster   *Cluster
}

// Cluster is a remote cluster a part lands on, or an object lives on
// (ApplyingOn): its name, the kubeconfig
// Secret through which Flux applies to it, and the caller's client of it,
// which reads the namespace there. The Flux objects themselves are read on
// model-manager's own cluster, where Flux runs and applies to the remote one
// through spec.kubeConfig.
type Cluster struct {
	Name string
	// KubeConfig is the Secret, by namespace and name, that a Flux object on
	// model-manager's own cluster names in spec.kubeConfig.secretRef to apply
	// to this cluster: only such a Kustomization applies the part's objects
	// there. nil when model-manager cannot name it; then it finds no commit
	// target on the cluster, and ApplyingOn reports Kustomization labels there
	// unconfirmed.
	KubeConfig *types.NamespacedName
	Dynamic    func(ctx context.Context) (dynamic.Interface, error)
	// Discovery is the caller's discovery client of the cluster, which maps
	// the part's kinds for the dry run as the caller.
	Discovery func(ctx context.Context) (discovery.DiscoveryInterface, error)
}

// TargetRefusal is Commit's refusal of req over its commit target, which it
// decides from the clusters alone, before it reaches GitHub: it finds no
// commit target, or refuses the one it finds. nil where Commit goes on to
// fetch the person's GitHub authorization and plan the request. It needs no
// GitHub authorization.
func (c *Committer) TargetRefusal(ctx context.Context, req Request) error {
	_, err := c.locations(ctx, req)
	return err
}

// locations are the locations of the request's parts, in order (locate);
// the first refusal ends them.
func (c *Committer) locations(ctx context.Context, req Request) ([]location, error) {
	parts := req.parts()
	locs := make([]location, len(parts))
	for i, part := range parts {
		loc, err := c.locate(ctx, part, req.targetOf(i))
		if err != nil {
			return nil, err
		}
		locs[i] = loc
		if i == 0 && req.ModelWrite != nil {
			for _, object := range req.ModelWrite.Others {
				other, err := c.locate(ctx, Part{Namespace: part.Namespace, Existing: object, Cluster: part.Cluster}, Target{})
				if err != nil {
					return nil, err
				}
				if other.Location != loc.Location || other.kustomization != loc.kustomization {
					return nil, fmt.Errorf("%w: the default models must be changed in one GitOps source", backend.ErrGitOpsOwned)
				}
			}
		}
	}
	return locs, nil
}

// targetOf is the target the caller names for the request's i-th part: the
// first part's only.
func (r Request) targetOf(i int) Target {
	if i == 0 {
		return r.Target
	}
	return Target{}
}

// parts are the request's parts, the first one first.
func (r Request) parts() []Part {
	return append([]Part{{Namespace: r.Namespace, Write: r.Write, Remove: r.Remove, Existing: r.Existing, Cluster: r.Cluster}}, r.Also...)
}

// labelled is the Flux object the labels of the part's existing object name
// (OwnerOf), nil for a new object or one without them.
func (p Part) labelled() *Owner {
	if p.Existing == nil {
		return nil
	}
	return OwnerOf(p.Existing.GetLabels())
}

// location is where the commit goes and how Flux lands it.
type location struct {
	provenance.Location
	kustomization string
	prune         bool
	// owner is the Flux object that applies the part's existing object (nil:
	// none, or a new object), which inDirectory holds its file to.
	owner *Owner
}

func (l location) directory() layout.Directory {
	return layout.Directory{Location: l.Location, Name: Directory}
}

// planned is one part's plan: its location, the layout's plan and the
// answer it gets.
type planned struct {
	loc  location
	part Part
	plan *layout.Plan
	res  *PartResult
}

// Commit plans the request at the head of each repository's base branch and
// opens the pull requests as the caller (or, dry run, answers what it would
// open): one per repository the parts land in, each branch cut at the commit
// its plan read, so a change the base gets meanwhile is a conflict in the pull
// request and never overwritten. The refusals Commit decides itself come
// before anything is written, those of every part's commit target
// (TargetRefusal) before GitHub is reached; a repository the App's token does
// not reach is one, reported per part on a dry run. forge.Open handles the
// repositories in name order and refuses one (a file the commit adds that the
// base got meanwhile, a stale branch, a write GitHub refuses) after the pull
// requests of the repositories before it are open: the refusal is an
// *OpenedError naming them.
func (c *Committer) Commit(ctx context.Context, req Request) (*Result, error) {
	locs, err := c.locations(ctx, req)
	if err != nil {
		return nil, err
	}
	var gh *GitHubUserAccessToken
	if c.user != nil {
		if gh, err = c.user(ctx); err != nil {
			return nil, err
		}
	}
	if gh == nil || gh.Token == "" {
		return nil, fmt.Errorf("%w: commit mode opens the pull request with your GitHub authorization, and this call carries none", ErrAuthRequired)
	}
	var remote Remote
	branch := "model-manager/" + req.Verb + "-" + req.Subject
	var plans []planned
	reached := map[forge.Repository]bool{}
	heads := map[provenance.Location]string{}
	for i, part := range req.parts() {
		loc := locs[i]
		if remote == nil {
			if remote, err = c.remote(gh.Token); err != nil {
				return nil, c.commitError(err)
			}
		}
		ok, err := c.reachable(ctx, remote, reached, loc.Repository)
		if err != nil {
			return nil, err
		}
		if !ok {
			refusal := c.unreachable(loc, part)
			if !req.DryRun {
				return nil, refusal
			}
			plans = append(plans, planned{loc: loc, res: c.result(loc, part, branch, gh.Login, refusal)})
			continue
		}
		base, err := c.head(ctx, remote, heads, loc)
		if err != nil {
			return nil, err
		}
		p, err := c.plan(ctx, remote, loc, part, base, req)
		if err != nil {
			return nil, err
		}
		p.res.Branch, p.res.Author = branch, gh.Login
		for _, f := range p.plan.Files {
			if f.Action == layout.Missing {
				// A removal of a file the base does not carry (a placeholder
				// Secret that has no file): no change, so no file of the commit.
				continue
			}
			file := File{Path: f.Path, Action: string(f.Action)}
			if req.DryRun {
				file.Content = string(f.Content)
			}
			p.res.Files = append(p.res.Files, file)
		}
		plans = append(plans, p)
	}
	var changes []forge.Change
	for _, p := range plans {
		if p.plan != nil && p.plan.Changed() {
			if err := c.dryRunAsCaller(ctx, p); err != nil {
				return nil, err
			}
			changes = append(changes, p.plan.Change())
		}
	}
	if !req.DryRun && len(changes) > 0 {
		title := fmt.Sprintf("feat(model-manager): %s %s", req.Verb, req.Subject)
		prs, err := forge.Open(ctx, remote, forge.Request{Branch: branch, Title: title, Body: body(req, gh.Login, plans)}, changes)
		if err != nil {
			err = c.commitError(err)
			if len(prs) > 0 {
				err = &OpenedError{PullRequests: prs, Err: err}
			}
			return nil, err
		}
		for _, p := range plans {
			for _, pr := range prs {
				if pr.Repository.String() == p.res.Repository && p.plan != nil && p.plan.Changed() {
					p.res.PullRequest, p.res.Number = pr.URL, pr.Number
				}
			}
		}
	}
	out := &Result{PartResult: *plans[0].res}
	for _, p := range plans[1:] {
		out.Also = append(out.Also, *p.res)
	}
	return out, nil
}

// dryRunAsCaller asks the cluster p's part lands on whether it accepts, from
// the caller, what the merge changes there (gitops-commit's dryrun.Checker,
// dryRun=All, the call's clients): every object whose file the pull request
// adds or updates is server-side applied, and every object whose file it
// removes is deleted where the Kustomization prunes, so RBAC and admission
// decide as for the same writes in mode apply. A file the plan leaves
// unchanged, or a removal of a file the base does not carry, changes nothing
// on the cluster and is not checked. Flux applies the merge with its own
// identity; the check keeps it from doing for the caller what Kubernetes
// would refuse them. A refusal is backend.ErrForbidden naming each refused
// object.
func (c *Committer) dryRunAsCaller(ctx context.Context, p planned) error {
	dynFor, discFor := c.dyn, c.discovery
	if p.part.Cluster != nil {
		dynFor, discFor = p.part.Cluster.Dynamic, p.part.Cluster.Discovery
	}
	if dynFor == nil || discFor == nil {
		return fmt.Errorf("commit mode has no client to check the change as the caller on %s", p.part.on())
	}
	dyn, err := dynFor(ctx)
	if err != nil {
		return err
	}
	disc, err := discFor(ctx)
	if err != nil {
		return err
	}
	actions := make(map[string]layout.Action, len(p.plan.Files))
	for _, f := range p.plan.Files {
		actions[f.Path] = f.Action
	}
	dir := p.loc.directory()
	change := manifest.Change{Prune: p.loc.prune}
	for _, obj := range p.part.Write {
		if a := actions[fileOf(dir, obj)]; a == layout.Add || a == layout.Update {
			change.Apply = append(change.Apply, obj)
		}
	}
	for _, obj := range p.part.Remove {
		if actions[fileOf(dir, obj)] == layout.Remove {
			change.Remove = append(change.Remove, obj)
		}
	}
	err = dryrun.NewChecker(dyn, disc, fieldManager).Check(ctx, change)
	if errors.Is(err, dryrun.ErrRefused) {
		return fmt.Errorf("%w: %v: commit mode opens the pull request only for a change the cluster accepts from you", backend.ErrForbidden, err)
	}
	return err
}

// reachable reports whether the App's token reaches repo; reached caches
// the answer per repository.
func (c *Committer) reachable(ctx context.Context, remote Remote, reached map[forge.Repository]bool, repo forge.Repository) (bool, error) {
	if ok, seen := reached[repo]; seen {
		return ok, nil
	}
	ok, err := remote.CanReadRepository(ctx, repo)
	if err != nil {
		return false, c.commitError(err)
	}
	reached[repo] = ok
	return ok, nil
}

// head is the commit at the head of loc's branch, read once per repository
// and branch (heads caches it), so every part planned there reads one
// revision and its pull request's branch starts at it.
func (c *Committer) head(ctx context.Context, remote Remote, heads map[provenance.Location]string, loc location) (string, error) {
	key := provenance.Location{Repository: loc.Repository, Branch: loc.Branch}
	if sha, seen := heads[key]; seen {
		return sha, nil
	}
	sha, err := remote.Head(ctx, loc.Repository, loc.Branch)
	if err != nil {
		return "", c.commitError(err)
	}
	heads[key] = sha
	return sha, nil
}

// unreachable is the refusal of a part whose repository the App's token
// does not reach: the repository, which of the request's parts lands there,
// and the App to install on it.
func (c *Committer) unreachable(loc location, part Part) error {
	app := "model-manager's GitHub App"
	if c.grantApp != "" {
		app = "the GitHub App you granted in muster as " + c.grantApp + " (core_auth_login app=" + c.grantApp + ")"
	}
	return fmt.Errorf("%w: %s is not installed on %s, where the %s for %s go (GitHub answers 404 for a repository the App's token does not reach, or that you cannot see): an owner of %s installs the App on %s with contents and pull requests read and write, then call again",
		ErrRepositoryUnavailable, app, loc.Repository, part.what(), part.on(), loc.Repository.Owner, loc.Repository)
}

// result is a part's answer at its location, before its files; refusal, on a
// dry run, why the commit would be refused there.
func (c *Committer) result(loc location, part Part, branch, login string, refusal error) *PartResult {
	res := &PartResult{
		Repository: loc.Repository.String(), Base: loc.Branch, Directory: loc.directory().Path(),
		Kustomization: loc.kustomization, Prune: loc.prune, Branch: branch, Author: login,
	}
	if part.Cluster != nil {
		res.Cluster = part.Cluster.Name
	}
	if refusal != nil {
		res.Unavailable = refusal.Error()
	}
	return res
}

// plan is one part's layout plan at its location, read at base (a commit of
// the location's branch), after the refusals that read it.
func (c *Committer) plan(ctx context.Context, remote Remote, loc location, part Part, base string, request Request) (planned, error) {
	dir := loc.directory()
	if request.ModelWrite != nil {
		var err error
		part, err = c.planModelWrite(ctx, remote, loc, part, base, request.ModelWrite)
		if err != nil {
			return planned{}, err
		}
	}
	write, err := files(dir, part.Write)
	if err != nil {
		return planned{}, err
	}
	var remove []string
	for _, obj := range part.Remove {
		remove = append(remove, fileOf(dir, obj))
	}
	if request.ModelWrite == nil {
		if err := c.inDirectory(ctx, remote, loc, part, base, request.RequireMatchingRemoval); err != nil {
			return planned{}, err
		}
	}
	options := []layout.Option{layout.AtRevision(base)}
	if request.ModelWrite != nil && request.ModelWrite.EncryptedKey != nil {
		key := request.ModelWrite.EncryptedKey
		path, err := c.planModelKey(ctx, remote, loc, base, part.Namespace, key)
		if err != nil {
			return planned{}, err
		}
		write[path] = key.File
		options = append(options, layout.Encrypted(path))
	}
	plan, err := layout.Build(ctx, remote, dir, write, remove, options...)
	var secret *layout.SecretError
	if errors.As(err, &secret) {
		return planned{}, fmt.Errorf("%w: %s holds the placeholder API key, and %s: model-manager commits a Secret only encrypted for the repository's age recipients — pass apiKeySecret (an existing Secret) or apiKeyPassthrough, give the path an age creation rule, or use mode apply", backend.ErrInvalid, strings.Join(secret.Paths, ", "), secret.Reason)
	}
	if err != nil {
		return planned{}, c.commitError(err)
	}
	res := c.result(loc, part, "", "", nil)
	if len(part.Remove) > 0 && !loc.prune && loc.kustomization != "" {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux does not prune Kustomization %s (spec.prune false): after the merge the objects stay on the installation, dropped from the Kustomization's inventory — repeat the call in mode apply once the pull request has merged, and model-manager removes them live", loc.kustomization))
	}
	return planned{loc: loc, part: part, plan: plan, res: res}, nil
}

// inDirectory refuses a write on an object Flux applies from a file outside
// model-manager's directory (a second file would make the Kustomization's
// build fail on the duplicate), and a removal of an object that is not in
// the directory at all: written live, or left behind by a Kustomization that
// does not prune (kept) — either way removed live, in mode apply — or
// applied by Flux from another file, or carrying labels its Kustomization
// cannot confirm.
func (c *Committer) inDirectory(ctx context.Context, remote Remote, loc location, part Part, base string, requireMatchingRemoval bool) error {
	check := func(obj *unstructured.Unstructured, removal bool) error {
		p := fileOf(loc.directory(), obj)
		raw, err := remote.ReadFile(ctx, loc.Repository, base, p)
		switch {
		case err == nil && raw != nil:
			if removal && requireMatchingRemoval {
				if err := layout.CheckObjectFile(raw, obj); err != nil {
					return fmt.Errorf("%w: cannot remove %s: %v", backend.ErrConflict, p, err)
				}
			}
			return nil
		case err != nil && !errors.Is(err, forge.ErrFileNotFound):
			return c.commitError(err)
		case removal:
			return c.notInDirectory(ctx, loc, part, obj, p)
		case obj.GetKind() == part.firstKind() && loc.owner != nil:
			return fmt.Errorf("%w: %s %s/%s is applied from git by %s, but not from %s on %s: change it in the file it is written in", backend.ErrConflict, obj.GetKind(), obj.GetNamespace(), obj.GetName(), loc.owner, p, loc.Branch)
		}
		return nil
	}
	for _, obj := range part.Remove {
		if obj.GetKind() == "Secret" && !requireMatchingRemoval {
			continue // the placeholder follows its ModelConfig
		}
		if err := check(obj, true); err != nil {
			return err
		}
	}
	if len(part.Write) > 0 {
		return check(part.Write[0], false)
	}
	return nil
}

// notInDirectory is the refusal of a removal of obj, the part's object, whose
// file p is not in the location. Its way out is the one the other mode
// accepts. Left behind by a Kustomization that does not prune (kept), or
// applied by no Flux (ApplyingOn, mode apply's own check), it is removed in
// mode apply. An owner either Flux confirms keeps it in git: removed from the
// file it is written in, in the location's repository, or, for a
// Kustomization that Flux on the remote cluster itself runs, in the commit
// target that Flux follows, named as repository, branch and path where the
// call is elsewhere. Labels a Kustomization cannot confirm are retried. On a
// remote cluster whose kubeconfig Secret model-manager cannot name, it tells
// none of them: the way out is the target's organization, and mode apply for
// an object without Kustomization labels, which mode apply refuses there
// (ApplyingOn).
func (c *Committer) notInDirectory(ctx context.Context, loc location, part Part, obj *unstructured.Unstructured, p string) error {
	what := fmt.Sprintf("%s %s/%s", obj.GetKind(), obj.GetNamespace(), obj.GetName())
	if part.Cluster != nil && part.Cluster.KubeConfig == nil {
		way := "set the target's organization, or remove the object with mode apply if it was written live"
		if labelled := OwnerOf(obj.GetLabels()); labelled != nil && labelled.Kind == KindKustomization && labelled.Namespace != "" {
			way = "set the target's organization: mode apply refuses an object with Flux Kustomization labels there"
		}
		return fmt.Errorf("%w: %s is not in %s (no %s on %s), and %s, so it cannot tell whether Flux applies the object — %s", backend.ErrConflict, what, loc.Repository, p, loc.Branch, noKubeConfig(part.Cluster), way)
	}
	r, err := c.reader(ctx, part)
	if err != nil {
		return err
	}
	left, err := kept(ctx, r, obj)
	if err != nil {
		return err
	}
	if left != nil {
		return fmt.Errorf("%w: %s is no longer in git (no %s on %s), and %s does not prune it (spec.prune false, or kustomize.toolkit.fluxcd.io/prune: disabled on the object): its file's removal left the object on the installation, dropped from the Kustomization's inventory — repeat the call in mode apply, and model-manager removes it live", backend.ErrConflict, what, p, loc.Branch, left)
	}
	owner, onCluster, err := applyingOn(ctx, c.dyn, part.Cluster, obj, resolve)
	switch {
	case err != nil:
		return err
	case owner == nil:
		return fmt.Errorf("%w: %s is not in %s (no %s on %s): it was written live — remove it with mode apply", backend.ErrConflict, what, loc.Repository, p, loc.Branch)
	case owner.Kind == KindHelmRelease:
		return fmt.Errorf("%w: %s is rendered by %s: change the release's values in git", backend.ErrConflict, what, owner)
	case owner.Unconfirmed != "":
		return fmt.Errorf("%w: %s is not in %s (no %s on %s), and %s: call again once Flux applied that Kustomization", backend.ErrConflict, what, loc.Repository, p, loc.Branch, owner.Unconfirmed)
	case owner.Source != "":
		return fmt.Errorf("%w: %s: remove it from that source", backend.ErrConflict, nonGitSource(what, owner))
	case onCluster != nil && onCluster.noTarget != nil:
		return fmt.Errorf("%w: %s is applied by %s, which Flux on %s runs itself, and model-manager finds no commit target for it (%v): remove it from the file it is written in", backend.ErrConflict, what, owner, part.on(), onCluster.noTarget)
	case onCluster != nil && !samePath(onCluster.target.Location, loc.Location):
		t := onCluster.target
		return fmt.Errorf("%w: %s is applied by %s, which Flux on %s runs itself from repository %s, branch %s, path %q, not through a kubeconfig Secret on model-manager's cluster, so model-manager does not commit there unasked: pass that repository, branch and path", backend.ErrConflict, what, owner, part.on(), t.Repository, t.Branch, t.Directory)
	}
	return fmt.Errorf("%w: %s is applied from git by %s, but not from %s in %s on %s: remove it from the file it is written in", backend.ErrConflict, what, owner, p, loc.Repository, loc.Branch)
}

// firstKind is the kind of the object the part is about: its first.
func (p Part) firstKind() string {
	for _, list := range [][]*unstructured.Unstructured{p.Write, p.Remove} {
		if len(list) > 0 {
			return list[0].GetKind()
		}
	}
	return ""
}

// what names a part's files in a refusal after the kind they are about.
func (p Part) what() string {
	if kind := p.firstKind(); kind != "" {
		return kind + " files"
	}
	return "files"
}

// on names the cluster a part lands on in a refusal.
func (p Part) on() string {
	if p.Cluster == nil {
		return "model-manager's own cluster"
	}
	return "cluster " + p.Cluster.Name
}

// locate is a part's location: the one model-manager finds (find), where
// gitops-commit's Flux resolver follows the Flux provenance of the part's
// existing object, else of its namespace, on the cluster the part lands on.
// An object's Kustomization labels count only when its inventory lists the
// object, and on a remote cluster only when that Kustomization applies
// through the cluster's kubeconfig Secret. A target that the caller names
// takes its place only where model-manager finds none (foundNone). Where it
// finds one, the caller's target must be that same directory of that
// repository and branch, and the answer is the found target, with its
// Kustomization and prune; another is refused (namedConflict), so a caller
// never moves the files of what a Kustomization applies to another target.
// Labels of the part's existing object that their Kustomization does not
// apply find none too: a removal of that object follows its namespace only
// without a caller's target. A read that failed, a source that gives no
// commit target, and a write into the directory of a Kustomization that
// model-manager finds and that substitutes from ConfigMaps or Secrets
// (substitution) are errors whether the caller names a target or not. A
// target the caller names where model-manager finds none is not held to
// substitution: model-manager holds no Kustomization of it. The caller's
// target is checked before anything is read.
func (c *Committer) locate(ctx context.Context, part Part, target Target) (location, error) {
	labelled := part.labelled()
	if labelled != nil && labelled.Kind == KindHelmRelease {
		return location{}, fmt.Errorf("%w: the object is rendered by %s: change the release's values in git", backend.ErrConflict, labelled)
	}
	var named location
	if !target.Empty() {
		var err error
		if named, err = explicitLocation(target); err != nil {
			return location{}, err
		}
	}
	found, existing, err := c.find(ctx, part)
	switch {
	case target.Empty():
		return found, err
	case foundNone(err), err == nil && existing.notApplied != nil:
		// An owner whose labels are unconfirmed still holds the write to its
		// file: a second file would break the Kustomization's build.
		named.owner = existing.owner
		return named, nil
	case err != nil:
		return location{}, err
	case !samePath(found.Location, named.Location):
		return location{}, namedConflict(found, named)
	}
	return found, nil
}

// find is the location model-manager finds for a part on the cluster it
// lands on, the answer of a call that names no target, with the resolver's
// answer for the part's existing object: the directory of the Kustomization
// that lists that object (listedLocation), else the namespace's
// (namespaceLocation). An answer in which it finds none is a noTargetError,
// and so is a remote cluster whose kubeconfig Secret model-manager cannot
// name (reader).
func (c *Committer) find(ctx context.Context, part Part) (location, resolved, error) {
	r, err := c.reader(ctx, part)
	if err != nil {
		return location{}, resolved{}, err
	}
	var existing resolved
	if part.Existing != nil {
		if r, existing, err = c.resolveExisting(ctx, r, part.Existing); err != nil {
			return location{}, resolved{}, err
		}
	}
	var loc location
	switch {
	case existing.owner != nil:
		loc, err = listedLocation(ctx, r.flux, existing, part.Existing, part)
	case existing.notApplied != nil && len(part.Write) > 0:
		err = noTargetError{fmt.Errorf("%w: %v: %s %s/%s is not applied from git, whatever its labels say — change it with mode apply", backend.ErrConflict, existing.notApplied, part.Existing.GetKind(), part.Existing.GetNamespace(), part.Existing.GetName())}
	default:
		loc, err = c.namespaceLocation(ctx, r, part)
	}
	return loc, existing, err
}

// resolveExisting is resolve for obj, a part's existing object, with r, and
// the reader that answered. Where the caller may not read the Kustomization
// that obj's labels name, or its GitRepository, and that Kustomization is in
// the organizations' Flux namespace (WithOrganizationsFluxNamespace),
// model-manager's own client reads them instead.
func (c *Committer) resolveExisting(ctx context.Context, r reader, obj *unstructured.Unstructured) (reader, resolved, error) {
	res, err := resolve(ctx, r, obj)
	refused := errors.Is(err, backend.ErrForbidden) || (err == nil && errors.Is(res.noTarget, backend.ErrForbidden))
	if !refused || !c.organizations(r) {
		return r, res, err
	}
	labelled := OwnerOf(obj.GetLabels())
	if labelled == nil || labelled.Kind != KindKustomization || labelled.Namespace != c.fluxNamespace {
		return r, res, err
	}
	own := localReader(c.own)
	res, err = resolve(ctx, own, obj)
	return own, res, err
}

// reader is the Flux provenance reader of the cluster the part lands on
// (readerOn). On a remote cluster model-manager finds no target when it
// cannot name the kubeconfig Secret through which Flux applies there.
func (c *Committer) reader(ctx context.Context, part Part) (reader, error) {
	r, err := readerOn(ctx, c.dyn, part.Cluster)
	if errors.Is(err, errNoKubeConfig) {
		return reader{}, noTargetError{fmt.Errorf("%w: %s: commit mode needs the repository — pass repository, branch and path", backend.ErrInvalid, noKubeConfig(part.Cluster))}
	}
	return r, err
}

// noKubeConfig says why model-manager cannot hold the objects on the remote
// cluster to the Flux objects that apply there: it cannot name the cluster's
// kubeconfig Secret.
func noKubeConfig(cluster *Cluster) string {
	return fmt.Sprintf("model-manager cannot name the kubeconfig Secret through which Flux applies to cluster %s, as the kserve backend's target names no organization (spec.kserve.target.organization)", cluster.Name)
}

// noTargetError is an answer in which model-manager finds no commit target
// of its own for a part, so that a target the caller names takes its place
// (locate): an object whose labels no Kustomization lists, labels a
// Kustomization cannot confirm, a Kustomization whose targetNamespace would
// move the part's objects, a namespace no Kustomization applies, or that the
// caller cannot read, and a namespace whose Kustomization's source gives no
// commit target. The answer is the wrapped error's.
type noTargetError struct{ error }

func (e noTargetError) Unwrap() error { return e.error }

// foundNone reports whether err is an answer in which model-manager finds no
// commit target of its own (noTargetError).
func foundNone(err error) bool {
	var none noTargetError
	return errors.As(err, &none)
}

// samePath reports whether a and b are the same directory of the same
// repository and branch, the repository compared without case.
func samePath(a, b provenance.Location) bool {
	return strings.EqualFold(a.Repository.String(), b.Repository.String()) && a.Branch == b.Branch && a.Directory == b.Directory
}

// namedConflict refuses named, the target the caller names, where
// model-manager finds found, another one (locate). It names the found target
// as repository, branch and path, the arguments that name it, and the
// Kustomization that applies it.
func namedConflict(found, named location) error {
	return fmt.Errorf("%w: model-manager finds the commit target of this write itself: repository %s, branch %s, path %q, which the Flux Kustomization %s applies. It takes a target that you name only where it finds none, and yours (repository %s, branch %s, path %q) is another: leave repository, branch and path out, or name that target; nothing was written", backend.ErrConflict, found.Repository, found.Branch, found.Directory, found.kustomization, named.Repository, named.Branch, named.Directory)
}

// explicitLocation is the target the caller names.
func explicitLocation(target Target) (location, error) {
	if target.Repository == "" || target.Branch == "" {
		return location{}, fmt.Errorf("%w: an explicit commit target needs repository (owner/name) and branch; path defaults to the repository root", backend.ErrInvalid)
	}
	loc, err := provenance.Explicit(target.Repository, target.Branch, target.Path)
	if err != nil {
		return location{}, fmt.Errorf("%w: %v", backend.ErrInvalid, err)
	}
	return location{Location: loc}, nil
}

// listedLocation is the location of r, the resolver's answer for obj, an
// object whose Kustomization labels it found, on model-manager's own
// cluster: the directory of the Kustomization that lists it
// (targetLocation), with r's owner. Labels the Kustomization cannot confirm
// find no target; a source that gives no commit target is refused
// (sourceRefusal), and so is a GitRepository the caller may not read.
func listedLocation(ctx context.Context, dyn dynamic.Interface, r resolved, obj *unstructured.Unstructured, part Part) (location, error) {
	switch {
	case errors.Is(r.noTarget, backend.ErrForbidden):
		return location{}, r.noTarget
	case errors.Is(r.noTarget, target.ErrUnconfirmed):
		return location{}, noTargetError{fmt.Errorf("%w: %v: commit mode needs the repository — pass repository, branch and path", backend.ErrInvalid, r.noTarget)}
	case r.noTarget != nil:
		return location{}, sourceRefusal(ctx, dyn, describe(obj.GetKind(), obj.GetNamespace(), obj.GetName()), r.owner, r.noTarget)
	}
	loc, err := targetLocation(r.target, part)
	loc.owner = r.owner
	return loc, err
}

// targetLocation is the location of t, which finds none when its
// Kustomization's targetNamespace would move one of the part's objects out of
// its namespace (moves). A part that writes objects there is refused first
// when the Kustomization substitutes from ConfigMaps or Secrets
// (substitution). t carries the Kustomization as the resolver read it
// (Controller.Object), spec.targetNamespace and spec.postBuild included.
func targetLocation(t target.Target, part Part) (location, error) {
	ks := t.Controller.Object
	if ks == nil {
		return location{}, fmt.Errorf("the Flux resolver answered the commit target %s without its Kustomization", t.Repository)
	}
	if err := substitution(ks, part); err != nil {
		return location{}, err
	}
	owner := &Owner{Kind: KindKustomization, Namespace: ks.GetNamespace(), Name: ks.GetName()}
	if err := moves(owner, ks, part); err != nil {
		return location{}, noTargetError{err}
	}
	return location{Location: t.Location, kustomization: owner.Namespace + "/" + owner.Name, prune: t.Controller.Prunes}, nil
}

// namespaceLocation is where a new object of the part's namespace goes: the
// directory of the Kustomization that lists the Namespace in its inventory
// (gitops-commit's ForNamespace, through r's resolver), or, for a namespace a
// HelmRelease renders, of the Kustomization that lists that HelmRelease on
// model-manager's own cluster, and on a remote one of the Kustomization that
// applies through the HelmRelease's kubeconfig Secret (releaseLocation). A
// namespace without Flux labels, or whose labels name a Flux object that
// does not apply it, finds none, and so does a Namespace the caller cannot
// read (forbidden, or not found). Neither does a Namespace or HelmRelease
// that its Kustomization applies from a source that gives no commit target:
// the part's object is not that object, so the caller's target is taken, and
// without one the answer refuses, naming that source (sourceRefusal).
func (c *Committer) namespaceLocation(ctx context.Context, r reader, part Part) (location, error) {
	owner, err := namespaceOwner(ctx, r, part)
	switch {
	case errors.As(err, new(unlabelledError)) && c.organizations(r):
		return c.organizationLocation(ctx, part)
	case errors.Is(err, backend.ErrInvalid), apierrors.IsForbidden(err), apierrors.IsNotFound(err):
		return location{}, noTargetError{err}
	case err != nil:
		return location{}, err
	}
	if owner.Kind == KindHelmRelease {
		if r.kubeConfig != nil {
			return c.releaseLocation(ctx, r, owner, part)
		}
		hr, err := c.owner(ctx, HelmReleaseGVR, owner, part)
		switch {
		case errors.Is(err, backend.ErrInvalid):
			return location{}, noTargetError{err}
		case err != nil:
			return location{}, err
		}
		res, err := resolve(ctx, r, hr)
		if err != nil {
			return location{}, err
		}
		if res.owner == nil || res.owner.Kind != KindKustomization {
			why := ""
			if res.notApplied != nil {
				why = " (" + res.notApplied.Error() + ")"
			}
			return location{}, noTargetError{fmt.Errorf("%w: %s is not applied by a Flux Kustomization that lists it%s: commit mode needs the repository — pass repository, branch and path", backend.ErrInvalid, owner, why)}
		}
		if sourceError(res.noTarget) {
			return location{}, noTargetError{sourceRefusal(ctx, r.flux, describe(hr.GetKind(), hr.GetNamespace(), hr.GetName()), res.owner, res.noTarget)}
		}
		// The HelmRelease is no object the commit changes: a new object has
		// no owner in the location.
		loc, err := listedLocation(ctx, r.flux, res, hr, part)
		loc.owner = nil
		return loc, err
	}
	t, err := r.resolver.ForNamespace(ctx, part.Namespace)
	switch {
	case err == nil:
		// ForNamespace holds spec.targetNamespace to the namespace; an object
		// of another namespace in the part (a load's ModelConfig) is held here.
		return targetLocation(t, part)
	case errors.Is(err, target.ErrNotApplied):
		return location{}, noTargetError{fmt.Errorf("%w: namespace %s on %s: %v — commit mode needs the repository: pass repository, branch and path, or use mode apply", backend.ErrInvalid, part.Namespace, part.on(), err)}
	case errors.Is(err, target.ErrTargetNamespace):
		return location{}, noTargetError{fmt.Errorf("%w: %v, which would move the objects out of %s: pass repository, branch and path", backend.ErrInvalid, err, part.Namespace)}
	case sourceError(err):
		return location{}, noTargetError{sourceRefusal(ctx, r.flux, describe("Namespace", "", part.Namespace), owner, err)}
	case refused(err, KustomizationGVR):
		return location{}, fmt.Errorf("%w: you may not read %s, which the labels of namespace %s name: model-manager cannot find the commit target of a write there", backend.ErrForbidden, owner, part.Namespace)
	case refused(err, GitRepositoryGVR):
		return location{}, fmt.Errorf("%w: you may not read the GitRepository that %s builds from", backend.ErrForbidden, owner)
	default:
		// The resolver fails to decode a Kustomization whose substituteFrom is
		// no list; the substitution refusal still applies to it.
		if owner.Kind == KindKustomization {
			if ks, getErr := r.flux.Resource(KustomizationGVR).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{}); getErr == nil {
				if refusal := substitution(ks, part); refusal != nil {
					return location{}, refusal
				}
			}
		}
		return location{}, fmt.Errorf("find the commit target of namespace %s on %s: %w", part.Namespace, part.on(), err)
	}
}

// namespaceOwner is the Flux object the part's namespace carries, read on
// the cluster the part lands on.
func namespaceOwner(ctx context.Context, r reader, part Part) (*Owner, error) {
	ns, err := r.objects.Resource(namespaceGVR).Get(ctx, part.Namespace, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read namespace %s on %s for its Flux provenance: %w", part.Namespace, part.on(), err)
	}
	owner := OwnerOf(ns.GetLabels())
	if owner == nil {
		return nil, unlabelledError{fmt.Errorf("%w: namespace %s on %s is not applied by Flux (no %s label): commit mode needs the repository — pass repository, branch and path, or use mode apply", backend.ErrInvalid, part.Namespace, part.on(), LabelKustomizeName)}
	}
	return owner, nil
}

// unlabelledError is namespaceOwner's answer for a namespace that carries
// no Flux labels.
type unlabelledError struct{ error }

func (e unlabelledError) Unwrap() error { return e.error }

// organizationLocation is where a new object of the part's namespace, which
// carries no Flux labels, goes on model-manager's own cluster: the directory
// of the one Kustomization of the organizations' Flux namespace whose
// spec.targetNamespace names it (WithOrganizationsFluxNamespace), read with
// model-manager's own client. None finds no target; several are a conflict,
// as a second Kustomization never redirects a commit.
func (c *Committer) organizationLocation(ctx context.Context, part Part) (location, error) {
	t, err := fluxtarget.NewResolver(c.own, fluxtarget.WithKustomizationNamespaces(c.fluxNamespace)).ForNamespace(ctx, part.Namespace)
	switch {
	case err == nil:
		return targetLocation(t, part)
	case errors.Is(err, target.ErrNotApplied):
		return location{}, noTargetError{fmt.Errorf("%w: %v: commit mode needs the repository — pass repository, branch and path, or use mode apply", backend.ErrInvalid, err)}
	case errors.Is(err, target.ErrAmbiguous):
		return location{}, fmt.Errorf("%w: %v: commit mode has no single directory for namespace %s — use mode apply", backend.ErrConflict, err, part.Namespace)
	case sourceError(err):
		return location{}, noTargetError{fmt.Errorf("%w: namespace %s: no commit target: %v", backend.ErrInvalid, part.Namespace, err)}
	default:
		return location{}, fmt.Errorf("find the commit target of namespace %s through the Kustomizations of %s: %w", part.Namespace, c.fluxNamespace, err)
	}
}

// releaseLocation is where a new object goes in a namespace on a remote
// cluster that the HelmRelease owner renders, by the namespace's labels: the
// directory of the one Kustomization in owner's namespace that applies
// through the cluster's kubeconfig Secret, which the HelmRelease must apply
// through too (appliesHere). A HelmRelease outside the Secret's namespace,
// which cannot name it, finds none before it is read; so do one that is gone
// or applies through another Secret, none or several such Kustomizations,
// and one of the failures of kustomizationLocation.
func (c *Committer) releaseLocation(ctx context.Context, r reader, owner *Owner, part Part) (location, error) {
	elsewhere := fmt.Sprintf("pass repository, branch and path of a directory a Flux Kustomization applies to %s", part.on())
	if owner.Namespace != r.kubeConfig.Namespace {
		return location{}, noTargetError{fmt.Errorf("%w: namespace %s on %s is labelled as rendered by %s, which cannot apply through the kubeconfig Secret %s of %s: a HelmRelease's spec.kubeConfig names a Secret in its own namespace — %s", backend.ErrInvalid, part.Namespace, part.on(), owner, r.kubeConfig, part.on(), elsewhere)}
	}
	hr, err := c.owner(ctx, HelmReleaseGVR, owner, part)
	switch {
	case errors.Is(err, backend.ErrInvalid):
		return location{}, noTargetError{err}
	case err != nil:
		return location{}, err
	}
	if !r.appliesHere(hr) {
		return location{}, noTargetError{fmt.Errorf("%w: namespace %s on %s is rendered by %s, which does not apply through the kubeconfig Secret %s of %s — %s", backend.ErrInvalid, part.Namespace, part.on(), owner, r.kubeConfig, part.on(), elsewhere)}
	}
	list, err := r.flux.Resource(KustomizationGVR).Namespace(owner.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return location{}, fmt.Errorf("list Kustomizations in %s: %w", owner.Namespace, err)
	}
	var matches []*unstructured.Unstructured
	var names []string
	for i := range list.Items {
		if r.appliesHere(&list.Items[i]) {
			matches = append(matches, &list.Items[i])
			names = append(names, owner.Namespace+"/"+list.Items[i].GetName())
		}
	}
	if len(matches) != 1 {
		return location{}, noTargetError{fmt.Errorf("%w: namespace %s on %s is rendered by %s; %d Flux Kustomizations in %s apply through its kubeconfig Secret %s (%s), and commit mode needs exactly one — %s",
			backend.ErrInvalid, part.Namespace, part.on(), owner, len(matches), owner.Namespace, r.kubeConfig, strings.Join(names, ", "), elsewhere)}
	}
	return kustomizationLocation(ctx, r.flux, matches[0], part)
}

// owner reads the Flux object owner names on model-manager's own cluster. One
// that does not exist is a stale provenance label — a namespace left behind by
// a removed release — and refused: the label no longer says where the files go.
func (c *Committer) owner(ctx context.Context, gvr schema.GroupVersionResource, owner *Owner, part Part) (*unstructured.Unstructured, error) {
	client, err := c.dyn(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := client.Resource(gvr).Namespace(owner.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: namespace %s on %s is labelled as applied by %s, which does not exist on model-manager's own cluster (a leftover of a removed release): commit mode needs the repository — pass repository, branch and path, or use mode apply", backend.ErrInvalid, part.Namespace, part.on(), owner)
	}
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", owner, err)
	}
	return obj, nil
}

// substitution refuses a part that writes objects into the directory of the
// Flux Kustomization ks when ks substitutes from ConfigMaps or Secrets
// (substitutesFrom): Flux fills each ${...} in the files it applies from
// them, and the person may not be able to read them. A part that only
// removes objects writes no text of the person into git, and a refusal would
// keep the objects there. The refusal is not one in which model-manager finds
// no target (noTargetError), so a target the caller names, the same
// directory too, does not take its place. Mode apply is a way out for a new
// object and for one written live: it refuses an object Flux applies. A part
// that writes an existing object with Flux labels reaches this check only
// for the Kustomization that lists that object (find).
func substitution(ks *unstructured.Unstructured, part Part) error {
	if len(part.Write) == 0 || !substitutesFrom(ks) {
		return nil
	}
	way := "or write them where another Kustomization applies them"
	if part.labelled() == nil {
		way = "write them where another Kustomization applies them, or use mode apply"
	}
	return fmt.Errorf("%w: the %s for %s go to the directory of Kustomization %s/%s, which sets spec.postBuild.substituteFrom: Flux fills each ${...} in the files it applies with values from ConfigMaps or Secrets that you may not be able to read. Remove spec.postBuild.substituteFrom from that Kustomization, %s; nothing was written",
		backend.ErrInvalid, part.what(), part.on(), ks.GetNamespace(), ks.GetName(), way)
}

// substitutesFrom reports whether the Flux Kustomization ks fills ${...} in
// the files it applies from ConfigMaps or Secrets: whether it sets
// spec.postBuild.substituteFrom. It fails closed: anything there but nothing,
// null or an empty list counts, and so does a spec or postBuild that is no
// map. Inline spec.postBuild.substitute values are the Kustomization's own
// and do not count.
func substitutesFrom(ks *unstructured.Unstructured) bool {
	value, found, err := unstructured.NestedFieldNoCopy(ks.Object, "spec", "postBuild", "substituteFrom")
	switch {
	case err != nil:
		return true
	case !found || value == nil:
		return false
	}
	list, ok := value.([]any)
	return !ok || len(list) > 0
}

// moves refuses the Kustomization ks (owner) when its targetNamespace would
// move the part's objects out of their namespace.
func moves(owner *Owner, ks *unstructured.Unstructured, part Part) error {
	target := nested(ks, "spec", "targetNamespace")
	if target == "" {
		return nil
	}
	for _, obj := range append(slices.Clone(part.Write), part.Remove...) {
		if obj.GetNamespace() != target {
			return fmt.Errorf("%w: %s sets targetNamespace %s, which would move %s %s out of %s: pass repository, branch and path", backend.ErrInvalid, owner, target, obj.GetKind(), obj.GetName(), obj.GetNamespace())
		}
	}
	return nil
}

// kustomizationLocation is the directory of the Kustomization ks in its
// GitRepository, which dyn reads (gitops-commit's flux.Objects), for a
// namespace on a remote cluster that a HelmRelease renders
// (releaseLocation): the resolver confirms no HelmRelease. A Kustomization
// whose targetNamespace would move the part's objects, and a source that
// gives no commit target, find none; a read that fails is an error. A part
// that writes objects there is refused first when the Kustomization
// substitutes from ConfigMaps or Secrets (substitution), also where its
// source gives no commit target: a target the caller names may still be its
// directory.
func kustomizationLocation(ctx context.Context, dyn dynamic.Interface, ks *unstructured.Unstructured, part Part) (location, error) {
	if err := substitution(ks, part); err != nil {
		return location{}, err
	}
	owner := &Owner{Kind: KindKustomization, Namespace: ks.GetNamespace(), Name: ks.GetName()}
	if err := moves(owner, ks, part); err != nil {
		return location{}, noTargetError{err}
	}
	var flux fluxtarget.Objects
	if err := flux.Add(ks.Object); err != nil {
		return location{}, fmt.Errorf("read %s: %w", owner, err)
	}
	k := flux.Kustomizations[0]
	if k.SourceRef.Kind == fluxtarget.KindGitRepository {
		ns := cmp.Or(k.SourceRef.Namespace, k.Namespace)
		repo, err := dyn.Resource(GitRepositoryGVR).Namespace(ns).Get(ctx, k.SourceRef.Name, metav1.GetOptions{})
		switch {
		case err == nil:
			if err := flux.Add(repo.Object); err != nil {
				return location{}, fmt.Errorf("read GitRepository %s/%s: %w", ns, k.SourceRef.Name, err)
			}
		case !apierrors.IsNotFound(err):
			return location{}, fmt.Errorf("get GitRepository %s/%s: %w", ns, k.SourceRef.Name, err)
		}
		// A missing GitRepository is fluxtarget.ErrNotFound from Resolve.
	}
	loc, err := flux.Resolve(k.Namespace, k.Name)
	if err != nil {
		return location{}, noTargetError{fmt.Errorf("%w: %s: no commit target: %v — pass repository, branch and path", backend.ErrInvalid, owner, err)}
	}
	return location{Location: loc, kustomization: k.Namespace + "/" + k.Name, prune: k.Prune}, nil
}

// fileOf is an object's file in the directory: named after a ModelConfig
// (and a Secret, in its secret file), after any other object with its kind
// appended — a serving object and the ModelConfig wiring it share a name.
func fileOf(dir layout.Directory, obj *unstructured.Unstructured) string {
	switch kind := obj.GetKind(); kind {
	case "ModelConfig", "Secret":
		return dir.ObjectFile(kind, obj.GetName())
	default:
		return dir.ObjectFile(kind, obj.GetName()+"-"+strings.ToLower(kind))
	}
}

// files renders the objects as the directory's files: one per object, a
// Secret in a secret file of its own (encrypted by the layout).
func files(dir layout.Directory, objs []*unstructured.Unstructured) (map[string][]byte, error) {
	out := make(map[string][]byte, len(objs))
	for _, obj := range objs {
		raw, err := sigsyaml.Marshal(obj.Object)
		if err != nil {
			return nil, fmt.Errorf("render %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
		out[fileOf(dir, obj)] = raw
	}
	return out, nil
}

// body is the pull request's description: what it does, who asked through
// which tool, the files of every part, and what lands them.
func body(req Request, login string, plans []planned) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s.\n\nOpened by @%s through model-manager (`%s`, mode commit).\n\nFiles:\n\n", req.Summary, login, req.Tool)
	for _, p := range plans {
		for _, f := range p.res.Files {
			if f.Action != string(layout.Unchanged) {
				fmt.Fprintf(&b, "- %s `%s`\n", f.Action, f.Path)
			}
		}
	}
	for _, p := range plans {
		if p.res.Kustomization == "" {
			continue
		}
		on := ""
		if p.res.Cluster != "" {
			on = " to cluster " + p.res.Cluster
		}
		fmt.Fprintf(&b, "\nFlux Kustomization `%s` applies `%s`%s after the merge.\n", p.res.Kustomization, p.res.Directory, on)
	}
	return b.String()
}

// OpenedError is a refusal of forge.Open in one repository after it opened
// the pull requests of the repositories before it in name order: they stay
// open, and a new call finds them again. Err is the refusal itself, so the
// answer's code is Err's.
type OpenedError struct {
	PullRequests []forge.PullRequest
	Err          error
}

func (e *OpenedError) Error() string {
	urls := make([]string, 0, len(e.PullRequests))
	for _, pr := range e.PullRequests {
		urls = append(urls, pr.URL)
	}
	return fmt.Sprintf("%v (pull requests already open: %s)", e.Err, strings.Join(urls, ", "))
}

func (e *OpenedError) Unwrap() error { return e.Err }

// commitError answers a token GitHub refused with the consent to renew, and a
// base the commit cannot land on as a conflict: a file the commit adds that
// the base got after the plan read it (forge.Open refuses that repository
// before it writes to it, and after it opened the pull requests of the
// repositories before it, which Commit names; a new call plans against the
// new base and finds those pull requests again), and a directory with two
// kustomization files, which Kustomize refuses to build. A user access token
// GitHub answers 401 for means the grant must be given again; its 403 is the
// person or the App lacking the permission, which a new grant does not change.
func (c *Committer) commitError(err error) error {
	switch {
	case errors.Is(err, forge.ErrFileExists):
		return fmt.Errorf("%w: %v: the file was added on the base meanwhile; call again", backend.ErrConflict, err)
	case errors.Is(err, layout.ErrMultipleKustomizationFiles):
		return fmt.Errorf("%w: %v: keep one kustomization file there", backend.ErrConflict, err)
	}
	var auth *forge.AuthError
	if !errors.As(err, &auth) {
		return err
	}
	if c.grantApp != "" {
		if auth.Status == http.StatusUnauthorized {
			return &ErrGrantRequired{App: c.grantApp, Reason: fmt.Sprintf("GitHub refused your grant of the GitHub App you granted in muster as %s on %s (status %d): grant it again (core_auth_login app=%s), then call again", c.grantApp, auth.Op, auth.Status, c.grantApp)}
		}
		return fmt.Errorf("%w: GitHub refused your grant on %s (status %d): the GitHub App you granted in muster as %s must be installed on the repository and your account must be allowed to push to it; to renew the grant, core_auth_login app=%s", backend.ErrForbidden, auth.Op, auth.Status, c.grantApp, c.grantApp)
	}
	refusal := backend.ErrForbidden
	if auth.Status == http.StatusUnauthorized {
		refusal = ErrAuthRequired
	}
	return fmt.Errorf("%w: GitHub refused your token on %s (status %d): the GitHub App must be installed on the repository and your account must be allowed to push to it", refusal, auth.Op, auth.Status)
}

func nested(obj *unstructured.Unstructured, fields ...string) string {
	v, _, _ := unstructured.NestedString(obj.Object, fields...)
	return v
}
