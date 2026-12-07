package api

import (
	"errors"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
	"github.com/giantswarm/model-manager/internal/jobs"
	"github.com/giantswarm/model-manager/internal/service"
)

// apiError is a failed operation as both transports answer it: the HTTP
// status and code REST sends, the code MCP prefixes its text with, and the
// message neither may enrich with upstream detail.
type apiError struct {
	Status  int
	Code    string
	Message string
	// Apps are the provider Apps (muster's names) the person must grant,
	// with code grant_required.
	Apps []string
	// PullRequests are the pull requests a refused commit opened before the
	// refusal: they stay open.
	PullRequests []string
}

// classify is the one mapping from a domain error to its answer.
func classify(err error) apiError {
	status, code := statusFor(err)
	failure := apiError{Status: status, Code: code, Message: publicErrorMessage(err), PullRequests: openedPullRequests(err)}
	if grant, ok := errors.AsType[*gitops.ErrGrantRequired](err); ok {
		failure.Apps = []string{grant.App}
	}
	return failure
}

// statusFor maps domain errors to HTTP status and a stable code clients can
// switch on.
//
// Only a rejection of the caller's own bearer is a 401 (RFC 6750 §3.1
// invalid_token); mcp-oauth's ValidateToken adds the WWW-Authenticate
// challenge RFC 9110 requires on it. A GitHub credential missing or refused
// is a 403: it is not the token presented to this server, so a challenge
// that sends the client back for a new one would not fix it.
func statusFor(err error) (int, string) {
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized {
		return http.StatusRequestEntityTooLarge, "request_too_large"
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
