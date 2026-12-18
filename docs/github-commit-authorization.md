# GitHub commit authorization

Set `githubOAuth.provider: github`, `githubOAuth.clientID` to the App's OAuth
client ID, and `githubOAuth.clientSecretRef.name` to a Secret in the release
namespace. The secret key defaults to `clientSecret` and can be set with
`githubOAuth.clientSecretRef.key`. Install the App on each GitOps
repository it may write, with Contents and Pull requests write permissions. The legacy `github.enabled` and `github.oauthClient.existingSecret`
settings still accept a Secret with `client-id` and `client-secret` keys.

The manager's OAuth authorization server needs a reachable HTTPS issuer.
Register `<issuer>/connect/github/callback` on the GitHub App and
`<issuer>/connect/github` on the IdP client. Route those endpoints to
model-manager. Set `oauth.encryptionKey` to the manager's own key and use
Valkey storage with a dedicated ACL user and key prefix to preserve grants
across pod restarts.

When a commit needs consent, model-manager sends an MCP URL elicitation.
Open the link, finish the sign-in and GitHub consent, then retry the call.
Clients without URL mode and REST callers receive an authorization refusal
without the connect URL. Subsequent commits use the grant stored for the
verified issuer and subject. The pull request uses the GitHub account that
consented.

During the migration, keep the existing `github.tokenExchange` settings so
callers with an existing muster grant can still commit. Model-manager tries
its own grant first and uses the broker when its own grant is missing. A
broker-only deployment continues to answer `grant_required` for callers
without a grant. See [model-manager #538](https://github.com/giantswarm/model-manager/issues/538).
