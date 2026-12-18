package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers/github"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/giantswarm/mcp-oauth/thirdparty"
	"github.com/giantswarm/mcp-oauth/thirdparty/connect"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

const githubRegistration = "github"

// GitHubGrants configures the GitHub App user authorization held by model-manager.
type GitHubGrants struct {
	ClientID         string
	ClientSecretFile string
	APIURL           string
	Fallback         gitops.GitHubUser

	oauth  *oauthRuntime
	grants *thirdparty.Grants
	flow   *connect.Flow
	client *http.Client
}

func (g *GitHubGrants) bind(oauth *oauthRuntime, issuer string, mux *http.ServeMux) error {
	secret, err := os.ReadFile(g.ClientSecretFile)
	if err != nil || strings.TrimSpace(string(secret)) == "" {
		return errors.New("GitHub App client secret file is unreadable or empty")
	}
	base, err := url.Parse(issuer)
	if err != nil {
		return errors.New("invalid OAuth issuer for GitHub App authorization")
	}
	grantKeys, err := oauthconfig.NewThirdPartyGrantKeyRingFromEnv()
	if err != nil {
		return fmt.Errorf("GitHub grant key: %w", err)
	}
	connectKeys, err := oauthconfig.NewThirdPartyConnectKeyRingFromEnv()
	if err != nil {
		return fmt.Errorf("GitHub connect key: %w", err)
	}
	auditor := security.NewAuditor(oauth.log, true)
	flow, err := connect.New(connect.Config{
		Issuer:       base,
		ResourceName: "model-manager",
		Identity:     oauth.server,
		KeyRing:      connectKeys,
		Auditor:      auditor,
		Logger:       oauth.log,
	})
	if err != nil {
		return err
	}
	redirectURL, err := flow.RedirectURL(githubRegistration)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport:     otelhttp.NewTransport(nil),
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	provider, err := github.NewProvider(&github.Config{
		ClientID:     g.ClientID,
		ClientSecret: strings.TrimSpace(string(secret)),
		RedirectURL:  redirectURL,
		HTTPClient:   client,
	})
	if err != nil {
		return fmt.Errorf("GitHub App provider: %w", err)
	}
	grants, err := thirdparty.NewGrants(thirdparty.GrantsConfig{
		Store:   oauth.grantStore(),
		KeyRing: grantKeys,
		ClientRegistrations: []thirdparty.ClientRegistration{
			{Name: githubRegistration, Provider: provider, DisplayName: "GitHub"},
		},
		Auditor:    auditor,
		ConnectURL: flow.URL,
	})
	if err != nil {
		return err
	}
	if err := flow.Handle(mux, grants); err != nil {
		return err
	}
	g.oauth, g.grants, g.flow, g.client = oauth, grants, flow, client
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
		if _, err := g.grants.DeleteInvalid(ctx, key, token.AccessToken); err != nil {
			return nil, fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
		}
		link, err := g.flow.URL(key)
		if err != nil {
			return nil, fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
		}
		return nil, &gitops.ErrGitHubConnectRequired{URL: link}
	}
	if err == nil {
		g.oauth.log.DebugContext(ctx, "using model-manager GitHub grant")
	}
	return verified, err
}
