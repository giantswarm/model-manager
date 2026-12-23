package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/giantswarm/mcp-toolkit/problem"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/idtoken"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

// classify is the one mapping from a domain error to the HTTP status REST
// answers with and the error both transports report: REST as the problem's
// code and members, MCP as the code its text starts with.
//
// A 401 means the caller's bearer was rejected (RFC 6750 Section 3.1
// invalid_token), so it is given only when the Kubernetes API refused the
// caller's own token. Without one on ctx, model-manager called with its
// ServiceAccount: a new bearer cannot fix that, so it is a 502.
func classify(ctx context.Context, err error) (problem.Type, errorDetail) {
	kind := typeFor(err)
	message := publicErrorMessage(err)
	if _, callerToken := idtoken.FromContext(ctx); kind == problem.InvalidToken && !callerToken {
		kind, message = problem.BackendError, "backend request failed"
	}
	detail := errorDetail{Code: kind.Code, Message: message, PullRequests: openedPullRequests(err)}
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		detail.Apps = []string{grant.App}
	}
	return kind, detail
}

// errorDocs documents the problem types only model-manager has.
const errorDocs = "https://github.com/giantswarm/model-manager/blob/main/docs/errors.md#"

var (
	alreadyExists = problem.Type{URI: errorDocs + "already_exists", Title: "Already exists", Status: http.StatusConflict, Code: "already_exists"}
	noBackend     = problem.Type{URI: errorDocs + "no_backend", Title: "No backend registered", Status: http.StatusPreconditionFailed, Code: "no_backend"}
	doesNotFit    = problem.Type{URI: errorDocs + "does_not_fit", Title: "Does not fit", Status: http.StatusPreconditionFailed, Code: "does_not_fit"}
)

// typeFor maps domain errors to the problem they answer.
//
// A 401 leaves through mcp-oauth's ValidateToken, which adds the
// WWW-Authenticate challenge RFC 9110 Section 15.5.2 requires. A GitHub
// authorization missing or refused is a 403: it is not the token presented to
// this server, so a challenge that sends the client back for a new one would
// not fix it.
func typeFor(err error) problem.Type {
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
		return problem.RequestTooLarge
	}
	if refused, ok := errors.AsType[*huma.ErrorModel](err); ok {
		return refusalType(refused.Status)
	}
	switch {
	case errors.Is(err, jobs.ErrIdentityRequired):
		// The bearer is valid but names no single client or actor; signing in
		// again with the same client cannot change that.
		return problem.Forbidden
	case apierrors.IsUnauthorized(err):
		return problem.InvalidToken
	case errors.Is(err, backend.ErrNotFound), errors.Is(err, jobs.ErrNotFound):
		return problem.NotFound
	case errors.Is(err, backend.ErrNoBackend):
		return noBackend
	case errors.Is(err, backend.ErrInvalid):
		return problem.InvalidRequest
	case errors.Is(err, backend.ErrUnsupported):
		return problem.Unsupported
	case isGrantRequired(err):
		// The bearer is valid; the person has not granted a provider App.
		return problem.GrantRequired
	case errors.Is(err, gitops.ErrAuthRequired):
		return problem.AuthRequired
	case errors.Is(err, backend.ErrGitOpsOwned):
		return problem.GitOpsOwned
	case errors.Is(err, backend.ErrAlreadyExists):
		return alreadyExists
	case errors.Is(err, backend.ErrConflict), errors.Is(err, gitops.ErrRepositoryUnavailable):
		return problem.Conflict
	case errors.Is(err, backend.ErrUnfit):
		return doesNotFit
	case errors.Is(err, backend.ErrUnavailable), errors.Is(err, jobs.ErrShuttingDown):
		return problem.Unavailable
	case errors.Is(err, backend.ErrForbidden), apierrors.IsForbidden(err):
		// The cluster or GitHub refused the caller: their own permissions
		// decide, not a broken backend, so a client must not retry it.
		return problem.Forbidden
	default:
		return problem.BackendError
	}
}

// refusalType is the problem of an answer huma gives before or after the
// operation, with the status it has written: a body over the bound, a body or
// parameter that is not JSON (400) or does not match its schema (422, an
// unknown member included), or a response it could not write.
func refusalType(status int) problem.Type {
	kind := problem.InvalidRequest
	switch {
	case status == http.StatusRequestEntityTooLarge:
		kind = problem.RequestTooLarge
	case status < 400 || status >= 500:
		kind, status = problem.BackendError, max(status, http.StatusInternalServerError)
	}
	// about:blank takes the status text as its title (RFC 9457 Section 4.2.1).
	kind.Status, kind.Title = status, http.StatusText(status)
	return kind
}

// openedPullRequests are the URLs of the pull requests a refused commit
// opened before the refusal (gitops.OpenedError), none for any other error.
func openedPullRequests(err error) []string {
	opened, ok := errors.AsType[*gitops.OpenedError](err)
	if !ok {
		return nil
	}
	urls := make([]string, 0, len(opened.PullRequests))
	for _, pr := range opened.PullRequests {
		urls = append(urls, pr.URL)
	}
	return urls
}

func isGrantRequired(err error) bool {
	_, ok := errors.AsType[*gitops.ErrGrantRequired](err)
	return ok
}

func publicErrorMessage(err error) string {
	if refused, ok := errors.AsType[*huma.ErrorModel](err); ok && refused.Status < 500 {
		return refusalMessage(refused)
	}
	if errors.Is(err, service.ErrAllBackendsFailed) {
		return service.ErrAllBackendsFailed.Error()
	}
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		return backend.PublicErrorMessage(err)
	}
	if typeFor(err).Status >= http.StatusInternalServerError {
		return backend.PublicErrorMessage(err)
	}
	return err.Error()
}

// refusalMessage is huma's refusal with the location and problem of each
// error; openapi.Config has dropped the values the request carried.
func refusalMessage(refused *huma.ErrorModel) string {
	parts := make([]string, 0, len(refused.Errors))
	for _, detail := range refused.Errors {
		if detail == nil {
			continue
		}
		if detail.Location == "" {
			parts = append(parts, detail.Message)
			continue
		}
		parts = append(parts, detail.Location+": "+detail.Message)
	}
	if len(parts) == 0 {
		return refused.Detail
	}
	return refused.Detail + ": " + strings.Join(parts, "; ")
}

// Problem is a REST error answer: RFC 9457 problem details of the type
// classify gives, with the code, apps and pull requests as extension
// members, the same members as the MCP error.
type Problem struct {
	Type   string `json:"type" doc:"The problem type: about:blank when the status says it all, else the address of its documentation"`
	Title  string `json:"title" doc:"The problem type's summary, the status text for about:blank"`
	Status int    `json:"status" doc:"HTTP status code"`
	Detail string `json:"detail,omitempty" doc:"What failed, without upstream details"`
	// Errors locate what a refused request got wrong.
	Errors       []*huma.ErrorDetail `json:"errors,omitempty" doc:"Where a refused request is wrong"`
	Code         string              `json:"code" doc:"Stable error code clients switch on: not_found, conflict, grant_required, ..."`
	Apps         []string            `json:"apps,omitempty" doc:"With grant_required: the provider Apps (muster's names) the person must grant"`
	PullRequests []string            `json:"pullRequests,omitempty" doc:"Pull requests a commit opened before it was refused: they stay open"`
}

func newProblem(ctx context.Context, err error) *Problem {
	kind, detail := classify(ctx, err)
	p := &Problem{
		Type: kind.URI, Title: kind.Title, Status: kind.Status, Detail: detail.Message,
		Code: detail.Code, Apps: detail.Apps, PullRequests: detail.PullRequests,
	}
	if refused, ok := errors.AsType[*huma.ErrorModel](err); ok && refused.Status < 500 {
		p.Errors = refused.Errors
	}
	return p
}

// There is one huma API per process: its own errors (a refused body or
// parameter, a response it could not write) are problems too, so the
// document and the answers name one error type. A failed request is logged
// where huma answers it (NewErrorWithContext); NewError also builds the
// error schema of every operation huma registers, which is no failure.
func init() {
	huma.NewError = func(status int, message string, errs ...error) huma.StatusError {
		return humaProblem(context.Background(), status, message, errs)
	}
	huma.NewErrorWithContext = func(ctx huma.Context, status int, message string, errs ...error) huma.StatusError {
		if ctx == nil {
			return huma.NewError(status, message, errs...)
		}
		p := humaProblem(ctx.Context(), status, message, errs)
		if p.Status >= http.StatusInternalServerError {
			slog.ErrorContext(ctx.Context(), "request failed", "status", p.Status, "code", p.Code)
		}
		return p
	}
}

// humaProblem is huma's error as a problem. A refused value is dropped from
// its location: for a missing or unexpected member it is the whole request,
// which can carry secrets.
func humaProblem(ctx context.Context, status int, message string, errs []error) *Problem {
	refused := &huma.ErrorModel{Status: status, Title: http.StatusText(status), Detail: message}
	for _, err := range errs {
		if err == nil {
			continue
		}
		detail := &huma.ErrorDetail{Message: err.Error()}
		if located, ok := err.(huma.ErrorDetailer); ok {
			detail = located.ErrorDetail()
		}
		refused.Errors = append(refused.Errors, &huma.ErrorDetail{Message: detail.Message, Location: detail.Location})
	}
	return newProblem(ctx, refused)
}

func (p *Problem) Error() string { return p.Detail }

// GetStatus is the response status (huma.StatusError).
func (p *Problem) GetStatus() int { return p.Status }

// ContentType is RFC 9457's media type (huma.ContentTypeFilter).
func (p *Problem) ContentType(string) string { return "application/problem+json" }
