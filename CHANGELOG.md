# Changelog

The changes of each release are in its notes on GitHub Releases:
<https://github.com/giantswarm/model-manager/releases>

This file is not updated any more: a pull request does not edit it. The
pull request title is the release note.
## Unreleased

### Added

- `jobs.shared` keeps hosting jobs in the Valkey of `oauth.storage`, so every replica reports and cancels a job whichever replica runs it.

- `replace_model_key` and its REST endpoint enter a new key and update the selected model to use it in apply or commit mode.

- `create_model` can open a secure key entry form through credential-api in apply and commit modes.

- `set_default_model` and its REST endpoint select an existing ModelConfig as the default in its namespace.

- `create_model` and `update_model` and their REST endpoints create and edit agent model configurations in apply or GitOps commit mode. They accept existing key Secret references and support ChatGPT subscription model configurations.

### Changed

- The chart depends on helm-mcp-lib 0.12.3 and its values schema takes the library's blocks (`oauth`, `muster.mcpServer`, `networkPolicy`, `ciliumNetworkPolicy`, `observability.metrics`, `observability.otel`, `mcp`, `httpRoute`) unchanged, so the values layout matches workspace-manager and skill-manager. `muster.mcpServer.auth.forwardToken` is now set explicitly to `true`, the library's default.
- The chart depends on helm-mcp-lib 0.14.0: the OAuth state store, the people's GitHub grants included, moves from `oauth.authorizationServer.storage` to `oauth.storage`. The old key is read while `oauth.storage` is unset; setting both fails to render.
- `list_models` and `get_model` now read the models agents can call. Use `list_downloaded_models` and `get_downloaded_model` for cached weights, and `list_served_models` for active rollouts.
- REST `/api/v1/model-configs` and `/api/v1/model-configs/{name}` read model configuration. REST `/api/v1/models` and `/api/v1/models/{name}` only return downloaded models.

### Fixed

- `check_model_fit` reads a model image from the registry its `storageUri` names, an in-cluster mirror included, and follows a redirect, token realm or blob location on another host to public addresses only. It no longer uses `HTTP_PROXY` or `HTTPS_PROXY` for these reads, and a failed read gives the registry's status code, never what the registry answered. With a mirror that sends blob reads to a private address, the fit check uses the preset's numbers and skips the download size, KV cache and compute capability checks.
