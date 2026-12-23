# Errors

A REST error is an [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem
(`application/problem+json`) with a stable `code`, which clients switch on. An
MCP tool error's text starts with the same code: `<code>: `. The codes that
servers share are documented in
[mcp-toolkit](https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md);
model-manager adds the ones below.

```json
{
  "type": "https://github.com/giantswarm/mcp-toolkit/blob/main/docs/problems.md#grant_required",
  "title": "Provider App grant required",
  "status": 403,
  "detail": "grant the GitHub App in muster",
  "code": "grant_required",
  "apps": ["github"]
}
```

Members besides the RFC's own:

- `code`: the code clients switch on.
- `errors`: on a refused request, each location that is wrong and why. The
  values sent are never repeated.
- `apps`: with `grant_required`, the provider Apps (muster's names) the person
  must grant.
- `pullRequests`: pull requests a commit opened before it was refused. They
  stay open.

A request that does not match the schema is a 422 `invalid_request`; any other
wrong request is a 400.

## already_exists

409. `create_model` names a ModelConfig that exists, also when the call is
repeated after the person entered the key. Nothing was changed.

## no_backend

412. No backend is registered on this installation.

## does_not_fit

412. The model or preset does not fit the node's free budget.
