package kserve

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// registryConfig is what the operator says about private registries of model
// images: files mounted from Secrets, read again for every model image read, so
// a rotated Secret needs no restart. The zero value reads every registry
// anonymously, on the system's certificate authorities.
type registryConfig struct {
	// configFile is a Docker config file, the .dockerconfigjson of a
	// kubernetes.io/dockerconfigjson Secret.
	configFile string
	// caFile is a PEM bundle trusted, beside the system's, for the registries
	// caHosts names; an empty caHosts means the hosts configFile has
	// credentials for.
	caFile  string
	caHosts []string
}

// registryAccess is what one registry is read with. The zero value is an
// anonymous read.
type registryAccess struct {
	auth *authn.AuthConfig
	ca   *x509.CertPool
}

// configured says the operator gave credentials or a CA for the registry.
func (a registryAccess) configured() bool { return a.auth != nil || a.ca != nil }

func (a registryAccess) authenticator() authn.Authenticator {
	if a.auth == nil {
		return authn.Anonymous
	}
	return authn.FromConfig(*a.auth)
}

// registryAccessError is a read model-manager itself gave up on, for a reason
// in the operator's configuration of the registry; text is its own wording.
type registryAccessError struct {
	text string
	err  error
}

func (e *registryAccessError) Error() string { return e.text }
func (e *registryAccessError) Unwrap() error { return e.err }

// errPlainHTTP refuses a configured registry over plain HTTP, which the
// registry client falls back to on a private address: neither would the CA be
// checked nor the credentials be kept secret.
var errPlainHTTP = errors.New("the registry has credentials or a CA configured and does not answer over HTTPS: it is not read over plain HTTP")

// access resolves what a repository is read with.
// A Docker config file that does not exist, a Secret not created yet, holds no
// credentials.
func (c registryConfig) access(repo name.Repository) (registryAccess, error) {
	registry := repo.RegistryStr()
	var out registryAccess
	var err error
	if out.auth, err = c.credentials(repo.Name()); err != nil {
		return out, err
	}
	if c.caFile == "" || !c.caFor(registry, out.auth != nil) {
		return out, nil
	}
	pem, err := os.ReadFile(c.caFile)
	if err != nil {
		return out, &registryAccessError{text: "the CA configured for " + registry + " cannot be read", err: err}
	}
	if out.ca, err = x509.SystemCertPool(); err != nil {
		out.ca = x509.NewCertPool()
	}
	if !out.ca.AppendCertsFromPEM(pem) {
		return out, &registryAccessError{text: "the CA configured for " + registry + " holds no PEM certificate"}
	}
	return out, nil
}

// caFor reports whether the CA is the registry's.
func (c registryConfig) caFor(registry string, hasCredentials bool) bool {
	if len(c.caHosts) == 0 {
		return hasCredentials
	}
	return slices.ContainsFunc(c.caHosts, func(h string) bool { return registryHost(h) == registry })
}

// credentials are those of the Docker config file for a repository
// (registry/path): of the entries for its registry, the one with the longest
// path the repository is under, as the kubelet matches them. nil when there is
// none. Only that entry is decoded, and credential helpers are not run.
func (c registryConfig) credentials(repository string) (*authn.AuthConfig, error) {
	if c.configFile == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(c.configFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &registryAccessError{text: "the configured registry credentials cannot be read", err: err}
	}
	var doc struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, &registryAccessError{text: "the configured registry credentials are not a Docker config file", err: err}
	}
	var scope string
	var entry json.RawMessage
	// Sorted, so of two spellings of one scope the same one is always used.
	for _, key := range slices.Sorted(maps.Keys(doc.Auths)) {
		if s := authScope(key); len(s) > len(scope) && strings.HasPrefix(repository+"/", s+"/") {
			scope, entry = s, doc.Auths[key]
		}
	}
	if entry == nil {
		return nil, nil
	}
	var auth authn.AuthConfig
	if err := json.Unmarshal(entry, &auth); err != nil {
		return nil, &registryAccessError{text: "the configured credentials of " + scope + " cannot be decoded", err: err}
	}
	if auth == (authn.AuthConfig{}) {
		return nil, nil
	}
	return &auth, nil
}

// authScope is what an auths key covers: a registry (registryHost), with the
// key's path unless it is that of the registry API (https://host/v1/).
func authScope(key string) string {
	_, path, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(key), "https://"), "http://"), "/")
	path = strings.Trim(path, "/")
	if path == "" || path == "v1" || path == "v2" {
		return registryHost(key)
	}
	return registryHost(key) + "/" + path
}

// registryHost is the registry an auths key or a configured host names, as
// name.Registry gives it: a bare host[:port], or a URL (https://host/v1/).
func registryHost(key string) string {
	key = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(key), "https://"), "http://")
	host, _, _ := strings.Cut(key, "/")
	reg, err := name.NewRegistry(host)
	if err != nil {
		return host
	}
	return reg.RegistryStr()
}

// configuredRegistry is the transport of a registry with credentials or a CA.
// Both are for that host:port alone: every other host the read is sent to (a
// redirect, a token realm, blob storage) is asked on the system's certificate
// authorities, on a public address only (registryHTTPTransport), and a request
// that would carry the credentials there is refused.
type configuredRegistry struct {
	registry   string
	hasCA      bool
	own, other http.RoundTripper
}

func newConfiguredRegistry(registry string, access registryAccess) *configuredRegistry {
	own := registryHTTPTransport(registry)
	if access.ca != nil {
		own.TLSClientConfig = &tls.Config{RootCAs: access.ca, MinVersion: tls.VersionTLS12}
	}
	return &configuredRegistry{registry: registry, hasCA: access.ca != nil, own: own, other: registryHTTPTransport(registry)}
}

// RoundTrip implements http.RoundTripper.
func (c *configuredRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Host
	if isRegistryURL(c.registry, r.URL) {
		if r.URL.Scheme != "https" {
			return nil, refuseRequest(r, errPlainHTTP)
		}
		why := "no CA is configured for it"
		if c.hasCA {
			why = "it does not verify with the configured CA"
		}
		resp, err := c.own.RoundTrip(r)
		if err != nil {
			return nil, describeCertificate(err, "the TLS certificate of "+host+" was not accepted: "+why)
		}
		if to := c.privateRedirect(resp); to != "" {
			_ = resp.Body.Close()
			return nil, &refusedDialError{addr: to}
		}
		return resp, nil
	}
	if carriesCredentials(r) {
		return nil, refuseRequest(r, &registryAccessError{text: "the registry asks for its credentials at " + host + ": they are sent to " + c.registry + " only"})
	}
	resp, err := c.other.RoundTrip(r)
	return resp, describeCertificate(err, fmt.Sprintf("the TLS certificate of %s, where %s sent the read, was not accepted: a configured CA is trusted for the registry only", host, c.registry))
}

// privateRedirect is the host of a redirect to another host written as an
// address that is not public, "" for any other answer. The registry client
// refuses such a redirect itself, with an error that does not say so.
func (c *configuredRegistry) privateRedirect(resp *http.Response) string {
	to, err := resp.Location()
	if err != nil || isRegistryURL(c.registry, to) {
		return ""
	}
	if ip, err := netip.ParseAddr(to.Hostname()); err != nil || publicAddr(ip) {
		return ""
	}
	return to.Host
}

// refuseRequest closes the body of a request that is not sent, as an
// http.RoundTripper has to.
func refuseRequest(r *http.Request, err error) error {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return err
}

// describeCertificate words err as text when a certificate was not accepted.
func describeCertificate(err error, text string) error {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return &registryAccessError{text: text, err: err}
	}
	return err
}

// isRegistryURL reports whether u is on the registry's own host and port.
func isRegistryURL(registry string, u *url.URL) bool {
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	addr := net.JoinHostPort(u.Hostname(), port)
	return slices.ContainsFunc(registryAddrs(registry), func(a string) bool { return strings.EqualFold(a, addr) })
}

// carriesCredentials reports whether the registry client put the registry's
// credentials into the request: a Basic header, or the form it posts to a
// token realm. A Bearer token on another host is one that host gave out.
func carriesCredentials(r *http.Request) bool {
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.EqualFold(scheme, "Basic") || r.Method == http.MethodPost
}
