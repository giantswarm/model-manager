package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/providers/github"
	"github.com/giantswarm/mcp-oauth/thirdparty"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

// githubRegistration is the client registration name of the App's grants: the
// Client of their keys and the path segment of the connect URL,
// <issuer>/connect/github. Stored grants match only while it stays the same.
const githubRegistration = "github"

// GitHubGrants configures the GitHub App user authorization held by model-manager.
type GitHubGrants struct {
	ClientID         string
	ClientSecretFile string
	APIURL           string
	Fallback         gitops.GitHubUser

	oauth  *oauthRuntime
	grants *thirdparty.Grants
	client *http.Client
}

func (g *GitHubGrants) bind(oauth *oauthRuntime, mux *http.ServeMux) error {
	secret, err := os.ReadFile(g.ClientSecretFile)
	if err != nil || strings.TrimSpace(string(secret)) == "" {
		return errors.New("GitHub App client secret file is unreadable or empty")
	}
	client := &http.Client{
		Transport:     otelhttp.NewTransport(nil),
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	grants, err := oauth.runtime.RegisterThirdPartyGrants(mux, oauthconfig.ThirdPartyGrantsSettings{
		ResourceName: "model-manager",
		Clients: []oauthconfig.ThirdPartyClient{{
			Name:        githubRegistration,
			DisplayName: "GitHub",
			NewProvider: func(redirectURL string) (providers.Provider, error) {
				return github.NewProvider(&github.Config{
					ClientID:     g.ClientID,
					ClientSecret: strings.TrimSpace(string(secret)),
					RedirectURL:  redirectURL,
					HTTPClient:   client,
				})
			},
		}},
	})
	if err != nil {
		return fmt.Errorf("GitHub App authorization: %w", err)
	}
	g.oauth, g.grants, g.client = oauth, grants, client
	return nil
}

// User returns the GitHub App user token for a verified human caller.
func (g *GitHubGrants) User(ctx context.Context) (*gitops.GitHubUserAccessToken, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if !ok || user == nil {
		return nil, fmt.Errorf("%w: commit mode requires your verified platform identity", gitops.ErrAuthRequired)
	}
	if user.IsOBO() {
		return nil, fmt.Errorf("%w: only you can authorize a pull request in your name", backend.ErrForbidden)
	}
	owner, err := g.oauth.server.SubjectIdentifier(user)
	if err != nil {
		return nil, fmt.Errorf("%w: commit mode requires an issuer and subject", gitops.ErrAuthRequired)
	}
	key := thirdparty.GrantKey{Owner: owner, Client: githubRegistration}
	token, err := g.grants.Token(ctx, key)
	if required, ok := errors.AsType[*thirdparty.AuthorizationRequiredError](err); ok {
		if g.Fallback != nil && !gitops.GitHubConnectAccepted(ctx) {
			fallback, err := g.Fallback(ctx)
			if err == nil {
				g.oauth.log.DebugContext(ctx, "using GitHub broker grant")
				return fallback, nil
			}
			if _, missing := errors.AsType[*gitops.ErrGrantRequired](err); !missing {
				g.oauth.log.WarnContext(ctx, "GitHub broker grant lookup failed")
			}
		}
		return nil, &gitops.ErrGitHubConnectRequired{URL: required.ConnectURL}
	}
	if err != nil {
		g.oauth.log.WarnContext(ctx, "GitHub grant lookup failed", slog.String("registration", githubRegistration))
		return nil, fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
	}
	verified, err := verifyGitHubUser(ctx, g.client, g.APIURL, token.AccessToken)
	if errors.Is(err, errGitHubTokenRejected) {
		err = g.grants.TokenRejected(ctx, key, token.AccessToken)
		if required, ok := errors.AsType[*thirdparty.AuthorizationRequiredError](err); ok {
			return nil, &gitops.ErrGitHubConnectRequired{URL: required.ConnectURL}
		}
		return nil, fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
	}
	if err == nil {
		g.oauth.log.DebugContext(ctx, "using model-manager GitHub grant")
	}
	return verified, err
}
