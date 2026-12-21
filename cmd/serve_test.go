package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	oauthvalkey "github.com/giantswarm/mcp-oauth/storage/valkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/giantswarm/model-manager/internal/backend"
	"github.com/giantswarm/model-manager/internal/backend/kserve"
)

func TestNewJobStoreBoundsStartupRetries(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	store, closeStore, err := newJobStore(t.Context(), &oauthvalkey.Config{
		Address:          address,
		OperationTimeout: 25 * time.Millisecond,
		StartupTimeout:   50 * time.Millisecond,
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, store)
	require.Nil(t, closeStore)
}

// remoteKServeDocument is a kserve document whose target is a workload
// cluster, with a CA that parses (the apiserver is never dialled here).
func remoteKServeDocument(t *testing.T) *backend.Document {
	t.Helper()
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	indented := "        " + strings.ReplaceAll(strings.TrimSpace(string(ca)), "\n", "\n        ")
	doc, err := backend.ParseDocument([]byte(`
apiVersion: agent-platform.giantswarm.io/v1alpha1
kind: ModelBackend
spec:
  kind: kserve
  source: cluster-manager
  kserve:
    target:
      cluster: gpu01
      organization: giantswarm
      apiServer: ` + srv.URL + `
      caBundle: |
` + indented + `
      servingNamespace: model-serving
`))
	require.NoError(t, err)
	return doc
}

// TestBackendBuilderRemoteTarget: a remote target is built only as the caller
// (downstream OAuth) and only with the pod inventory, each refusal naming why.
func TestBackendBuilderRemoteTarget(t *testing.T) {
	backend.Register(backend.NameKServe, kserve.Factory)
	doc := remoteKServeDocument(t)
	base := func(mode string) backend.Options {
		return backend.Options{KServe: backend.KServeOptions{
			Clientset:     kubefake.NewSimpleClientset(),
			Dynamic:       dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
			InventoryMode: mode,
		}}
	}
	log := slog.New(slog.DiscardHandler)

	_, err := backendBuilder(base(kserve.InventoryModePod), false, log)(doc, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kserve target gpu01: --downstream-oauth is off")
	assert.Contains(t, err.Error(), "every call there would be anonymous")

	_, err = backendBuilder(base(kserve.InventoryModeDaemonSet), true, log)(doc, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inventory mode daemonset dials the cache agents' pod IPs")

	b, err := backendBuilder(base(kserve.InventoryModePod), true, log)(doc, "")
	require.NoError(t, err)
	assert.Equal(t, &backend.Target{Cluster: "gpu01", Organization: "giantswarm"}, backend.TargetOf(b))
}

func TestValidateGitHubExchange(t *testing.T) {
	exchange := func() *serveOptions {
		return &serveOptions{oauthEnabled: true, downstreamOAuth: true,
			githubExchangeEndpoint: "https://broker.example.com/token", githubExchangeAudience: "model-manager-app",
			githubExchangeClientFile: "/mounted/client-id", githubExchangeSecretFile: "/mounted/client-secret"}
	}
	require.NoError(t, validateGitHubExchange(&serveOptions{}, true))
	require.NoError(t, validateGitHubExchange(exchange(), true), "the client ID file stands in for the client ID flag")

	o := exchange()
	o.githubExchangeClient, o.githubExchangeClientFile = "model-manager", ""
	require.NoError(t, validateGitHubExchange(o, true))

	o = exchange()
	o.githubExchangeClientFile = ""
	require.Error(t, validateGitHubExchange(o, true), "neither client ID flag nor file")

	o = exchange()
	o.githubExchangeAudience = ""
	require.Error(t, validateGitHubExchange(o, true))

	o = exchange()
	o.downstreamOAuth = false
	require.Error(t, validateGitHubExchange(o, true))
	require.Error(t, validateGitHubExchange(exchange(), false), "the subject token must be a Dex token")

	require.Error(t, validateGitHubExchange(&serveOptions{githubExchangeAudience: "model-manager-app"}, true), "exchange options without an endpoint")
}

func TestWarnDeprecatedOAuthOptions(t *testing.T) {
	tests := []struct {
		name     string
		options  serveOptions
		wantWarn string
	}{
		{name: "allow-private-oauth-urls set", options: serveOptions{dexAllowPrivateIP: true}, wantWarn: "--allow-private-oauth-urls (MODEL_MANAGER_OAUTH_ALLOW_PRIVATE_URLS) has no effect"},
		{name: "sso-allow-private-ips set", options: serveOptions{ssoAllowPrivateIPs: true}, wantWarn: "--sso-allow-private-ips (SSO_ALLOW_PRIVATE_IPS) has no effect"},
		{name: "none set"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			warnDeprecatedOAuthOptions(&tc.options, slog.New(slog.NewTextHandler(&output, nil)))
			if tc.wantWarn == "" {
				assert.Empty(t, output.String())
				return
			}
			assert.Contains(t, output.String(), tc.wantWarn)
		})
	}
}

// The URL elicitor needs OAuth, which names the caller its requestState is
// sealed for, and the request state key.
func TestURLElicitor(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	t.Setenv("OAUTH_ENCRYPTION_KEY", "")
	t.Setenv("OAUTH_ENCRYPTION_KEY_FILE", "")

	elicitor, err := (&serveOptions{oauthEnabled: true}).urlElicitor(log)
	require.NoError(t, err)
	require.Nil(t, elicitor, "no request state key")

	key := make([]byte, 32)
	rand.Read(key)
	t.Setenv("OAUTH_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(key))
	elicitor, err = (&serveOptions{}).urlElicitor(log)
	require.NoError(t, err)
	require.Nil(t, elicitor, "no OAuth")

	elicitor, err = (&serveOptions{oauthEnabled: true}).urlElicitor(log)
	require.NoError(t, err)
	require.NotNil(t, elicitor)
}
