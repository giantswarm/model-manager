package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/commit"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/provenance"
	fluxtarget "github.com/giantswarm/gitops-commit/target"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/model-manager/internal/backend"
)

// Directory is the directory model-manager writes its files to, under the
// directory the owning Flux Kustomization builds from (gitops-commit's
// layout: its own kustomization.yaml, the parent's entry).
const Directory = "model-manager"

// The Flux objects commit mode follows to the repository that owns a
// namespace.
var (
	KustomizationGVR = fluxtarget.KustomizationGVR
	GitRepositoryGVR = fluxtarget.GitRepositoryGVR
	HelmReleaseGVR   = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	namespaceGVR     = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// ErrAuthRequired is a commit without the person's GitHub authorization —
// or with one GitHub refused; the message names the consent that gives one.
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

// signIn is the one-time consent a commit needs.
const signIn = "connect model-manager in muster (core_auth_login server=model-manager), then call again"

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
	user     GitHubUser
	grantApp string
	dyn      func(ctx context.Context) (dynamic.Interface, error)
}

// NewCommitter builds a Committer; dyn is the Kubernetes client of the call
// (the caller's own under downstream OAuth), which reads the Flux objects.
// It commits once WithGitHubUser says how to fetch the person's user access
// token.
func NewCommitter(remote RemoteFor, dyn func(ctx context.Context) (dynamic.Interface, error)) *Committer {
	return &Committer{remote: remote, dyn: dyn}
}

// WithGitHubUser fetches the person's user access token on demand for
// every commit; app is muster's name for the provider App the grant is of,
// named in refusals.
func (c *Committer) WithGitHubUser(app string, user GitHubUser) *Committer {
	c.grantApp, c.user = app, user
	return c
}

// Result is the pull request a commit opened — or, dry run, would open —
// in the repository that owns the target: cluster-manager's commit answer.
type Result struct {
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
	// Also are the request's further parts, each in its own location — a
	// remote target's ModelConfig on model-manager's own cluster; a part in
	// another repository has its own pull request.
	Also []Result `json:"also,omitempty"`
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

// Cluster is a remote cluster a part lands on: its name, the kubeconfig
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
	// target on the cluster.
	KubeConfig *types.NamespacedName
	Dynamic    func(ctx context.Context) (dynamic.Interface, error)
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
	plan *layout.Plan
	res  *Result
}

// Commit plans the request against the base branch and opens the pull
// request as the caller (or, dry run, answers what it would open): one per
// repository the parts land in. Every refusal is decided before anything is
// written; a repository the App's token does not reach is one, reported per
// part on a dry run.
func (c *Committer) Commit(ctx context.Context, req Request) (*Result, error) {
	var gh *GitHubUserAccessToken
	if c.user != nil {
		var err error
		if gh, err = c.user(ctx); err != nil {
			return nil, err
		}
	}
	if gh == nil || gh.Token == "" {
		return nil, fmt.Errorf("%w: commit mode opens the pull request with your GitHub authorization, and this call carries none: %s", ErrAuthRequired, signIn)
	}
	var remote Remote
	branch := "model-manager/" + req.Verb + "-" + req.Subject
	var plans []planned
	reached := map[commit.Repository]bool{}
	for i, part := range req.parts() {
		target := Target{}
		if i == 0 {
			target = req.Target
		}
		loc, err := c.locate(ctx, part, target)
		if err != nil {
			return nil, err
		}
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
		p, err := c.plan(ctx, remote, loc, part)
		if err != nil {
			return nil, err
		}
		p.res.Branch, p.res.Author = branch, gh.Login
		for _, f := range p.plan.Files {
			file := File{Path: f.Path, Action: string(f.Action)}
			if req.DryRun {
				file.Content = string(f.Content)
			}
			p.res.Files = append(p.res.Files, file)
		}
		plans = append(plans, p)
	}
	var changes []commit.Change
	for _, p := range plans {
		if p.plan != nil && p.plan.Changed() {
			changes = append(changes, p.plan.Change())
		}
	}
	out := plans[0].res
	if !req.DryRun && len(changes) > 0 {
		title := fmt.Sprintf("feat(model-manager): %s %s", req.Verb, req.Subject)
		prs, err := commit.Open(ctx, remote, commit.Request{Branch: branch, Title: title, Body: body(req, gh.Login, plans)}, changes)
		if err != nil {
			return nil, c.commitError(err)
		}
		for _, p := range plans {
			for _, pr := range prs {
				if pr.Repository.String() == p.res.Repository && p.plan != nil && p.plan.Changed() {
					p.res.PullRequest, p.res.Number = pr.URL, pr.Number
				}
			}
		}
	}
	for _, p := range plans[1:] {
		out.Also = append(out.Also, *p.res)
	}
	return out, nil
}

// reachable reports whether the App's token reaches repo; reached caches
// the answer per repository.
func (c *Committer) reachable(ctx context.Context, remote Remote, reached map[commit.Repository]bool, repo commit.Repository) (bool, error) {
	if ok, seen := reached[repo]; seen {
		return ok, nil
	}
	ok, err := remote.Reachable(ctx, repo)
	if err != nil {
		return false, c.commitError(err)
	}
	reached[repo] = ok
	return ok, nil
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
func (c *Committer) result(loc location, part Part, branch, login string, refusal error) *Result {
	res := &Result{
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

// plan is one part's layout plan at its location, after the refusals that
// read the base.
func (c *Committer) plan(ctx context.Context, remote Remote, loc location, part Part) (planned, error) {
	dir := loc.directory()
	write, err := files(dir, part.Write)
	if err != nil {
		return planned{}, err
	}
	var remove []string
	for _, obj := range part.Remove {
		remove = append(remove, fileOf(dir, obj))
	}
	if err := c.inDirectory(ctx, remote, loc, part); err != nil {
		return planned{}, err
	}
	plan, err := layout.Build(ctx, remote, dir, write, remove)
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
	return planned{loc: loc, plan: plan, res: res}, nil
}

// inDirectory refuses a write on an object Flux applies from a file outside
// model-manager's directory (a second file would make the Kustomization's
// build fail on the duplicate), and a removal of an object that is not in
// the directory at all: written live, or left behind by a Kustomization that
// does not prune (Kept) — either way removed live, in mode apply — or
// applied by Flux from another file, or carrying labels its Kustomization
// cannot confirm.
func (c *Committer) inDirectory(ctx context.Context, remote Remote, loc location, part Part) error {
	check := func(obj *unstructured.Unstructured, removal bool) error {
		p := fileOf(loc.directory(), obj)
		raw, err := remote.ReadFile(ctx, loc.Repository, loc.Branch, p)
		switch {
		case err == nil && raw != nil:
			return nil
		case err != nil && !errors.Is(err, commit.ErrFileNotFound):
			return c.commitError(err)
		case removal:
			return c.notInDirectory(ctx, loc, obj, p)
		case obj.GetKind() == part.firstKind() && loc.owner != nil:
			return fmt.Errorf("%w: %s %s/%s is applied from git by %s, but not from %s on %s: change it in the file it is written in", backend.ErrConflict, obj.GetKind(), obj.GetNamespace(), obj.GetName(), loc.owner, p, loc.Branch)
		}
		return nil
	}
	for _, obj := range part.Remove {
		if obj.GetKind() == "Secret" {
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

// notInDirectory is the refusal of a removal of obj, whose file p is not in
// the location: left behind by a Kustomization that does not prune (Kept),
// carrying labels its Kustomization cannot confirm, which mode apply refuses
// as well, or else written live.
func (c *Committer) notInDirectory(ctx context.Context, loc location, obj *unstructured.Unstructured, p string) error {
	client, err := c.dyn(ctx)
	if err != nil {
		return err
	}
	kept, err := Kept(ctx, client, obj)
	if err != nil {
		return err
	}
	what := fmt.Sprintf("%s %s/%s", obj.GetKind(), obj.GetNamespace(), obj.GetName())
	if kept != nil {
		return fmt.Errorf("%w: %s is no longer in git (no %s on %s), and Flux does not prune %s (spec.prune false): its file's removal left the object on the installation, dropped from the Kustomization's inventory — repeat the call in mode apply, and model-manager removes it live", backend.ErrConflict, what, p, loc.Branch, kept)
	}
	owner, err := Applying(ctx, client, obj)
	if err != nil {
		return err
	}
	if owner != nil && owner.Unconfirmed != "" {
		return fmt.Errorf("%w: %s is not in %s (no %s on %s), and %s: call again once Flux applied that Kustomization", backend.ErrConflict, what, loc.Repository, p, loc.Branch, owner.Unconfirmed)
	}
	return fmt.Errorf("%w: %s is not in %s (no %s on %s): it was written live — remove it with mode apply", backend.ErrConflict, what, loc.Repository, p, loc.Branch)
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

// locate is a part's location. On model-manager's own cluster it is the one
// model-manager finds (find): gitops-commit's Flux resolver follows the Flux
// provenance of the part's existing object, else of its namespace, and an
// object's Kustomization labels count only when its inventory lists the
// object. A target that the caller names takes its place only where
// model-manager finds none (foundNone). Where it finds one, the caller's
// target must be that same directory of that repository and branch, and the
// answer is the found target, with its Kustomization and prune; another is
// refused (namedConflict), so a caller never moves the files of what a
// Kustomization applies to another target. A read that failed, and a source
// that gives no commit target, are errors whether the caller names a target
// or not. The caller's target is checked before anything is read. A remote
// part takes the caller's target as it is, and otherwise follows the labels
// (resolveRemote).
func (c *Committer) locate(ctx context.Context, part Part, target Target) (location, error) {
	labelled := part.labelled()
	if labelled != nil && labelled.Kind == KindHelmRelease {
		return location{}, fmt.Errorf("%w: the object is rendered by %s: change the release's values in git", backend.ErrConflict, labelled)
	}
	if part.Cluster != nil {
		if !target.Empty() {
			loc, err := explicitLocation(target)
			loc.owner = labelled
			return loc, err
		}
		owner := labelled
		if owner == nil {
			var err error
			if owner, err = c.namespaceOwner(ctx, part); err != nil {
				return location{}, err
			}
		}
		loc, err := c.resolveRemote(ctx, owner, part)
		loc.owner = labelled
		return loc, err
	}
	var named location
	if !target.Empty() {
		var err error
		if named, err = explicitLocation(target); err != nil {
			return location{}, err
		}
	}
	dyn, err := c.dyn(ctx)
	if err != nil {
		return location{}, err
	}
	var existing resolved
	if part.Existing != nil {
		if existing, err = resolve(ctx, dyn, part.Existing); err != nil {
			return location{}, err
		}
	}
	found, err := c.find(ctx, dyn, existing, part)
	switch {
	case target.Empty():
		return found, err
	case foundNone(err):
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

// find is the location model-manager finds for a part on its own cluster,
// the answer of a call that names no target: the directory of the
// Kustomization that lists the part's existing object (listedLocation), with
// existing the resolver's answer for that object, else the namespace's
// (namespaceLocation). An answer in which it finds none is a noTargetError.
func (c *Committer) find(ctx context.Context, dyn dynamic.Interface, existing resolved, part Part) (location, error) {
	switch {
	case existing.owner != nil:
		return listedLocation(ctx, dyn, existing, part.Existing, part)
	case existing.notApplied != nil && len(part.Write) > 0:
		return location{}, noTargetError{fmt.Errorf("%w: %v: %s %s/%s is not applied from git, whatever its labels say — change it with mode apply", backend.ErrConflict, existing.notApplied, part.Existing.GetKind(), part.Existing.GetNamespace(), part.Existing.GetName())}
	}
	return c.namespaceLocation(ctx, dyn, part)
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
	case errors.Is(r.noTarget, fluxtarget.ErrUnconfirmed):
		return location{}, noTargetError{fmt.Errorf("%w: %v: commit mode needs the repository — pass repository, branch and path", backend.ErrInvalid, r.noTarget)}
	case r.noTarget != nil:
		return location{}, sourceRefusal(ctx, dyn, describe(obj.GetKind(), obj.GetNamespace(), obj.GetName()), r.owner, r.noTarget)
	}
	loc, err := targetLocation(ctx, dyn, r.target, part)
	loc.owner = r.owner
	return loc, err
}

// targetLocation is the location of t, which finds none when its
// Kustomization's targetNamespace would move one of the part's objects out of
// its namespace (moves). The resolver's target does not carry
// spec.targetNamespace, so dyn reads it.
func targetLocation(ctx context.Context, dyn dynamic.Interface, t fluxtarget.Target, part Part) (location, error) {
	k := t.Kustomization
	owner := &Owner{Kind: KindKustomization, Namespace: k.Namespace, Name: k.Name}
	ks, err := dyn.Resource(KustomizationGVR).Namespace(k.Namespace).Get(ctx, k.Name, metav1.GetOptions{})
	if err != nil {
		return location{}, fmt.Errorf("get %s: %w", owner, err)
	}
	if err := moves(owner, ks, part); err != nil {
		return location{}, noTargetError{err}
	}
	return location{Location: t.Location, kustomization: k.Namespace + "/" + k.Name, prune: k.Prune}, nil
}

// namespaceLocation is where a new object of the part's namespace on
// model-manager's own cluster goes: the directory of the Kustomization that
// lists the Namespace in its inventory (gitops-commit's ForNamespace), or,
// for a namespace a HelmRelease renders, of the Kustomization that lists that
// HelmRelease. A namespace without Flux labels, or whose labels name a Flux
// object that does not apply it, finds none, and so does a Namespace the
// caller cannot read (forbidden, or not found). Neither does a Namespace or
// HelmRelease that its Kustomization applies from a source that gives no
// commit target: the part's object is not that object, so the caller's
// target is taken, and without one the answer refuses, naming that source
// (sourceRefusal).
func (c *Committer) namespaceLocation(ctx context.Context, dyn dynamic.Interface, part Part) (location, error) {
	owner, err := c.namespaceOwner(ctx, part)
	switch {
	case errors.Is(err, backend.ErrInvalid), apierrors.IsForbidden(err), apierrors.IsNotFound(err):
		return location{}, noTargetError{err}
	case err != nil:
		return location{}, err
	}
	if owner.Kind == KindHelmRelease {
		hr, err := c.owner(ctx, HelmReleaseGVR, owner, part)
		switch {
		case errors.Is(err, backend.ErrInvalid):
			return location{}, noTargetError{err}
		case err != nil:
			return location{}, err
		}
		r, err := resolve(ctx, dyn, hr)
		if err != nil {
			return location{}, err
		}
		if r.owner == nil || r.owner.Kind != KindKustomization {
			why := ""
			if r.notApplied != nil {
				why = " (" + r.notApplied.Error() + ")"
			}
			return location{}, noTargetError{fmt.Errorf("%w: %s is not applied by a Flux Kustomization that lists it%s: commit mode needs the repository — pass repository, branch and path", backend.ErrInvalid, owner, why)}
		}
		if sourceError(r.noTarget) {
			return location{}, noTargetError{sourceRefusal(ctx, dyn, describe(hr.GetKind(), hr.GetNamespace(), hr.GetName()), r.owner, r.noTarget)}
		}
		// The HelmRelease is no object the commit changes: a new object has
		// no owner in the location.
		loc, err := listedLocation(ctx, dyn, r, hr, part)
		loc.owner = nil
		return loc, err
	}
	t, err := fluxtarget.NewFlux(dyn).ForNamespace(ctx, part.Namespace)
	switch {
	case err == nil:
		// ForNamespace holds spec.targetNamespace to the namespace; an object
		// of another namespace in the part (a load's ModelConfig) is held here.
		return targetLocation(ctx, dyn, t, part)
	case errors.Is(err, fluxtarget.ErrNotApplied):
		return location{}, noTargetError{fmt.Errorf("%w: namespace %s on %s: %v — commit mode needs the repository: pass repository, branch and path, or use mode apply", backend.ErrInvalid, part.Namespace, part.on(), err)}
	case errors.Is(err, fluxtarget.ErrTargetNamespace):
		return location{}, noTargetError{fmt.Errorf("%w: %v, which would move the objects out of %s: pass repository, branch and path", backend.ErrInvalid, err, part.Namespace)}
	case sourceError(err):
		return location{}, noTargetError{sourceRefusal(ctx, dyn, describe("Namespace", "", part.Namespace), owner, err)}
	case refused(err, KustomizationGVR):
		return location{}, fmt.Errorf("%w: you may not read %s, which the labels of namespace %s name: model-manager cannot find the commit target of a write there", backend.ErrForbidden, owner, part.Namespace)
	case refused(err, GitRepositoryGVR):
		return location{}, fmt.Errorf("%w: you may not read the GitRepository that %s builds from", backend.ErrForbidden, owner)
	default:
		return location{}, fmt.Errorf("find the commit target of namespace %s on %s: %w", part.Namespace, part.on(), err)
	}
}

// namespaceOwner is the Flux object the part's namespace carries, read on
// the cluster the part lands on.
func (c *Committer) namespaceOwner(ctx context.Context, part Part) (*Owner, error) {
	var dyn dynamic.Interface
	var err error
	if part.Cluster != nil {
		dyn, err = part.Cluster.Dynamic(ctx)
	} else {
		dyn, err = c.dyn(ctx)
	}
	if err != nil {
		return nil, err
	}
	ns, err := dyn.Resource(namespaceGVR).Get(ctx, part.Namespace, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read namespace %s on %s for its Flux provenance: %w", part.Namespace, part.on(), err)
	}
	owner := OwnerOf(ns.GetLabels())
	if owner == nil {
		return nil, fmt.Errorf("%w: namespace %s on %s is not applied by Flux (no %s label): commit mode needs the repository — pass repository, branch and path, or use mode apply", backend.ErrInvalid, part.Namespace, part.on(), LabelKustomizeName)
	}
	return owner, nil
}

// resolveRemote is the location of a part on a remote cluster, whose
// objects Flux on model-manager's own cluster applies through
// spec.kubeConfig: an owning Kustomization must apply through one; an owning
// HelmRelease (which renders the namespace there) names the cluster's
// kubeconfig Secret, and the location is the one Kustomization in its
// namespace applying through the same Secret. It follows the labels:
// gitops-commit's resolver does not confirm an object through a
// Kustomization that applies to another cluster.
func (c *Committer) resolveRemote(ctx context.Context, owner *Owner, part Part) (location, error) {
	dyn, err := c.dyn(ctx)
	if err != nil {
		return location{}, err
	}
	elsewhere := fmt.Sprintf("pass repository, branch and path of a directory a Flux Kustomization applies to %s", part.on())
	if owner.Kind == KindKustomization {
		ks, err := c.owner(ctx, KustomizationGVR, owner, part)
		if err != nil {
			return location{}, err
		}
		if kubeConfigSecret(ks) == "" {
			return location{}, fmt.Errorf("%w: %s applies to model-manager's own cluster, not to %s (no spec.kubeConfig): its files would land there — %s", backend.ErrInvalid, owner, part.on(), elsewhere)
		}
		return c.locationOf(ctx, owner, ks, part)
	}
	hr, err := c.owner(ctx, HelmReleaseGVR, owner, part)
	if err != nil {
		return location{}, err
	}
	secret := kubeConfigSecret(hr)
	if secret == "" {
		return location{}, fmt.Errorf("%w: namespace %s on %s is rendered by %s, which has no spec.kubeConfig naming that cluster — %s", backend.ErrInvalid, part.Namespace, part.on(), owner, elsewhere)
	}
	list, err := dyn.Resource(KustomizationGVR).Namespace(owner.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return location{}, fmt.Errorf("list Kustomizations in %s: %w", owner.Namespace, err)
	}
	var matches []*unstructured.Unstructured
	var names []string
	for i := range list.Items {
		if kubeConfigSecret(&list.Items[i]) == secret {
			matches = append(matches, &list.Items[i])
			names = append(names, owner.Namespace+"/"+list.Items[i].GetName())
		}
	}
	if len(matches) != 1 {
		return location{}, fmt.Errorf("%w: namespace %s on %s is rendered by %s; %d Flux Kustomizations in %s apply through its kubeconfig Secret %s (%s), and commit mode needs exactly one — %s",
			backend.ErrInvalid, part.Namespace, part.on(), owner, len(matches), owner.Namespace, secret, strings.Join(names, ", "), elsewhere)
	}
	ks := matches[0]
	return c.locationOf(ctx, &Owner{Kind: KindKustomization, Namespace: ks.GetNamespace(), Name: ks.GetName()}, ks, part)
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

// kubeConfigSecret is the Secret a Flux object's spec.kubeConfig names, ""
// for one applying to its own cluster.
func kubeConfigSecret(obj *unstructured.Unstructured) string {
	return nested(obj, "spec", "kubeConfig", "secretRef", "name")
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

// locationOf is the Kustomization ks's (owner's) GitRepository and path on a
// remote part, a Kustomization whose targetNamespace would move the part's
// objects out of its namespace refused.
func (c *Committer) locationOf(ctx context.Context, owner *Owner, ks *unstructured.Unstructured, part Part) (location, error) {
	dyn, err := c.dyn(ctx)
	if err != nil {
		return location{}, err
	}
	if err := moves(owner, ks, part); err != nil {
		return location{}, err
	}
	src := provenance.SourceRef{Kind: nested(ks, "spec", "sourceRef", "kind"), Name: nested(ks, "spec", "sourceRef", "name"), Namespace: nested(ks, "spec", "sourceRef", "namespace")}
	flux := provenance.Flux{Kustomizations: []provenance.Kustomization{{Name: owner.Name, Namespace: owner.Namespace, SourceRef: src, Path: nested(ks, "spec", "path")}}}
	if src.Kind == provenance.KindGitRepository {
		srcNS := src.Namespace
		if srcNS == "" {
			srcNS = owner.Namespace
		}
		repo, err := dyn.Resource(GitRepositoryGVR).Namespace(srcNS).Get(ctx, src.Name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return location{}, fmt.Errorf("get GitRepository %s/%s: %w", srcNS, src.Name, err)
		}
		if err == nil {
			flux.GitRepositories = []provenance.GitRepository{{Name: src.Name, Namespace: srcNS, URL: nested(repo, "spec", "url"), Branch: nested(repo, "spec", "ref", "branch")}}
		}
	}
	loc, err := flux.Resolve(owner.Namespace, owner.Name)
	if err != nil {
		return location{}, fmt.Errorf("%w: %s: %v — pass repository, branch and path", backend.ErrInvalid, owner, err)
	}
	prune, _, _ := unstructured.NestedBool(ks.Object, "spec", "prune")
	return location{Location: loc, kustomization: owner.Namespace + "/" + owner.Name, prune: prune}, nil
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

// commitError answers a token GitHub refused with the consent to renew. A
// user access token GitHub answers 401 for means the grant must be given
// again.
func (c *Committer) commitError(err error) error {
	var auth *commit.AuthError
	if !errors.As(err, &auth) {
		return err
	}
	if c.grantApp != "" {
		if auth.Status == http.StatusUnauthorized {
			return &ErrGrantRequired{App: c.grantApp, Reason: fmt.Sprintf("GitHub refused your grant of the GitHub App you granted in muster as %s on %s (status %d): grant it again (core_auth_login app=%s), then call again", c.grantApp, auth.Op, auth.Status, c.grantApp)}
		}
		return fmt.Errorf("%w: GitHub refused your grant on %s (status %d): the GitHub App you granted in muster as %s must be installed on the repository and your account must be allowed to push to it; to renew the grant, core_auth_login app=%s", ErrAuthRequired, auth.Op, auth.Status, c.grantApp, c.grantApp)
	}
	return fmt.Errorf("%w: GitHub refused your token on %s (status %d): reconnect model-manager in muster (core_auth_login server=model-manager) — the App must be installed on the repository and your account must be allowed to push to it", ErrAuthRequired, auth.Op, auth.Status)
}

func nested(obj *unstructured.Unstructured, fields ...string) string {
	v, _, _ := unstructured.NestedString(obj.Object, fields...)
	return v
}
