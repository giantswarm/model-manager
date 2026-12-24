package kserve

import (
	"archive/tar"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// modelImagePlatform is the platform a model image's size is read for. The
// platforms of a model image share every layer but the base (a busybox shell
// for KServe's modelcar sidecar), so the one read stands for all of them.
var modelImagePlatform = v1.Platform{OS: "linux", Architecture: "amd64"}

const (
	// labelModelImageWeights is the label giantswarm/models stamps on a model
	// image: the bytes of its weight files.
	labelModelImageWeights = "io.giantswarm.models.weights.bytes"
	// modelImageConfigPath is the checkpoint's config.json inside a model
	// image: KServe's modelcar contract puts the checkpoint under /models.
	modelImageConfigPath = "models/config.json"
	// modelImageParamsPath is a mistral-format checkpoint's params.json,
	// which it ships in place of config.json.
	modelImageParamsPath = "models/params.json"
	// modelImageSmallFile bounds the files read past in search of
	// config.json: a model image's tar layers carry the checkpoint's small
	// files ahead of the weights (a layer of their own, or the head of the
	// first weights layer), so the search stops a layer at its first file
	// larger than this and no weight file is ever fetched.
	modelImageSmallFile = 16 << 20
)

// registryRequestTimeout bounds each step of one registry request — the
// connection, the TLS handshake, the response headers — so a request the
// registry leaves hanging fails in time to be retried within a fit check's
// budget (the hub's, a few seconds) instead of spending all of it
// (giantswarm/model-manager#249). A variable for the tests.
var registryRequestTimeout = 1500 * time.Millisecond

// registryBackoff spaces the retries of a failed registry request: short,
// since the fit check's budget is seconds.
var registryBackoff = remote.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Steps: 3}

// registryTransport is the transport model images are read through, traced:
// registryHTTPTransport, or configuredRegistry for a registry the operator
// gave credentials or a CA for.
func registryTransport(registry string, access registryAccess) http.RoundTripper {
	if access.configured() {
		return otelhttp.NewTransport(newConfiguredRegistry(registry, access))
	}
	return otelhttp.NewTransport(registryHTTPTransport(registry))
}

// registryHTTPTransport is the default transport with every step of a
// request bounded (registryRequestTimeout), dialling directly, never through
// HTTP_PROXY or HTTPS_PROXY: through a proxy, the dialer would see the
// proxy's address, not the host's. It dials the registry the storage URI
// names (registry, as name.Registry gives it) on any address, an in-cluster
// mirror included, and every other host the read is sent to — a redirect, a
// token realm, blob storage — on a public address only
// (giantswarm/giantswarm#39891).
func registryHTTPTransport(registry string) *http.Transport {
	t := remote.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	own := &net.Dialer{Timeout: registryRequestTimeout, KeepAlive: 30 * time.Second}
	other := &net.Dialer{Timeout: registryRequestTimeout, KeepAlive: 30 * time.Second, Control: dialPublicOnly}
	trusted := registryAddrs(registry)
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if slices.ContainsFunc(trusted, func(a string) bool { return strings.EqualFold(a, addr) }) {
			return own.DialContext(ctx, network, addr)
		}
		conn, err := other.DialContext(ctx, network, addr)
		if errors.Is(err, errNotPublic) {
			// The host as the request named it: never the address it
			// resolves to.
			return nil, &refusedDialError{addr: addr}
		}
		return conn, err
	}
	t.TLSHandshakeTimeout = registryRequestTimeout
	t.ResponseHeaderTimeout = registryRequestTimeout
	return t
}

// refusedDialError is registryHTTPTransport's refusal of a host other than
// the registry's own: the host:port the request named.
type refusedDialError struct{ addr string }

func (e *refusedDialError) Error() string { return e.addr + " " + errNotPublic.Error() }
func (e *refusedDialError) Unwrap() error { return errNotPublic }

// errNotPublic is registryTransport's refusal to dial a host other than the
// registry's own on an address that is not public.
var errNotPublic = errors.New("does not resolve to a public address")

// registryAddrs are the host:port addresses the registry's own requests
// dial: its port as written, else https's and http's (the registry client
// pings both for a registry it may reach over http).
func registryAddrs(registry string) []string {
	if _, _, err := net.SplitHostPort(registry); err == nil {
		return []string{registry}
	}
	host := strings.Trim(registry, "[]")
	return []string{net.JoinHostPort(host, "443"), net.JoinHostPort(host, "80")}
}

// dialPublicOnly is a dialer's Control that refuses an address that is not
// public: loopback, private, link-local, unspecified, multicast or another
// special-purpose one, whatever name resolved to it.
func dialPublicOnly(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !publicAddr(ip) {
		return errNotPublic
	}
	return nil
}

// nonPublic are the special-purpose ranges (RFC 6890 and successors) the
// net/netip predicates do not cover: shared address space (CGNAT, used for
// pod and service networks), IETF protocol assignments, benchmarking,
// documentation, reserved, and their IPv6 counterparts. The same list as
// agent-manager's registry client (giantswarm/agent-manager#731).
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// publicAddr reports whether ip is a public unicast address.
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// retryRegistry says which failed registry requests are retried: a timeout
// of one request — the registry's ping (/v2/) included — and a connection
// the registry dropped.
func retryRegistry(err error) bool {
	var ne net.Error
	return (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// imageReadError is a failed model image read: the step, in model-manager's
// own words (the storage URI the preset names), and the cause.
type imageReadError struct {
	step string
	err  error
	// registry is the registry's host, access what it was read with.
	registry string
	access   registryAccess
}

func (e *imageReadError) Error() string { return e.step + ": " + e.err.Error() }
func (e *imageReadError) Unwrap() error { return e.err }

// describeRegistryFailure words a failed model image read for
// check_model_fit: a registry that did not answer within the budget — its
// timed-out requests retried (retryRegistry) — is named as such, and the
// cause is given in registryCause's words only.
func describeRegistryFailure(err error, budget time.Duration) string {
	msg := registryCause(err)
	var re *imageReadError
	if errors.As(err, &re) {
		msg = re.step + ": " + msg + re.credentialsNote()
	}
	if ne := net.Error(nil); (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("the registry did not answer within %s, timed-out requests retried (%s)", budget, msg)
	}
	return msg
}

// credentialsNote says, for a registry that answered 401, whether it was asked
// with credentials.
func (e *imageReadError) credentialsNote() string {
	status, ok := errors.AsType[*transport.Error](e.err)
	if !ok || status.StatusCode != http.StatusUnauthorized || status.Request == nil || status.Request.URL == nil || !isRegistryURL(e.registry, status.Request.URL) {
		return ""
	}
	if e.access.auth == nil {
		return " (no credentials are configured for " + e.registry + ")"
	}
	return " (it refused the configured credentials)"
}

// failsRead reports whether err, from a blob, fails the whole read: the image
// must not be remembered as one without a label or a config.json when a host
// was refused or the registry's configuration does not hold.
func failsRead(err error) bool {
	_, access := errors.AsType[*registryAccessError](err)
	return access || errors.Is(err, errNotPublic) || errors.Is(err, errPlainHTTP)
}

// registryCause words the cause of a failed read from errors whose text
// model-manager or the Go runtime writes: a refused host, a registry's error
// status (with the request's method and host), a timeout, a connection or
// name lookup that failed, a refused TLS certificate. The registry's answer
// — its body, the error messages and fields the registry client parses out
// of it, a token endpoint's answer — is never given: it is text of a server
// the caller of check_model_fit does not run (giantswarm/giantswarm#39891).
func registryCause(err error) string {
	var (
		refused *refusedDialError
		access  *registryAccessError
		status  *transport.Error
		ne      net.Error
		op      *net.OpError
		dns     *net.DNSError
		cert    *tls.CertificateVerificationError
		badName *name.ErrBadName
	)
	switch {
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &access):
		return access.Error()
	case errors.As(err, &cert):
		// Ahead of the status: a registry on a private address is asked over
		// plain HTTP too, which a TLS server answers with a 400.
		return "the registry's TLS certificate was not accepted"
	case errors.As(err, &status):
		text := fmt.Sprintf("the registry answered %d %s", status.StatusCode, http.StatusText(status.StatusCode))
		if status.Request == nil || status.Request.URL == nil {
			return text
		}
		return fmt.Sprintf("%s %s: %s", status.Request.Method, status.Request.URL.Host, text)
	case errors.As(err, &op):
		return op.Error()
	case errors.As(err, &dns):
		return dns.Error()
	case errors.As(err, &ne) && ne.Timeout():
		return "the request timed out"
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case errors.Is(err, errPlainHTTP):
		// Behind every other cause: the HTTPS attempt's says more.
		return errPlainHTTP.Error()
	case errors.As(err, &badName):
		return badName.Error()
	default:
		return "the registry gave an answer model-manager cannot use"
	}
}

// modelImage is what a preset served from a model image says about itself,
// read from its registry — never from the Hugging Face Hub, which is not
// where its weights come from (giantswarm/model-manager#189).
type modelImage struct {
	// Bytes is what containerd pulls onto a node: the sum of the layers.
	Bytes int64
	// WeightsBytes is the image's weights label; 0 when it carries none.
	WeightsBytes int64
	// Config is the checkpoint's config.json; nil when no small layer holds it.
	Config []byte
	// Params is a mistral-format checkpoint's params.json; nil when no small
	// layer holds it.
	Params []byte
}

// modelImage is readModelImage, remembered per storage URI once read: a
// model image's reference names its content (a revision tag or a digest),
// so a fit check reads the registry once per image, not on every call.
func (b *Backend) modelImage(ctx context.Context, storageURI string) (modelImage, error) {
	b.imageMu.Lock()
	img, ok := b.images[storageURI]
	b.imageMu.Unlock()
	if ok {
		return img, nil
	}
	img, err := readModelImage(ctx, storageURI, registryConfig{
		configFile: b.opts.ModelRegistryConfigFile, caFile: b.opts.ModelRegistryCAFile, caHosts: b.opts.ModelRegistryCAHosts,
	})
	if err != nil {
		return img, err
	}
	b.imageMu.Lock()
	defer b.imageMu.Unlock()
	if b.images == nil {
		b.images = map[string]modelImage{}
	}
	b.images[storageURI] = img
	return img, nil
}

// readModelImage reads a model image from its registry, with the credentials
// and the CA registries has for it, else anonymously: the
// manifest of the one platform (giantswarm/model-manager#150), the config
// blob for the labels, and the head of each layer until config.json turns up
// (params.json read on the way) — streamed, stopped at the first weight file
// (filesInLayer). An error reading them leaves Config and Params nil: the
// size and the weights stand on their own. A blob the registry sends to a
// host that is not public, or that its configured access does not cover, fails
// the read instead (failsRead), as does any config blob a configured registry
// does not give.
func readModelImage(ctx context.Context, storageURI string, registries registryConfig) (modelImage, error) {
	ref, err := name.ParseReference(strings.TrimPrefix(storageURI, "oci://"))
	if err != nil {
		return modelImage{}, &imageReadError{step: "parse " + storageURI, err: err}
	}
	registry := ref.Context().RegistryStr()
	access, err := registries.access(ref.Context())
	failed := func(step string, err error) (modelImage, error) {
		return modelImage{}, &imageReadError{step: step + " of " + ref.String(), err: err, registry: registry, access: access}
	}
	if err != nil {
		return failed("read the manifest", err)
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuth(access.authenticator()), remote.WithPlatform(modelImagePlatform),
		remote.WithTransport(registryTransport(registry, access)), remote.WithRetryPredicate(retryRegistry), remote.WithRetryBackoff(registryBackoff))
	if err != nil {
		return failed("read the manifest", err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		return failed("read the manifest", err)
	}
	var out modelImage
	for _, l := range manifest.Layers {
		out.Bytes += l.Size
	}
	cfg, err := img.ConfigFile()
	if failsRead(err) || err != nil && access.configured() {
		return failed("read the config", err)
	}
	if err == nil {
		if v, err := strconv.ParseInt(cfg.Config.Labels[labelModelImageWeights], 10, 64); err == nil && v > 0 {
			out.WeightsBytes = v
		}
	}
	layers, err := img.Layers()
	if err != nil {
		return out, nil
	}
	for _, l := range layers {
		found, err := filesInLayer(l, modelImageConfigPath, modelImageParamsPath)
		if failsRead(err) {
			return failed("read a layer", err)
		}
		if err != nil {
			continue
		}
		if raw := found[modelImageParamsPath]; raw != nil && out.Params == nil {
			out.Params = raw
		}
		if raw := found[modelImageConfigPath]; raw != nil {
			out.Config = raw
			break
		}
	}
	return out, nil
}

// filesInLayer returns the files at want the layer's tar holds ahead of its
// first file larger than modelImageSmallFile: the stream is closed there, so
// what is read is the tar headers and the small files before it.
func filesInLayer(l v1.Layer, want ...string) (map[string][]byte, error) {
	rc, err := l.Uncompressed()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	found := map[string][]byte{}
	for len(found) < len(want) {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return found, err
		}
		if h.Size > modelImageSmallFile {
			break
		}
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if h.Typeflag != tar.TypeReg || !slices.Contains(want, name) {
			continue
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			return found, err
		}
		found[name] = raw
	}
	return found, nil
}

// imageOnNode reports whether the node's kubelet lists the image the storage
// URI names among the images it holds (status.images): the reference as
// written, or the same repository at the same tag or digest.
func imageOnNode(storageURI string, images []string) bool {
	want := strings.TrimPrefix(storageURI, "oci://")
	wantRef, err := name.ParseReference(want)
	for _, img := range images {
		if img == want {
			return true
		}
		if err != nil {
			continue
		}
		got, err := name.ParseReference(img)
		if err == nil && got.Name() == wantRef.Name() {
			return true
		}
	}
	return false
}
