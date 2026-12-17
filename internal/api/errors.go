package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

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
func classify(ctx context.Context, err error) (int, errorDetail) {
	status, code := statusFor(err)
	detail := errorDetail{Code: code, Message: publicErrorMessage(err), PullRequests: openedPullRequests(err)}
	if _, callerToken := idtoken.FromContext(ctx); status == http.StatusUnauthorized && !callerToken {
		status, detail.Code, detail.Message = http.StatusBadGateway, "backend_error", "backend request failed"
	}
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		if grant.App != "" {
			detail.Apps = []string{grant.App}
		}
		detail.ConnectURL = grant.ConnectURL
	}
	return status, detail
}

// statusFor maps domain errors to HTTP status and a stable code clients can
// switch on.
//
// A 401 leaves through mcp-oauth's ValidateToken, which adds the
// WWW-Authenticate challenge RFC 9110 Section 15.5.2 requires. A GitHub
// authorization missing or refused is a 403: it is not the token presented to
// this server, so a challenge that sends the client back for a new one would
// not fix it.
func statusFor(err error) (int, string) {
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
		return http.StatusRequestEntityTooLarge, "request_too_large"
	}
	if refused, ok := errors.AsType[*huma.ErrorModel](err); ok {
		// huma answered before or after the operation, with the status it
		// has written: a body over the bound, a body or parameter that is
		// not JSON (400) or does not match its schema (422, an unknown
		// member included), or a response it could not write.
		switch {
		case refused.Status == http.StatusRequestEntityTooLarge:
			return refused.Status, "request_too_large"
		case refused.Status >= 400 && refused.Status < 500:
			return refused.Status, "invalid_request"
		default:
			return max(refused.Status, http.StatusInternalServerError), "backend_error"
		}
	}
	switch {
	case errors.Is(err, jobs.ErrIdentityRequired):
		// The bearer is valid but names no single client or actor; signing in
		// again with the same client cannot change that.
		return http.StatusForbidden, "forbidden"
	case apierrors.IsUnauthorized(err):
		return http.StatusUnauthorized, "invalid_token"
	case errors.Is(err, backend.ErrNotFound), errors.Is(err, jobs.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, backend.ErrNoBackend):
		return http.StatusPreconditionFailed, "no_backend"
	case errors.Is(err, backend.ErrInvalid):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, backend.ErrUnsupported):
		return http.StatusNotImplemented, "unsupported"
	case isGrantRequired(err):
		// The bearer is valid; the person has not granted a provider App.
		return http.StatusForbidden, statusGrantRequired
	case errors.Is(err, gitops.ErrAuthRequired):
		return http.StatusForbidden, "auth_required"
	case errors.Is(err, gitops.ErrRepositoryUnavailable):
		return http.StatusPreconditionFailed, "repository_unavailable"
	case errors.Is(err, backend.ErrGitOpsOwned):
		return http.StatusConflict, "gitops_owned"
	case errors.Is(err, backend.ErrConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, backend.ErrUnfit):
		return http.StatusPreconditionFailed, "does_not_fit"
	case errors.Is(err, backend.ErrUnavailable), errors.Is(err, jobs.ErrShuttingDown):
		return http.StatusServiceUnavailable, "unavailable"
	case errors.Is(err, backend.ErrForbidden), apierrors.IsForbidden(err):
		// The cluster refused the caller: their own RBAC decides, not a
		// broken backend, so a client must not retry it.
		return http.StatusForbidden, "forbidden"
	default:
		return http.StatusBadGateway, "backend_error"
	}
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
	status, _ := statusFor(err)
	if status >= http.StatusInternalServerError {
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

// problemTypes is where every problem type is documented: a problem's type
// is this page's anchor for its code (RFC 9457 Section 3.1.1).
const problemTypes = "https://github.com/giantswarm/model-manager/blob/main/docs/errors.md#"

// problemTitles are each problem type's title, which RFC 9457 Section 3.1.3
// keeps the same for every occurrence of the type, whatever its status.
// docs/errors.md has a section for each code.
var problemTitles = map[string]string{
	"invalid_request":        "Invalid request",
	"request_too_large":      "Request too large",
	"invalid_token":          "Token refused by the Kubernetes API",
	"forbidden":              "Forbidden by the cluster",
	statusGrantRequired:      "Provider App grant required",
	"auth_required":          "GitHub authorization required",
	"not_found":              "Not found",
	"conflict":               "Conflict",
	"gitops_owned":           "Applied from git by Flux",
	"no_backend":             "No backend registered",
	"repository_unavailable": "Repository unavailable",
	"does_not_fit":           "Does not fit",
	"unsupported":            "Unsupported",
	"backend_error":          "Backend error",
	"unavailable":            "Unavailable",
}

// problem is a REST error answer: RFC 9457 problem details whose type names
// the code classify gives, with the code, apps and pull requests as extension
// members, the same members as the MCP error.
type problem struct {
	Type   string `json:"type" doc:"The problem type: docs/errors.md's anchor for code"`
	Title  string `json:"title" doc:"The problem type's summary, the same for every occurrence"`
	Status int    `json:"status" doc:"HTTP status code"`
	Detail string `json:"detail,omitempty" doc:"What failed, without upstream details"`
	// Errors locate what a refused request got wrong.
	Errors       []*huma.ErrorDetail `json:"errors,omitempty" doc:"Where a refused request is wrong"`
	Code         string              `json:"code" doc:"Stable error code clients switch on, the last segment of type: not_found, conflict, grant_required, ..."`
	Apps         []string            `json:"apps,omitempty" doc:"With grant_required: the provider Apps (muster's names) the person must grant"`
	ConnectURL   string              `json:"connectURL,omitempty" doc:"With grant_required: the GitHub connect URL for the caller"`
	PullRequests []string            `json:"pullRequests,omitempty" doc:"Pull requests a commit opened before it was refused: they stay open"`
}

func newProblem(ctx context.Context, err error) *problem {
	status, detail := classify(ctx, err)
	p := &problem{
		Type: problemTypes + detail.Code, Title: problemTitles[detail.Code], Status: status, Detail: detail.Message,
		Code: detail.Code, Apps: detail.Apps, ConnectURL: detail.ConnectURL, PullRequests: detail.PullRequests,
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
func humaProblem(ctx context.Context, status int, message string, errs []error) *problem {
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

func (p *problem) Error() string { return p.Detail }

// GetStatus is the response status (huma.StatusError).
func (p *problem) GetStatus() int { return p.Status }

// ContentType is RFC 9457's media type (huma.ContentTypeFilter).
func (p *problem) ContentType(string) string { return "application/problem+json" }
