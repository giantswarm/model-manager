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

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

const githubRegistration = "github"

// GitHubGrants keeps each person's GitHub App grant in the OAuth runtime's store.
type GitHubGrants struct {
	ClientID         string
	ClientSecretFile string
	APIURL           string

	identity *oauthRuntime
	grants   *thirdparty.Grants
	flow     *connect.Flow
	client   *http.Client
	log      *slog.Logger
}

func (g *GitHubGrants) register(runtime *oauthRuntime, issuer string, mux *http.ServeMux, log *slog.Logger) error {
	secret, err := os.ReadFile(g.ClientSecretFile)
	if err != nil || strings.TrimSpace(string(secret)) == "" {
		return errors.New("GitHub App client secret file is unreadable or empty")
	}
	base, err := url.Parse(issuer)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return errors.New("GitHub connect requires an HTTPS OAuth issuer")
	}
	grantKeys, err := oauthconfig.NewThirdPartyGrantKeyRingFromEnv()
	if err != nil {
		return err
	}
	connectKeys, err := oauthconfig.NewThirdPartyConnectKeyRingFromEnv()
	if err != nil {
		return err
	}
	auditor := security.NewAuditor(log, true)
	flow, err := connect.New(connect.Config{
		Issuer: base, ResourceName: "model-manager", Identity: runtime.server,
		KeyRing: connectKeys, Auditor: auditor, Logger: log,
	})
	if err != nil {
		return err
	}
	callback, err := flow.RedirectURL(githubRegistration)
	if err != nil {
		return err
	}
	provider, err := github.NewProvider(&github.Config{
		ClientID: g.ClientID, ClientSecret: strings.TrimSpace(string(secret)), RedirectURL: callback,
	})
	if err != nil {
		return fmt.Errorf("GitHub provider: %w", err)
	}
	grants, err := thirdparty.NewGrants(thirdparty.GrantsConfig{
		Store: runtime.grantStore, KeyRing: grantKeys, Auditor: auditor, ConnectURL: flow.URL,
		ClientRegistrations: []thirdparty.ClientRegistration{{Name: githubRegistration, Provider: provider, DisplayName: "GitHub"}},
	})
	if err != nil {
		return err
	}
	if err := flow.Handle(mux, grants); err != nil {
		return err
	}
	g.identity, g.grants, g.flow, g.log = runtime, grants, flow, log
	g.client = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return nil
}

// User looks up the current person's grant and verifies their GitHub login.
func (g *GitHubGrants) User(ctx context.Context) (*gitops.GitHubUserAccessToken, error) {
	user, ok := handler.UserInfoFromContext(ctx)
	if !ok || user == nil {
		return nil, fmt.Errorf("%w: commit mode requires your verified platform identity", gitops.ErrAuthRequired)
	}
	if user.IsOBO() {
		return nil, fmt.Errorf("%w: only you can authorize pull requests made as you", backend.ErrForbidden)
	}
	owner, err := g.identity.server.SubjectIdentifier(user)
	if err != nil {
		return nil, fmt.Errorf("%w: commit mode requires your verified platform identity", gitops.ErrAuthRequired)
	}
	key := thirdparty.GrantKey{Owner: owner, Client: githubRegistration}
	token, err := g.grants.Token(ctx, key)
	if required, ok := errors.AsType[*thirdparty.AuthorizationRequiredError](err); ok {
		return nil, githubConnectRequired(required.ConnectURL)
	}
	if err != nil {
		g.log.WarnContext(ctx, "reading the GitHub grant failed")
		return nil, fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
	}
	renew := func(ctx context.Context) error {
		if _, err := g.grants.DeleteInvalid(ctx, key, token.AccessToken); err != nil {
			return fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
		}
		connectURL, err := g.flow.URL(key)
		if err != nil {
			return fmt.Errorf("%w: GitHub authorization is unavailable", backend.ErrUnavailable)
		}
		return githubConnectRequired(connectURL)
	}
	githubUser, err := verifyGitHubUser(ctx, g.client, g.APIURL, token.AccessToken, func() error { return renew(ctx) })
	if err != nil {
		return nil, err
	}
	githubUser.Refused = renew
	return githubUser, nil
}

func githubConnectRequired(connectURL string) error {
	return &gitops.ErrGrantRequired{ConnectURL: connectURL, Reason: "Connect GitHub to model-manager to open the pull request as you."}
}
