package api

import (
	"context"
	"errors"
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
// "error" member, MCP as the code its text starts with.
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
		detail.Apps = []string{grant.App}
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

// problem is a REST error answer: RFC 9457 problem details whose error
// member carries the code, message, apps and pull requests classify gives,
// the same members as the MCP error.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Errors locate what a refused request got wrong.
	Errors []*huma.ErrorDetail `json:"errors,omitempty"`
	Err    errorDetail         `json:"error"`
}

func newProblem(ctx context.Context, err error) *problem {
	status, detail := classify(ctx, err)
	p := &problem{Type: "about:blank", Title: http.StatusText(status), Status: status, Detail: detail.Message, Err: detail}
	if refused, ok := errors.AsType[*huma.ErrorModel](err); ok && refused.Status < 500 {
		p.Errors = refused.Errors
	}
	return p
}

func (p *problem) Error() string { return p.Detail }

// GetStatus is the response status (huma.StatusError).
func (p *problem) GetStatus() int { return p.Status }

// ContentType is RFC 9457's media type (huma.ContentTypeFilter).
func (p *problem) ContentType(string) string { return "application/problem+json" }
