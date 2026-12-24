package kserve

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/model-manager/internal/backend"
)

const (
	registryUser = "puller"
	registryPass = "registry-secret"
)

// privateRegistry is a TLS registry with a private CA and basic auth holding
// one model image.
type privateRegistry struct {
	host, image, caFile string
	bytes               int64
	// intercept, when set, answers a request before the registry does.
	intercept atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
	// served counts the requests that came with the credentials.
	served atomic.Int32
}

func newPrivateRegistry(t *testing.T) *privateRegistry {
	t.Helper()
	p := &privateRegistry{}
	content := registry.New()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f := p.intercept.Load(); f != nil && (*f)(w, r) {
			return
		}
		if user, pass, _ := r.BasicAuth(); user != registryUser || pass != registryPass {
			w.Header().Set("Www-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p.served.Add(1)
		content.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.host = strings.TrimPrefix(srv.URL, "https://")
	p.caFile = writeFile(t, "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	layer, err := crane.Layer(map[string][]byte{modelImageConfigPath: []byte(`{"model_type":"tiny"}`)})
	require.NoError(t, err)
	img, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	img, err = mutate.Config(img, v1.Config{Labels: map[string]string{labelModelImageWeights: strconv.FormatInt(9*gib, 10)}})
	require.NoError(t, err)
	p.bytes, err = layer.Size()
	require.NoError(t, err)
	ref, err := name.ParseReference(p.host + "/models/tiny-clone:abc123")
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img, remote.WithTransport(srv.Client().Transport), remote.WithAuth(&authn.Basic{Username: registryUser, Password: registryPass})))
	p.image = "oci://" + ref.String()
	p.served.Store(0)
	return p
}

func (p *privateRegistry) answer(f func(http.ResponseWriter, *http.Request) bool) {
	p.intercept.Store(&f)
}

func writeFile(t *testing.T, file string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), file)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	return path
}

// dockerConfig is a .dockerconfigjson with user and pass for key.
func dockerConfig(t *testing.T, key, user, pass string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"auths": map[string]any{key: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))}}})
	require.NoError(t, err)
	return writeFile(t, "config.json", raw)
}

// wrongCA is a CA that signed nothing here.
func wrongCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "wrong"}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, key.Public(), key)
	require.NoError(t, err)
	return writeFile(t, "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// TestModelImageReadFromAPrivateRegistry: a registry with a private CA and
// basic auth is read with the operator's CA and credentials, whatever way the
// Docker config writes its host; without either, or with wrong ones, the read
// fails and the text says which, never a credential.
func TestModelImageReadFromAPrivateRegistry(t *testing.T) {
	p := newPrivateRegistry(t)
	good := dockerConfig(t, p.host, registryUser, registryPass)

	for name, cfg := range map[string]registryConfig{
		"the CA for the hosts with credentials": {configFile: good, caFile: p.caFile},
		"the CA for a named host":               {configFile: good, caFile: p.caFile, caHosts: []string{"other.example", p.host}},
		"the host written as a URL":             {configFile: dockerConfig(t, "https://"+p.host+"/v1/", registryUser, registryPass), caFile: p.caFile},
	} {
		t.Run(name, func(t *testing.T) {
			img, err := readModelImage(t.Context(), p.image, cfg)
			require.NoError(t, err)
			assert.Equal(t, p.bytes, img.Bytes)
			assert.Equal(t, 9*gib, img.WeightsBytes)
			assert.JSONEq(t, `{"model_type":"tiny"}`, string(img.Config))
		})
	}

	for name, tc := range map[string]struct {
		cfg  registryConfig
		want string
	}{
		"nothing configured": {registryConfig{}, "the registry's TLS certificate was not accepted"},
		"no CA":              {registryConfig{configFile: good}, "the TLS certificate of " + p.host + " was not accepted: no CA is configured for it"},
		"the CA for another host": {registryConfig{configFile: good, caFile: p.caFile, caHosts: []string{"other.example"}},
			"the TLS certificate of " + p.host + " was not accepted: no CA is configured for it"},
		"the wrong CA":     {registryConfig{configFile: good, caFile: wrongCA(t)}, "the TLS certificate of " + p.host + " was not accepted: it does not verify with the configured CA"},
		"no PEM in the CA": {registryConfig{configFile: good, caFile: writeFile(t, "ca.crt", []byte("x"))}, "the CA configured for " + p.host + " holds no PEM certificate"},
		"an absent CA":     {registryConfig{configFile: good, caFile: "/nonexistent/ca.crt"}, "the CA configured for " + p.host + " cannot be read"},
		"no credentials": {registryConfig{caFile: p.caFile, caHosts: []string{p.host}},
			"the registry answered 401 Unauthorized (no credentials are configured for " + p.host + ")"},
		"a Secret not created": {registryConfig{configFile: "/nonexistent/config.json", caFile: p.caFile, caHosts: []string{p.host}},
			"the registry answered 401 Unauthorized (no credentials are configured for " + p.host + ")"},
		"credentials of another host": {registryConfig{configFile: dockerConfig(t, "other.example", registryUser, registryPass), caFile: p.caFile, caHosts: []string{p.host}},
			"the registry answered 401 Unauthorized (no credentials are configured for " + p.host + ")"},
		"wrong credentials": {registryConfig{configFile: dockerConfig(t, p.host, registryUser, "wrong-secret"), caFile: p.caFile},
			"the registry answered 401 Unauthorized (it refused the configured credentials)"},
		"no Docker config": {registryConfig{configFile: writeFile(t, "config.json", []byte("secret"))}, "the configured registry credentials are not a Docker config file"},
	} {
		t.Run(name, func(t *testing.T) {
			p.served.Store(0)
			_, err := readModelImage(t.Context(), p.image, tc.cfg)
			require.Error(t, err)
			text := describeRegistryFailure(err, 4*time.Second)
			assert.Contains(t, text, tc.want)
			assert.NotContains(t, text, "secret")
			assert.Zero(t, p.served.Load())
		})
	}
}

// TestRegistryCredentialsByRepository: of the entries for one registry the
// one with the longest path the repository is under is used, and an entry of
// another one that cannot be decoded does not matter.
func TestRegistryCredentialsByRepository(t *testing.T) {
	auth := func(user string) string {
		return `{"auth":"` + base64.StdEncoding.EncodeToString([]byte(user+":x")) + `"}`
	}
	cfg := registryConfig{configFile: writeFile(t, "config.json", []byte(`{"auths":{
		"reg.example:5000": `+auth("all")+`,
		"reg.example:5000/team": `+auth("team")+`,
		"https://reg.example:5000/team/models/": `+auth("models")+`,
		"https://index.docker.io/v1/": `+auth("hub")+`,
		"empty.example": {},
		"broken.example": {"auth":"%%%"}}}`))}
	for repo, want := range map[string]string{
		"reg.example:5000/other/m":       "all",
		"reg.example:5000/teammate/m":    "all",
		"reg.example:5000/team/m":        "team",
		"reg.example:5000/team/models/m": "models",
		"docker.io/library/m":            "hub",
		"reg.example/team/m":             "",
		"empty.example/m":                "",
	} {
		ref, err := name.NewRepository(repo)
		require.NoError(t, err)
		access, err := cfg.access(ref)
		require.NoError(t, err)
		var got string
		if access.auth != nil {
			got = access.auth.Username
		}
		assert.Equal(t, want, got, repo)
	}
	broken, err := name.NewRepository("broken.example/m")
	require.NoError(t, err)
	_, err = cfg.access(broken)
	require.EqualError(t, err, "the configured credentials of broken.example cannot be decoded")
}

// TestPrivateRegistryAccessStaysOnItsHost: a configured registry that sends
// the read to another internal host — a redirect of the manifest or of a blob,
// a token realm — is refused there without a request, and so is a private
// registry over plain HTTP: neither gets the credentials.
func TestPrivateRegistryAccessStaysOnItsHost(t *testing.T) {
	var hits atomic.Int32
	count := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) })
	internal := httptest.NewTLSServer(count)
	t.Cleanup(internal.Close)
	internalHost := strings.Replace(strings.TrimPrefix(internal.URL, "https://"), "127.0.0.1", "localhost", 1)

	p := newPrivateRegistry(t)
	cfg := registryConfig{configFile: dockerConfig(t, p.host, registryUser, registryPass), caFile: p.caFile}
	redirect := func(match, to string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, match) {
				return false
			}
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
			return true
		}
	}
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter, *http.Request) bool
		want   string
	}{
		"the manifest redirected":                  {redirect("/manifests/", "https://"+internalHost+"/m"), internalHost + " does not resolve to a public address"},
		"a blob redirected":                        {redirect("/blobs/", "https://"+internalHost+"/b"), internalHost + " does not resolve to a public address"},
		"a blob redirected to an internal address": {redirect("/blobs/", internal.URL+"/b"), strings.TrimPrefix(internal.URL, "https://") + " does not resolve to a public address"},
		"a blob refused": {func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.Contains(r.URL.Path, "/blobs/") {
				return false
			}
			w.WriteHeader(http.StatusForbidden)
			return true
		}, "the registry answered 403 Forbidden"},
		"a token realm elsewhere": {func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+internalHost+`/token",service="x"`)
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}, "the registry asks for its credentials at " + internalHost + ": they are sent to " + p.host + " only"},
	} {
		t.Run(name, func(t *testing.T) {
			hits.Store(0)
			p.answer(tc.answer)
			_, err := readModelImage(t.Context(), p.image, cfg)
			require.Error(t, err)
			assert.Contains(t, describeRegistryFailure(err, 4*time.Second), tc.want)
			assert.Zero(t, hits.Load())
		})
	}

	t.Run("a registry on plain HTTP", func(t *testing.T) {
		hits.Store(0)
		plain := httptest.NewServer(count)
		t.Cleanup(plain.Close)
		host := strings.TrimPrefix(plain.URL, "http://")
		_, err := readModelImage(t.Context(), "oci://"+host+"/models/tiny:1", registryConfig{configFile: dockerConfig(t, host, registryUser, registryPass)})
		require.Error(t, err)
		assert.Contains(t, describeRegistryFailure(err, 4*time.Second), errPlainHTTP.Error())
		assert.Zero(t, hits.Load())
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestConfiguredRegistryRoutesByHost: the transport with the CA carries the
// registry's own host:port alone; any other host, the registry's on another
// port too, goes through the one without it, and never with credentials.
func TestConfiguredRegistryRoutesByHost(t *testing.T) {
	var went string
	to := func(which string) http.RoundTripper {
		return roundTripFunc(func(*http.Request) (*http.Response, error) {
			went = which
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
	}
	c := &configuredRegistry{registry: "reg.example", own: to("own"), other: to("other")}
	send := func(method, url, authorization string, body io.Reader) error {
		went = ""
		r, err := http.NewRequestWithContext(t.Context(), method, url, body)
		require.NoError(t, err)
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		_, err = c.RoundTrip(r) //nolint:bodyclose // http.NoBody
		return err
	}

	for _, url := range []string{"https://reg.example/v2/", "https://reg.example:443/v2/", "https://REG.example/v2/"} {
		require.NoError(t, send(http.MethodGet, url, "Basic eA==", nil))
		assert.Equal(t, "own", went, url)
	}
	for _, url := range []string{"https://reg.example:8443/v2/", "https://blobs.example/b", "https://reg.example.evil/b"} {
		require.NoError(t, send(http.MethodGet, url, "", nil))
		assert.Equal(t, "other", went, url)
		require.Error(t, send(http.MethodGet, url, "Basic eA==", nil), url)
		assert.Empty(t, went, "not sent")
		require.Error(t, send(http.MethodPost, url, "", strings.NewReader("refresh_token=x")), url)
		assert.Empty(t, went, "not sent")
	}
	require.ErrorIs(t, send(http.MethodGet, "http://reg.example/v2/", "Basic eA==", nil), errPlainHTTP)
	assert.Empty(t, went)
}

// TestFitCheckReadsAPrivateRegistry: check_model_fit sizes the model from the
// private registry's image; once its credentials are gone the preset's size
// stands and the answer says why, or, with no size in the preset, the error
// does. A model that names a private registry itself is refused unread.
func TestFitCheckReadsAPrivateRegistry(t *testing.T) {
	ctx := context.Background()
	p := newPrivateRegistry(t)
	preset := strings.Replace(ociPresetDoc(), ociImage, p.image, 1)
	configured := func(f *fixture) {
		f.setDiscovery(ctx, nil, true)
		f.b.opts.ModelRegistryConfigFile = dockerConfig(t, p.host, registryUser, registryPass)
		f.b.opts.ModelRegistryCAFile = p.caFile
	}

	f := newFixture(t, presetConfigMap("modelcar", preset))
	configured(f)
	res, err := f.b.FitCheck(ctx, backend.FitRequest{Preset: "modelcar", Node: testGPUNode})
	require.NoError(t, err)
	assert.Equal(t, 9*gib, res.WeightsBytes)
	assert.Equal(t, weightsSourceModelImage, res.WeightsSource)
	assert.Equal(t, p.bytes, res.DownloadBytes)

	p.served.Store(0)
	_, err = f.b.FitCheck(ctx, backend.FitRequest{Model: p.host + "/models/tiny-clone:abc123"})
	require.ErrorIs(t, err, backend.ErrInvalid)
	assert.Zero(t, p.served.Load())

	const why = "no credentials are configured for "
	f = newFixture(t, presetConfigMap("modelcar", preset))
	configured(f)
	f.b.opts.ModelRegistryCAHosts = []string{p.host}
	require.NoError(t, os.Remove(f.b.opts.ModelRegistryConfigFile))
	res, err = f.b.FitCheck(ctx, backend.FitRequest{Preset: "modelcar", Node: testGPUNode})
	require.NoError(t, err)
	assert.Equal(t, 10*gib, res.WeightsBytes)
	assert.Equal(t, weightsSourcePreset, res.WeightsSource)
	assert.Contains(t, res.Reason, why+p.host)

	f = newFixture(t, presetConfigMap("modelcar", strings.Replace(preset, "weightsGiB: 10", "weightsGiB: 0", 1)))
	configured(f)
	f.b.opts.ModelRegistryCAHosts = []string{p.host}
	require.NoError(t, os.Remove(f.b.opts.ModelRegistryConfigFile))
	_, err = f.b.FitCheck(ctx, backend.FitRequest{Preset: "modelcar", Node: testGPUNode})
	require.ErrorIs(t, err, backend.ErrInvalid)
	assert.Contains(t, err.Error(), why+p.host)
	assert.NotContains(t, err.Error(), "carries no weights label")
}
