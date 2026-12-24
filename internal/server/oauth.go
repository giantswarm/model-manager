package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"go.opentelemetry.io/otel"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/instrumentation"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/security"
	oauthserver "github.com/giantswarm/mcp-oauth/server"

	"github.com/giantswarm/model-manager/internal/api"
	"github.com/giantswarm/model-manager/internal/idtoken"
)

// OAuthConfig makes model-manager an OAuth 2.1 resource server (mcp-oauth) in
// front of the MCP endpoint and the REST API. The OpenID Provider people sign
// in with is the authority: on the Agent Platform, muster forwards the
// session's ID token byte-identical (MCPServer auth.forwardToken) and the
// portal sends the signed-in user's ID token through the gateway; both are
// validated against the provider's JWKS as a trusted issuer
// (OAUTH_TRUSTED_ISSUERS). The user mcp-oauth validated (providers.UserInfo)
// then travels with the request and, with DownstreamOAuth, so does their ID
// token: the Kubernetes API is called as the user.
type OAuthConfig struct {
	// Settings is mcp-oauth's configuration, read from the OAUTH_* variables
	// by mcp-oauth's oauthconfig.
	Settings oauthconfig.Settings
	// DownstreamOAuth puts the user's ID token on the request so Kubernetes
	// API calls are made as the user instead of the ServiceAccount (the
	// apiserver must trust the provider and the token's audience). The
	// ServiceAccount reconciles gateway routes separately. A request without
	// a provider ID token is refused (401).
	DownstreamOAuth bool
}

type oauthRuntime struct {
	server          *oauthserver.Server
	handler         *handler.Handler
	runtime         *oauthconfig.Runtime
	cleanup         func(context.Context) error
	downstreamOAuth bool
	log             *slog.Logger
}

func newOAuth(cfg OAuthConfig, mcpPath string, log *slog.Logger) (*oauthRuntime, error) {
	settings := cfg.Settings
	if settings.Server == nil {
		return nil, errors.New("oauth: no server settings")
	}
	settings.Logger = log
	settings.ProtectedPaths = append(settings.ProtectedPaths, api.Prefix, mcpPath)
	if settings.Instrumentation == nil {
		telemetry, err := instrumentation.New(instrumentation.Config{
			Enabled:       true,
			ServiceName:   "model-manager",
			MeterProvider: otel.GetMeterProvider(),
		})
		if err != nil {
			return nil, fmt.Errorf("OAuth instrumentation: %w", err)
		}
		settings.Instrumentation = telemetry
	}
	runtime, cleanup, err := oauthconfig.Setup(settings, oauthserver.WithAuditor(security.NewAuditor(log, true)))
	if err != nil {
		return nil, fmt.Errorf("oauth: %w", err)
	}
	log.Info("OAuth resource server enabled", "provider", providerName(settings), "issuer", settings.Server.Issuer,
		"trustedAudiences", settings.Server.TrustedAudiences, "trustedIssuers", len(settings.TrustedIssuers),
		"downstreamOAuth", cfg.DownstreamOAuth)
	return &oauthRuntime{server: runtime.Server, handler: runtime.Handler, runtime: runtime, cleanup: cleanup,
		downstreamOAuth: cfg.DownstreamOAuth, log: log}, nil
}

func providerName(settings oauthconfig.Settings) string {
	switch {
	case settings.Dex != nil:
		return "dex"
	case settings.Google != nil:
		return "google"
	default:
		return "none"
	}
}

func (o *oauthRuntime) register(mux *http.ServeMux) {
	o.handler.RegisterOAuthRoutes(mux, handler.OAuthRoutesOptions{IncludeMetadata: true})
}

// protect requires a valid bearer token (mcp-oauth ValidateToken: this
// server's own access tokens, or a forwarded ID token whose audience is
// trusted), which puts the validated user on the request. With
// DownstreamOAuth the request also needs the user's ID token
// (RequireProviderIDToken), which attachIDToken hands to the Kubernetes
// clients. A valid provider credential is required for request-scoped
// Kubernetes operations in that mode.
func (o *oauthRuntime) protect(next http.Handler) http.Handler {
	protected := o.logUser(next)
	if o.downstreamOAuth {
		protected = o.handler.RequireProviderIDToken(attachIDToken(protected))
	}
	return o.handler.ValidateToken(protected)
}

// logUser logs at debug level who a request authenticated as and how
// mcp-oauth validated the bearer.
func (o *oauthRuntime) logUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, ok := handler.UserInfoFromContext(r.Context()); ok && user != nil {
			o.log.DebugContext(r.Context(), "authenticated request", slog.Any("user", user), "token_source", user.TokenSource, "path", r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

// attachIDToken puts the user's ID token on the request for the Kubernetes
// clients: a forwarded ID token is the bearer itself; for a token this server
// issued, the provider's ID token stored with it. A request without one is
// refused.
func attachIDToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := handler.ProviderIDTokenFromContext(r.Context())
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(idtoken.ContextWith(r.Context(), token)))
	})
}

func (o *oauthRuntime) shutdown(ctx context.Context) {
	if err := o.cleanup(ctx); err != nil {
		o.log.Warn("oauth server shutdown", "error", err)
	}
}
