package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/giantswarm/mcp-oauth/thirdparty"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

const managerIssuer = "https://manager.example.test"

var jane = &providers.UserInfo{ID: "jane", Issuer: "https://dex.example.test"}

// fakeGitHub answers GitHub's token endpoint and REST API for the tokens it
// accepts.
type fakeGitHub struct {
	accepted map[string]bool
}

func (f *fakeGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	f.serve(response, request)
	return response.Result(), nil
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Host == "github.com" && r.URL.Path == "/login/oauth/access_token":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "jane-token", "token_type": "bearer", "refresh_token": "jane-refresh", "expires_in": 28800})
	case !f.accepted[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]:
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/user":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "login": "jane", "email": "jane@example.test"})
	case r.URL.Path == "/user/emails":
		_ = json.NewEncoder(w).Encode([]map[string]any{{"email": "jane@example.test", "primary": true, "verified": true}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// newGitHubGrants binds grants whose GitHub calls go to github.
func newGitHubGrants(t *testing.T, github *fakeGitHub, fallback gitops.GitHubUser) (*GitHubGrants, *http.ServeMux) {
	t.Helper()
	key, err := security.GenerateKey()
	require.NoError(t, err)
	runtime, err := newOAuth(OAuthConfig{Settings: oauthSettings(t, map[string]string{
		"OAUTH_ISSUER": managerIssuer, "OAUTH_PROVIDER": "google", "OAUTH_GOOGLE_CLIENT_ID": "client",
		"OAUTH_GOOGLE_CLIENT_SECRET": "test-secret", "OAUTH_GOOGLE_REDIRECT_URL": managerIssuer + "/oauth/callback",
		"OAUTH_ENCRYPTION_KEY": security.KeyToBase64(key),
	})}, "/mcp", slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() { runtime.shutdown(context.WithoutCancel(t.Context())) })

	secretFile := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secretFile, []byte("app-secret\n"), 0o600))
	defaultTransport := http.DefaultTransport
	http.DefaultTransport = github
	t.Cleanup(func() { http.DefaultTransport = defaultTransport })

	grants := &GitHubGrants{ClientID: "app-client", ClientSecretFile: secretFile, Fallback: fallback}
	mux := http.NewServeMux()
	require.NoError(t, grants.bind(runtime, mux))
	return grants, mux
}

func as(t *testing.T, user *providers.UserInfo) context.Context {
	return handler.ContextWithUserInfo(t.Context(), user)
}

func requireConnect(t *testing.T, err error) {
	t.Helper()
	required, ok := errors.AsType[*gitops.ErrGitHubConnectRequired](err)
	require.True(t, ok, "got %v", err)
	require.True(t, strings.HasPrefix(required.URL, managerIssuer+"/connect/github?"), required.URL)
}

func TestGitHubGrantsAskForTheGrantThenUseIt(t *testing.T) {
	github := &fakeGitHub{accepted: map[string]bool{"jane-token": true}}
	grants, mux := newGitHubGrants(t, github, nil)

	_, err := grants.User(as(t, jane))
	requireConnect(t, err)
	required, _ := errors.AsType[*gitops.ErrGitHubConnectRequired](err)
	connect := httptest.NewRecorder()
	mux.ServeHTTP(connect, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(required.URL, managerIssuer), nil))
	require.Equal(t, http.StatusFound, connect.Code, "the connect URL starts the identity sign-in")
	require.True(t, strings.HasPrefix(connect.Header().Get("Location"), "https://accounts.google.com/"), connect.Header().Get("Location"))

	key := thirdparty.GrantKey{Owner: providers.SubjectIdentifier{Issuer: jane.Issuer, Subject: jane.ID}, Client: githubRegistration}
	require.NoError(t, grants.grants.ExchangeCode(t.Context(), key, "code", oauth2.GenerateVerifier()))
	user, err := grants.User(as(t, jane))
	require.NoError(t, err)
	require.Equal(t, &gitops.GitHubUserAccessToken{Login: "jane", Token: "jane-token"}, user)

	github.accepted["jane-token"] = false
	_, err = grants.User(as(t, jane))
	requireConnect(t, err)
	_, err = grants.grants.Token(t.Context(), key)
	_, deleted := errors.AsType[*thirdparty.AuthorizationRequiredError](err)
	require.True(t, deleted, "the refused grant is kept: %v", err)
}

func TestGitHubGrantsFallBackToTheBrokerUntilTheConnectURLWasAccepted(t *testing.T) {
	broker := &gitops.GitHubUserAccessToken{Login: "jane", Token: "broker-token"}
	grants, _ := newGitHubGrants(t, &fakeGitHub{}, func(context.Context) (*gitops.GitHubUserAccessToken, error) { return broker, nil })

	user, err := grants.User(as(t, jane))
	require.NoError(t, err)
	require.Equal(t, broker, user)

	_, err = grants.User(gitops.WithGitHubConnectAccepted(as(t, jane)))
	requireConnect(t, err)
}

func TestGitHubGrantsRefuseAnAgentAndAnUnverifiedCaller(t *testing.T) {
	grants, _ := newGitHubGrants(t, &fakeGitHub{}, nil)

	_, err := grants.User(as(t, &providers.UserInfo{ID: "jane", Issuer: jane.Issuer, ActorSubject: "agent"}))
	require.ErrorIs(t, err, backend.ErrForbidden)

	_, err = grants.User(t.Context())
	require.ErrorIs(t, err, gitops.ErrAuthRequired)
}
