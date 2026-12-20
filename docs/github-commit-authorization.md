# GitHub commit authorization

Set `github.oauth.client.id` to the App's OAuth
client ID, and `github.oauth.client.secretKeyRef.name` to a Secret in the release
namespace. The secret key defaults to `clientSecret` and can be set with
`github.oauth.client.secretKeyRef.key`. Install the App on each GitOps
repository it may write, with Contents and Pull requests write permissions. The legacy `github.enabled` and `github.oauthClient.existingSecret`
settings still accept a Secret with `client-id` and `client-secret` keys.

The manager's OAuth authorization server needs a reachable HTTPS issuer.
Register `<issuer>/connect/github/callback` on the GitHub App and
`<issuer>/oauth/callback` on the IdP client. Route those endpoints to
model-manager. Set `oauth.encryptionKey` to the manager's own key and set `oauth.storage`
to Valkey, with a dedicated ACL user and key prefix, to preserve grants
across pod restarts.

When a commit needs consent, model-manager sends an MCP URL elicitation.
Open the link, finish the sign-in and GitHub consent, then retry the call.
Clients without URL mode and REST callers receive an authorization refusal
without the connect URL. Subsequent commits use the grant stored for the
verified issuer and subject. The pull request uses the GitHub account that
consented.

MCP 2025-11-25 clients declare URL mode when they open a session. Route their
requests to the replica that opened the session, or run one replica.
MCP 2026-07-28 requests are stateless.

During the migration, keep the existing `github.oauth.tokenExchange` settings so
callers with an existing muster grant can still commit. Model-manager tries
its own grant first and uses the broker when its own grant is missing. A
broker-only deployment continues to answer `grant_required` for callers
without a grant. See [model-manager #538](https://github.com/giantswarm/model-manager/issues/538).
