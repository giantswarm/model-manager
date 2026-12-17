# Errors

A REST error is an [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem
(`application/problem+json`). Its `type` is this page's anchor for its code,
and `code` repeats that code, the last segment of `type`. `title` is the
type's summary, the same for every occurrence (RFC 9457 Section 3.1.3);
`status` may differ, as each section says. The MCP tools answer
the same code: a tool error's text starts with `<code>: `.

```json
{
  "type": "https://github.com/giantswarm/model-manager/blob/main/docs/errors.md#grant_required",
  "title": "Provider App grant required",
  "status": 403,
  "detail": "grant the GitHub App in muster",
  "code": "grant_required",
  "apps": ["github"]
}
```

Members besides the RFC's own:

- `code`: the code below, which clients switch on.
- `errors`: on a refused request, each location that is wrong and why. The
  values sent are never repeated.
- `apps`: with `grant_required`, the provider Apps (muster's names) the person
  must grant.
- `connectURL`: in a REST `grant_required` response, the URL for the caller to connect GitHub
  to model-manager when it holds its own grants.
- `pullRequests`: pull requests a commit opened before it was refused. They
  stay open.

## invalid_request

400 or 422. The request is wrong: a body that is not JSON (400), a member that
does not match the schema or is unknown (422), or a value the operation
refuses (400). Fix the request; repeating it changes nothing.

## request_too_large

413. The body is over 1 MiB.

## invalid_token

401. The Kubernetes API refused the caller's own token. The answer carries
mcp-oauth's `WWW-Authenticate` challenge: sign in again.

## forbidden

403. The cluster's RBAC refused the caller, or the caller's token names no
single client or actor. Signing in again does not change it.

## grant_required

403. The person has not granted the provider App the operation needs. For
server-held grants, MCP can request URL elicitation and REST includes
`connectURL`. With token exchange, `apps` identifies the App in muster.

## auth_required

403. A commit has no usable GitHub authorization of the person.

## not_found

404. No such model, job or backend document.

## conflict

409. The request conflicts with what exists: a reference several backends
hold (name the backend), a served preset with other settings, a ModelConfig
others still reference.

## gitops_owned

409. Flux applies the object from git, so a live write would be undone. Use
mode `commit`, or change it in its source.

## no_backend

412. No backend is registered on this installation.

## repository_unavailable

412. The GitHub App does not reach the repository a commit goes to.

## does_not_fit

412. The model or preset does not fit the node's free budget.

## unsupported

501. The backend or this server does not offer the operation, such as delete
on lmstudio or mode `commit` without GitHub.

## backend_error

502, or another 5xx. A backend failed. Its details are logged, not answered.

## unavailable

503. The backend is not ready, or model-manager is shutting down. Retry later.
