package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/thirdparty"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/gitops"
)

type testGitHubGrantProvider struct {
	providers.Provider
	value string
}

func (p testGitHubGrantProvider) ExchangeCode(context.Context, string, string) (*oauth2.Token, error) {
	return &oauth2.Token{AccessToken: p.value, Expiry: time.Now().Add(time.Hour)}, nil
}

func (testGitHubGrantProvider) ValidateToken(context.Context, string) (*providers.UserInfo, error) {
	return &providers.UserInfo{ID: "github-account"}, nil
}

func TestGitHubGrantPersistsAcrossRuntimeRestart(t *testing.T) {
	address := os.Getenv("MODEL_MANAGER_TEST_VALKEY")
	if address == "" {
		t.Skip("MODEL_MANAGER_TEST_VALKEY is unset")
	}
	idp := newFakeIdP(t)
	environment := dexEnvironment(idp.issuer, idp.caFile)
	environment["OAUTH_ISSUER"] = "https://model-manager.example.test"
	environment["OAUTH_STORAGE_BACKEND"] = "valkey"
	environment["OAUTH_VALKEY_ADDR"] = address
	environment["OAUTH_VALKEY_KEY_PREFIX"] = "model-manager-test:" + rand.Text() + ":"
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	environment["OAUTH_ENCRYPTION_KEY"] = base64.StdEncoding.EncodeToString(key)
	settings := oauthSettings(t, environment)
	secret := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secret, []byte("fixture-client-secret"), 0600))
	grantValue := rand.Text()
	verified := make(chan string, 1)
	githubAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		verified <- r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"login":"alice-on-github"}`))
	}))
	t.Cleanup(githubAPI.Close)
	log := slog.New(slog.DiscardHandler)
	start := func() (*oauthRuntime, *GitHubGrants, *http.ServeMux) {
		runtime, err := newOAuth(OAuthConfig{Settings: settings}, "/mcp", log)
		require.NoError(t, err)
		t.Cleanup(func() { runtime.shutdown(context.WithoutCancel(t.Context())) })
		grants := &GitHubGrants{ClientID: "Iv1.fixture", ClientSecretFile: secret, APIURL: githubAPI.URL}
		mux := http.NewServeMux()
		require.NoError(t, grants.register(runtime, environment["OAUTH_ISSUER"], mux, log))
		return runtime, grants, mux
	}
	owner := providers.SubjectIdentifier{Issuer: idp.issuer, Subject: "alice"}
	user := &providers.UserInfo{Issuer: owner.Issuer, ID: owner.Subject, ClientID: "mcp-client"}
	caller := handler.ContextWithUserInfo(t.Context(), user)
	first, missing, mux := start()
	_, err = missing.User(caller)
	var required *gitops.ErrGrantRequired
	require.ErrorAs(t, err, &required)
	require.Contains(t, required.ConnectURL, environment["OAUTH_ISSUER"]+"/connect/github?link=")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, environment["OAUTH_ISSUER"]+"/connect/github", nil))
	require.Equal(t, http.StatusBadRequest, response.Code)

	keyRing, err := oauthconfig.NewThirdPartyGrantKeyRingFromEnv()
	require.NoError(t, err)
	seeder, err := thirdparty.NewGrants(thirdparty.GrantsConfig{
		Store: first.grantStore, KeyRing: keyRing, ConnectURL: missing.flow.URL,
		ClientRegistrations: []thirdparty.ClientRegistration{{Name: githubRegistration, Provider: testGitHubGrantProvider{value: grantValue}}},
	})
	require.NoError(t, err)
	require.NoError(t, seeder.ExchangeCode(t.Context(), thirdparty.GrantKey{Owner: owner, Client: githubRegistration}, "fixture-code", strings.Repeat("x", 43)))
	first.shutdown(t.Context())

	_, restarted, _ := start()
	grant, err := restarted.User(caller)
	require.NoError(t, err)
	require.Equal(t, "alice-on-github", grant.Login)
	require.Equal(t, "Bearer "+grantValue, <-verified)
	other := *user
	other.ID = "bob"
	_, err = restarted.User(handler.ContextWithUserInfo(t.Context(), &other))
	require.ErrorAs(t, err, &required)
	delegated := *user
	delegated.ActorSubject = "agent"
	_, err = restarted.User(handler.ContextWithUserInfo(t.Context(), &delegated))
	require.ErrorIs(t, err, backend.ErrForbidden)
	require.ErrorAs(t, grant.Refused(caller), &required)
	_, err = restarted.User(caller)
	require.ErrorAs(t, err, &required)
}
