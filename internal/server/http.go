// Package server assembles the single HTTP listener: health endpoints, the
// REST API, and the MCP streamable-HTTP endpoint (optionally behind OAuth).
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"

	"github.com/giantswarm/mcp-toolkit/health"
	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/model-manager/internal/api"
	"github.com/giantswarm/model-manager/internal/service"
)

// Config configures the listener.
type Config struct {
	Addr       string
	MCPEnabled bool
	MCPPath    string
	// Origins names the hosts a proxy forwards to the MCP endpoint and the
	// browser origins it trusts (httpx.OriginPolicyFromEnv); the hosts also
	// go to mcp-go's own DNS rebinding check.
	Origins httpx.OriginPolicy
	// ShutdownContext returns the application's shared dependency deadline.
	ShutdownContext func() context.Context
	// OAuth, when set, makes the server an OAuth 2.1 resource server: the MCP
	// endpoint and the REST API require a bearer token the platform IdP
	// issued (forwarded by muster / sent by the portal) or this server's own,
	// and every call carries the caller's identity. Off: anonymous, acting as
	// the ServiceAccount — only for a server nothing but a trusted proxy can
	// reach.
	OAuth        *OAuthConfig
	GitHubGrants *GitHubGrants
}

// Server is the assembled HTTP server.
type Server struct {
	http            *http.Server
	mcp             *mcpserver.StreamableHTTPServer
	oauth           *oauthRuntime
	log             *slog.Logger
	health          *health.Health
	shutdownContext func() context.Context
}

// New builds the server. rest serves /api/v1 and mcpSrv the MCP endpoint: the
// same operations, built from the same service and options.
func New(cfg Config, svc *service.Service, rest *api.REST, mcpSrv *mcpserver.MCPServer, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MCPPath == "" {
		cfg.MCPPath = "/mcp"
	}
	mux := http.NewServeMux()
	healthState := health.New()
	healthState.Mount(mux)
	mux.HandleFunc("GET /backendz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := svc.Ready(ctx); err != nil {
			http.Error(w, "backend unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	listener := &http.Server{
		Addr:              cfg.Addr,
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: MCP streams and long pulls outlive any fixed value.
		IdleTimeout: 120 * time.Second,
	}
	s := &Server{http: listener, log: log, health: healthState, shutdownContext: cfg.ShutdownContext}
	if cfg.OAuth != nil {
		o, err := newOAuth(*cfg.OAuth, cfg.MCPPath, log)
		if err != nil {
			return nil, err
		}
		o.register(mux)
		s.oauth = o
		if cfg.GitHubGrants != nil {
			if err := cfg.GitHubGrants.bind(o, mux); err != nil {
				o.shutdown(context.Background())
				return nil, err
			}
		}
	} else if cfg.GitHubGrants != nil {
		return nil, errors.New("GitHub App authorization requires OAuth")
	}

	// The REST API and the MCP endpoint answer the same callers, so both get
	// the same Host and Origin checks, body bound and authentication; the
	// health endpoints above stay open for the probes.
	protect := func(next http.Handler) (http.Handler, error) {
		protected, err := httpx.ProtectOriginWith(http.MaxBytesHandler(s.guard(next), maxBodyBytes), cfg.Origins)
		if err != nil {
			return nil, fmt.Errorf("%s / %s: %w", httpx.EnvAllowedHosts, httpx.EnvAllowedOrigins, err)
		}
		return protected, nil
	}
	restMux := http.NewServeMux()
	rest.Register(restMux)
	protectedREST, err := protect(restMux)
	if err != nil {
		return nil, err
	}
	mux.Handle(api.Prefix+"/", protectedREST)

	if cfg.MCPEnabled && mcpSrv != nil {
		// mcp-go reads a POST body whole before validating it
		// (CVE-2026-108859): the bound keeps that read to what the REST API accepts.
		options := []mcpserver.StreamableHTTPOption{
			mcpserver.WithStreamableHTTPServer(listener),
			mcpserver.WithEndpointPath(cfg.MCPPath),
			mcpserver.WithAllowedHosts(cfg.Origins.AllowedHosts...),
		}
		if cfg.GitHubGrants != nil {
			options = append(options, urlelicitationmcpgo.CallerBoundLegacySessionOptions(handler.AuthorizationContextID, time.Hour)...)
		} else {
			options = append(options, mcpserver.WithStateLess(true))
		}
		mcpHandler := mcpserver.NewStreamableHTTPServer(mcpSrv, options...)
		protectedMCP, err := protect(mcpHandler)
		if err != nil {
			return nil, err
		}
		mux.Handle(cfg.MCPPath, protectedMCP)
		s.mcp = mcpHandler
	}

	listener.Handler = tracing.HTTPHandler(mux, "model-manager", otelhttp.WithFilter(traceRequest))
	healthState.SetReady(true)
	return s, nil
}

// Connect URLs carry sealed links and callback codes in the query string.
func traceRequest(request *http.Request) bool {
	path := request.URL.Path
	return !strings.HasSuffix(path, "/connect/github") && !strings.HasSuffix(path, "/connect/github/callback")
}

// maxBodyBytes bounds a REST or MCP request body.
const maxBodyBytes = 1 << 20

// guard requires an authenticated caller when OAuth is on.
func (s *Server) guard(next http.Handler) http.Handler {
	if s.oauth == nil {
		return next
	}
	return s.oauth.protect(next)
}

// Handler exposes the mux (tests).
func (s *Server) Handler() http.Handler { return s.http.Handler }

// Run serves until ctx is done, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	servingContext, cancelServing := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelServing()
	stop := context.AfterFunc(ctx, func() {
		s.health.SetReady(false)
		cancelServing()
	})
	defer stop()
	s.log.Info("listening", "addr", s.http.Addr)
	shutdownContext := s.shutdownContext
	if shutdownContext == nil {
		shutdownContext = func() context.Context { return context.WithoutCancel(ctx) }
	}
	shutdown := s.http.Shutdown
	if s.mcp != nil {
		shutdown = s.mcp.Shutdown
	}
	err := httpx.RunWithShutdown(servingContext, s.http, 15*time.Second, shutdownContext, shutdown)
	s.health.SetReady(false)
	if err != nil {
		err = errors.Join(err, s.http.Close())
	}
	shutdownCtx, cancel := context.WithTimeout(shutdownContext(), 5*time.Second)
	defer cancel()
	if s.oauth != nil {
		s.oauth.shutdown(shutdownCtx)
	}
	if err != nil {
		return fmt.Errorf("http server: %w", err)
	}
	s.log.Info("server stopped")
	return nil
}
