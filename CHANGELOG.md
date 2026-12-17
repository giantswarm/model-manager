# Changelog

The changes of each release are in its notes on GitHub Releases:
<https://github.com/giantswarm/model-manager/releases>

## Unreleased

### Changed

- `list_models` and `get_model` now read the models agents can call. Use `list_downloaded_models` and `get_downloaded_model` for cached weights, and `list_served_models` for active rollouts.
- REST `/api/v1/model-configs` and `/api/v1/model-configs/{name}` read model configuration. REST `/api/v1/models` and `/api/v1/models/{name}` only return downloaded models.
