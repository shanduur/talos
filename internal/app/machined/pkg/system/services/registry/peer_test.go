// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	dockerconfig "github.com/containerd/containerd/v2/core/remotes/docker/config"
	"github.com/containerd/containerd/v2/pkg/filters"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	certs "github.com/siderolabs/crypto/x509"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/test/bufconn"

	"github.com/siderolabs/talos/internal/pkg/containers/cri/containerd"
	"github.com/siderolabs/talos/internal/pkg/containers/image"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/cluster"
	machineconfig "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/cri"
	"github.com/siderolabs/talos/pkg/machinery/resources/secrets"
)

type testImages struct {
	images.Store
	records []images.Image
}

func (s testImages) List(ctx context.Context, expressions ...string) ([]images.Image, error) {
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil || ns != constants.K8sContainerdNamespace {
		return nil, err
	}
	filter, err := filters.ParseAll(expressions...)
	if err != nil {
		return nil, err
	}
	var matches []images.Image
	for _, record := range s.records {
		if filter.Match(filters.AdapterFunc(func(path []string) (string, bool) {
			return record.Name, len(path) == 1 && path[0] == "name"
		})) {
			matches = append(matches, record)
		}
	}
	return matches, nil
}

type testListener struct {
	*bufconn.Listener
	ip string
}
type testConn struct {
	net.Conn
	ip string
}

func (l testListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return testConn{c, l.ip}, nil
}

func (c testConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(c.ip), Port: 12345} }

type mirrorTransport struct{ http.Handler }

func (m mirrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	m.ServeHTTP(w, req)
	return w.Result(), nil
}

func testPeer(t *testing.T, self string, ca, clientCA *certs.CertificateAuthority) *peerCache {
	t.Helper()
	st := state.WrapCore(inmem.NewState())
	cfg, err := configloader.NewFromBytes([]byte(`apiVersion: v1alpha1
kind: ImageCacheConfig
peerRepositories: [registry.test/team/demo, registry.test/team/other]
`))
	require.NoError(t, err)
	require.NoError(t, st.Create(t.Context(), machineconfig.NewMachineConfig(cfg)))
	identity := cluster.NewIdentity(cluster.NamespaceName, cluster.LocalIdentity)
	identity.TypedSpec().NodeID = self
	require.NoError(t, st.Create(t.Context(), identity))
	for name, addr := range map[string]string{"a": "192.0.2.1", "b": "192.0.2.2"} {
		m := cluster.NewMember(cluster.NamespaceName, name)
		m.TypedSpec().NodeID = name
		m.TypedSpec().Addresses = []netip.Addr{netip.MustParseAddr(addr), netip.MustParseAddr("127.0.0.1")}
		require.NoError(t, st.Create(t.Context(), m))
	}
	api := secrets.NewAPI()
	server, err := certs.NewKeyPair(ca, certs.IPAddresses([]net.IP{
		net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2"), net.ParseIP("192.0.2.3"), net.ParseIP("192.0.2.4"),
		net.ParseIP("192.0.2.5"), net.ParseIP("192.0.2.6"), net.ParseIP("192.0.2.7"), net.ParseIP("192.0.2.8"),
	}), certs.ExtKeyUsage([]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}))
	require.NoError(t, err)
	api.TypedSpec().Server = certs.NewCertificateAndKeyFromKeyPair(server)
	api.TypedSpec().AcceptedCAs = []*certs.PEMEncodedCertificate{{Crt: ca.CrtPEM}}
	require.NoError(t, st.Create(t.Context(), api))
	kubelet := secrets.NewKubelet(secrets.KubeletID)
	kubelet.TypedSpec().AcceptedCAs = []*certs.PEMEncodedCertificate{{Crt: clientCA.CrtPEM}}
	require.NoError(t, st.Create(t.Context(), kubelet))
	return &peerCache{stagingDir: t.TempDir(), assemblies: make(chan struct{}, maxAssemblies), providers: new(providerTable), st: st, logger: zap.NewNop(), clientPath: t.TempDir() + "/client.pem"}
}

// Flush the first chunk, then hold the rest past the discovery deadline.
type slowLayerWriter struct {
	http.ResponseWriter
	delayed bool
}

func (w *slowLayerWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if !w.delayed {
		w.delayed = true
		w.ResponseWriter.(http.Flusher).Flush()
		time.Sleep(3100 * time.Millisecond)
	}

	return n, err
}

func TestPeerPull(t *testing.T) {
	ctx := t.Context()
	ca, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	clientCA, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	a, b := testPeer(t, "a", ca, clientCA), testPeer(t, "b", ca, clientCA)
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	a.store = store
	write := func(media string, data []byte) ocispec.Descriptor {
		d := ocispec.Descriptor{MediaType: media, Size: int64(len(data)), Digest: digest.FromBytes(data)}
		require.NoError(t, content.WriteBlob(ctx, store, d.Digest.String(), bytes.NewReader(data), d))
		return d
	}
	layer := write(ocispec.MediaTypeImageLayer, bytes.Repeat([]byte("layer bytes"), 1<<17))
	cfg := write(ocispec.MediaTypeImageConfig, []byte("{}"))
	data, err := json.Marshal(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: cfg, Layers: []ocispec.Descriptor{layer}})
	require.NoError(t, err)
	manifest := write(ocispec.MediaTypeImageManifest, data)
	data, err = json.Marshal(ocispec.Index{MediaType: ocispec.MediaTypeImageIndex, Manifests: []ocispec.Descriptor{manifest}})
	require.NoError(t, err)
	index := write(ocispec.MediaTypeImageIndex, data)
	a.images = testImages{records: []images.Image{
		{Name: "registry.test/team/demo:latest", Target: index},
		{Name: "registry.test/team/sub/demo:latest", Target: index},
		{Name: "registry.test/team/sibling/demo:latest", Target: index},
	}}

	listener := testListener{bufconn.Listen(1 << 16), "192.0.2.2"}
	server := a.server()
	handler := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Cookie"))
		assert.Empty(t, r.Header.Get("Proxy-Authorization"))
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/demo/blobs/"+layer.Digest.String()) && r.Header.Get("Range") == "" {
			w = &slowLayerWriter{ResponseWriter: w}
		}

		handler.ServeHTTP(w, r)
	})
	go server.ServeTLS(listener, "", "") //nolint:errcheck
	defer server.Close()
	var attempts atomic.Int32
	b.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		attempts.Add(1)
		assert.Equal(t, "192.0.2.1:3173", addr)
		return listener.DialContext(ctx)
	}
	identifyPeer(t, b, clientCA, "b")
	identifyPeer(t, a, clientCA, "a")
	a.dial = peerLinks(t, "192.0.2.1", map[string]*peerCache{"192.0.2.2": b})
	previous := map[string]bool{}
	a.reconcile(ctx, previous)
	require.Equal(t, []string{"a"}, b.providers.lookup("registry.test/team/demo@"+layer.Digest.String(), b.members(ctx)))
	svc := NewService(NewMultiPathFS(func(func(string) bool) {}), zap.NewNop())
	svc.peers = b
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/{args...}", svc.serveHTTP)
	reg := cri.NewRegistriesConfig().TypedSpec()
	reg.RegistryMirrors = map[string]*cri.RegistryMirrorConfig{
		"registry.test": {
			MirrorSkipFallback: true,
			MirrorEndpoints: []cri.RegistryEndpointConfig{
				{EndpointEndpoint: "http://" + constants.RegistrydListenAddress, PeerCache: cri.PeerCacheOnly},
				{EndpointEndpoint: "https://mirror.test"},
			},
		},
	}
	var fallbackCalls atomic.Int32
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", index.MediaType)
		w.Header().Set("Docker-Content-Digest", index.Digest.String())
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	})
	resolver := docker.NewResolver(docker.ResolverOptions{Hosts: func(name string) ([]docker.RegistryHost, error) {
		hosts, err := image.RegistryHosts(reg)(name)
		if err == nil {
			hosts[0].Client.Transport = mirrorTransport{mux}
			hosts[1].Client.Transport = mirrorTransport{fallback}
		}
		return hosts, err
	}})
	// Pull-only peer hosts must resolve a digest without a static cache or origin.
	ref := "registry.test/team/demo@" + manifest.Digest.String()
	rootDir := t.TempDir()
	files, err := containerd.GenerateHosts(reg, rootDir)
	require.NoError(t, err)
	for dir, entries := range files.Directories {
		require.NoError(t, os.MkdirAll(filepath.Join(rootDir, dir), 0700))
		for _, file := range entries.Files {
			require.NoError(t, os.WriteFile(filepath.Join(rootDir, dir, file.Name), file.Contents, file.Mode))
		}
	}
	criHosts := dockerconfig.ConfigureHosts(ctx, dockerconfig.HostOptions{HostDir: dockerconfig.HostDirFromRoot(rootDir)})
	criResolver := docker.NewResolver(docker.ResolverOptions{Hosts: func(name string) ([]docker.RegistryHost, error) {
		hosts, err := criHosts(name)
		for i := range hosts {
			if hosts[i].Host != constants.RegistrydListenAddress {
				continue
			}
			require.Equal(t, docker.HostCapabilityPull, hosts[i].Capabilities)
			hosts[i].Client = &http.Client{Transport: mirrorTransport{mux}}
			return hosts[i : i+1], nil
		}
		return nil, err
	}})
	_, resolved, err := criResolver.Resolve(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, manifest.Digest, resolved.Digest)
	require.Equal(t, manifest.MediaType, resolved.MediaType)
	require.Equal(t, manifest.Size, resolved.Size)
	criFetcher, err := criResolver.Fetcher(ctx, ref)
	require.NoError(t, err)
	body, err := criFetcher.Fetch(ctx, resolved)
	require.NoError(t, err)
	raw, err := io.ReadAll(body)
	require.NoError(t, body.Close())
	require.NoError(t, err)
	require.Equal(t, manifest.Digest, digest.FromBytes(raw))
	ref = "registry.test/team/demo@" + index.Digest.String()
	_, desc, err := resolver.Resolve(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, index.Digest, desc.Digest)
	fetcher, err := resolver.Fetcher(ctx, ref)
	require.NoError(t, err)
	for _, d := range []ocispec.Descriptor{index, manifest, cfg, layer} {
		reader, err := fetcher.Fetch(ctx, d)
		require.NoError(t, err)
		blob, err := io.ReadAll(reader)
		require.NoError(t, reader.Close())
		require.NoError(t, err)
		require.Equal(t, d.Digest, digest.FromBytes(blob))
	}

	request := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/v2/team/"+path+"?ns=registry.test", nil)
		r.Header.Set("Authorization", "Bearer private")
		r.Header.Set("Cookie", "private=secret")
		r.Header.Set("Proxy-Authorization", "Basic private")
		r.Header.Set("Range", "bytes=1-3")
		mux.ServeHTTP(w, r)
		return w
	}
	path := "demo/blobs/" + layer.Digest.String()
	w := request(path)
	require.Equal(t, 206, w.Code)
	require.Equal(t, "aye", w.Body.String())
	before := attempts.Load()
	// A static tag and its digest remain authoritative even when peers can serve the same object.
	root := t.TempDir()
	dir := root + "/manifests/registry.test/team/demo/"
	for _, file := range []string{"reference/seed", "digest/sha256-" + index.Digest.Encoded()} {
		require.NoError(t, os.MkdirAll(dir+strings.Split(file, "/")[0], 0700))
		require.NoError(t, os.WriteFile(dir+file, data, 0600))
	}
	svc.root = NewMultiPathFS(func(yield func(string) bool) { yield(root) })
	reg.RegistryMirrors["registry.test"].MirrorEndpoints[0].PeerCache = cri.PeerCacheWithStatic
	for _, name := range []string{"registry.test/team/demo:seed", ref} {
		_, result, resolveErr := resolver.Resolve(ctx, name)
		require.NoError(t, resolveErr)
		require.Equal(t, index.Digest, result.Digest)
	}
	require.Equal(t, before, attempts.Load())
	require.Zero(t, fallbackCalls.Load())

	for _, miss := range []string{"demo:latest", "denied@" + index.Digest.String(), "other@" + index.Digest.String()} {
		_, result, resolveErr := resolver.Resolve(ctx, "registry.test/team/"+miss)
		require.NoError(t, resolveErr)
		require.Equal(t, index.Digest, result.Digest)
	}
	require.EqualValues(t, 3, fallbackCalls.Load())
	require.Equal(t, before+1, attempts.Load(), "only the eligible digest miss may dial a peer")
	before = attempts.Load()

	require.Equal(t, http.StatusBadRequest, request("demo/manifests/sha256:abcd").Code)
	for _, miss := range []string{"demo/manifests/latest", "denied/blobs/" + layer.Digest.String()} {
		require.Equal(t, 404, request(miss).Code)
	}
	require.Equal(t, before, attempts.Load(), "tags and unlisted repositories must never leave the loopback mirror")

	for _, miss := range []string{"other/blobs/" + layer.Digest.String(), "demo/manifests/" + layer.Digest.String()} {
		require.Equal(t, 404, request(miss).Code)
	}
	identifyPeer(t, b, clientCA, "wrong")
	require.Equal(t, 404, request(path).Code)
	identifyPeer(t, b, ca, "b") // The Talos server CA cannot issue kubelet identities.
	require.Equal(t, 404, request(path).Code)
	identifyPeer(t, b, clientCA, "b")
	require.Equal(t, 206, request(path).Code)
	// Removing a member must take effect even with a still-valid certificate.
	member := cluster.NewMember(cluster.NamespaceName, "b")
	require.NoError(t, a.st.Destroy(ctx, member.Metadata()))
	require.Equal(t, 404, request(path).Code)
	member.TypedSpec().NodeID = "b"
	member.TypedSpec().Addresses = []netip.Addr{netip.MustParseAddr("192.0.2.2")}
	require.NoError(t, a.st.Create(ctx, member))
	require.Equal(t, 206, request(path).Code)

	// Each side checks its own live policy, even for the same reachable layer.
	setPolicy := func(peer *peerCache, patterns ...string) {
		raw, err := json.Marshal(patterns)
		require.NoError(t, err)
		cfg, err := configloader.NewFromBytes([]byte("apiVersion: v1alpha1\nkind: ImageCacheConfig\npeerRepositories: " + string(raw) + "\n"))
		require.NoError(t, err)
		mc := machineconfig.NewMachineConfig(cfg)
		require.NoError(t, peer.st.Destroy(ctx, mc.Metadata()))
		require.NoError(t, peer.st.Create(ctx, mc))
	}
	setPolicy(a, "registry.test/team/sub/*")
	setPolicy(b, "registry.test/team/*")
	require.Equal(t, 404, request(path).Code, "provider must enforce policy even before its next announcement")
	a.reconcile(ctx, previous)
	require.Equal(t, 404, request(path).Code)
	require.Equal(t, 206, request("sub/"+path).Code)
	before = attempts.Load()
	require.Equal(t, 404, request("sibling/"+path).Code)
	require.Equal(t, before+1, attempts.Load(), "receiver denies a reachable layer outside its namespace")

	setPolicy(a, "*")
	setPolicy(b, "registry.test/team/sub/*")
	a.reconcile(ctx, previous)
	require.Empty(t, b.providers.lookup("registry.test/team/sibling/demo@"+layer.Digest.String(), b.members(ctx)), "owner must filter announcements by policy")
	before = attempts.Load()
	require.Equal(t, 404, request("sibling/"+path).Code)
	require.Equal(t, before, attempts.Load(), "sender denies before dialing")
	setPolicy(b, "*")
	a.reconcile(ctx, previous)
	require.Equal(t, 206, request("sibling/"+path).Code)
	require.Equal(t, 404, request("other/blobs/"+layer.Digest.String()).Code, "global access still requires repository reachability")
	before = attempts.Load()
	for _, invalid := range []string{"demo/manifests/latest", "demo:tag/blobs/", "demo/*/blobs/", "demo/%2E%2E/sub/demo/blobs/"} {
		if strings.HasSuffix(invalid, "/") {
			invalid += layer.Digest.String()
		}
		request(invalid)
	}
	require.Equal(t, before, attempts.Load())

	require.NoError(t, store.Delete(ctx, layer.Digest))
	require.Equal(t, 404, request(path).Code, "stale hit must be checked against local bytes")
	a.reconcile(ctx, previous)
	require.Empty(t, b.providers.lookup("registry.test/team/demo@"+layer.Digest.String(), b.members(ctx)))
	require.Equal(t, 404, request(path).Code)
}

type stalledConfig struct{ state.State }

func (stalledConfig) Get(ctx context.Context, _ resource.Pointer, _ ...state.GetOption) (resource.Resource, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Minute):
		return nil, context.DeadlineExceeded
	}
}

func TestPeerLookupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := NewService(fstest.MapFS{}, zap.NewNop())
		svc.peers = &peerCache{st: stalledConfig{}}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v2/{args...}", svc.serveHTTP)
		req := httptest.NewRequest("GET", "/v2/team/demo/blobs/"+digest.FromString("layer").String()+"?ns=registry.test", nil)
		w := httptest.NewRecorder()
		start := time.Now()
		mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusNotFound, w.Code)
		require.LessOrEqual(t, time.Since(start), 3*time.Second)
	})
}

func identifyPeer(t *testing.T, b *peerCache, issuer *certs.CertificateAuthority, node string) {
	t.Helper()

	key, err := certs.NewKeyPair(issuer, certs.CommonName("system:node:"+node), certs.Organization("system:nodes"), certs.ExtKeyUsage([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}))
	require.NoError(t, err)
	pair := certs.NewCertificateAndKeyFromKeyPair(key)
	require.NoError(t, os.WriteFile(b.clientPath, append(pair.Crt, pair.Key...), 0600))
}

// Each directed link has a fixed source IP and uses the production TLS server.
func peerLinks(t *testing.T, source string, nodes map[string]*peerCache) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	return peerLinksWithHandler(t, source, nodes, func(_ string, h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/providers" {
				assert.Equal(t, http.MethodGet, r.Method, "unexpected content probe")
			}
			h.ServeHTTP(w, r)
		})
	})
}

func peerLinksWithHandler(t *testing.T, source string, nodes map[string]*peerCache, wrap func(string, http.Handler) http.Handler) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	links := map[string]testListener{}
	for ip, node := range nodes {
		listener := testListener{bufconn.Listen(1 << 16), source}
		links[net.JoinHostPort(ip, peerPort)] = listener
		server := node.server()
		handler := wrap(ip, server.Handler)
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/providers" {
				assert.NotNil(t, node.images, "nonprovider received a content request")
				if node.images == nil {
					http.NotFound(w, r)
					return
				}
			}
			handler.ServeHTTP(w, r)
		})
		go server.ServeTLS(listener, "", "") //nolint:errcheck
		t.Cleanup(func() { server.Close() })
	}
	return func(ctx context.Context, _, addr string) (net.Conn, error) {
		link, ok := links[addr]
		if !ok {
			t.Errorf("unexpected dial %s", addr)
			return nil, net.ErrClosed
		}
		return link.DialContext(ctx)
	}
}

func TestRemoteOwners(t *testing.T) {
	ctx := t.Context()
	ca, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	a, b, c, d := testPeer(t, "a", ca, ca), testPeer(t, "b", ca, ca), testPeer(t, "stable-c", ca, ca), testPeer(t, "stable-d", ca, ca)
	for _, node := range []*peerCache{a, b, c, d} {
		for name, ip := range map[string]string{"c": "192.0.2.3", "d": "192.0.2.4"} {
			member := cluster.NewMember(cluster.NamespaceName, name)
			member.TypedSpec().NodeID = "stable-" + name
			member.TypedSpec().Addresses = []netip.Addr{netip.MustParseAddr(ip)}
			require.NoError(t, node.st.Create(ctx, member))
		}
	}
	identifyPeer(t, a, ca, "a")
	identifyPeer(t, b, ca, "b")
	a.dial = peerLinks(t, "192.0.2.1", map[string]*peerCache{"192.0.2.3": c, "192.0.2.4": d})
	b.dial = peerLinks(t, "192.0.2.2", map[string]*peerCache{"192.0.2.1": a, "192.0.2.3": c, "192.0.2.4": d})
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	a.store = store
	m := a.members(ctx)
	var data []byte
	var key string
	for i := 0; i < 100; i++ {
		data = []byte(`{"manifests":[],"nonce":` + strconv.Itoa(i) + "}")
		key = "registry.test/team/demo@" + digest.FromBytes(data).String()
		owners := m.owners(key)
		if owners[0] == "stable-c" && owners[1] == "stable-d" {
			break
		}
	}
	require.Equal(t, []string{"stable-c", "stable-d"}, b.members(ctx).owners(key))
	root := storeBlob(t, store, data)
	root.MediaType = ocispec.MediaTypeImageIndex
	a.images = testImages{records: []images.Image{{Name: "registry.test/team/demo:latest", Target: root}}}
	pull := func() bool {
		args := "team/demo/manifests/" + root.Digest.String()
		req := httptest.NewRequest("GET", "/v2/"+args+"?ns=registry.test", nil)
		req.SetPathValue("args", args)
		w := httptest.NewRecorder()
		ok := b.fetch(w, req)
		if ok {
			require.Equal(t, data, w.Body.Bytes())
		}
		return ok
	}
	require.False(t, pull())
	// A valid certificate for a different member cannot claim the source IP.
	identifyPeer(t, a, ca, "b")
	a.reconcile(ctx, map[string]bool{})
	require.False(t, pull())
	identifyPeer(t, a, ca, "a")
	previous := map[string]bool{}
	a.reconcile(ctx, previous)
	for _, owner := range []*peerCache{c, d} {
		require.Equal(t, []string{"a"}, owner.providers.lookup(key, owner.members(ctx)))
	}
	require.True(t, pull())
	c.providers.replace("a", nil)
	require.True(t, pull(), "second owner")
	d.providers.replace("a", nil)
	require.False(t, pull())
	a.reconcile(ctx, map[string]bool{})
	require.True(t, pull(), "rebuild from retained content")
	a.images = testImages{}
	a.reconcile(ctx, previous)
	require.False(t, pull(), "withdraw removed image")

	// With staging full, the first owner's healthy provider must suffice.
	retainLayer(t, a, data)
	c.providers.replace("a", []string{key})
	for range maxAssemblies {
		b.assemblies <- struct{}{}
	}
	b.dial = peerLinks(t, "192.0.2.2", map[string]*peerCache{"192.0.2.1": a, "192.0.2.3": c})
	args := "team/demo/blobs/" + root.Digest.String()
	req := httptest.NewRequest(http.MethodGet, "/v2/"+args+"?ns=registry.test", nil)
	req.SetPathValue("args", args)
	w := httptest.NewRecorder()
	require.True(t, b.fetch(w, req))
	require.Equal(t, data, w.Body.Bytes())
}

func TestProviderExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var table providerTable
		m := membership{nodes: map[string][]netip.Addr{"a": nil}}
		require.Equal(t, []string{"a"}, m.owners("key"))
		_, ok := table.replace("a", make([]string, maxDescriptors+1))
		require.False(t, ok)
		_, ok = table.replace("a", []string{"key"})
		require.True(t, ok)
		require.Empty(t, table.lookup("key", membership{}))
		require.Equal(t, []string{"a"}, table.lookup("key", m))
		for remaining := maxRecords - 1; remaining > 0; remaining -= maxDescriptors {
			_, ok = table.replace(strconv.Itoa(remaining), make([]string, min(remaining, maxDescriptors)))
			require.True(t, ok)
		}
		time.Sleep(providerTTL / 2)
		_, ok = table.replace("a", []string{"key", "extra"})
		require.False(t, ok)
		require.Equal(t, []string{"a"}, table.lookup("key", m))
		require.Empty(t, table.lookup("extra", m))
		_, ok = table.replace(strconv.Itoa(maxRecords-1), nil)
		require.True(t, ok)
		require.NotContains(t, table.records, strconv.Itoa(maxRecords-1))
		time.Sleep(providerTTL / 2)
		require.Empty(t, table.lookup("key", m))
	})
}

type stalledWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *stalledWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *stalledWriter) Write([]byte) (int, error) {
	time.Sleep(time.Until(w.deadline))
	return 0, os.ErrDeadlineExceeded
}

func TestPeerGetBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca, err := certs.NewSelfSignedCertificateAuthority()
		require.NoError(t, err)
		clientCA, err := certs.NewSelfSignedCertificateAuthority()
		require.NoError(t, err)
		a, b := testPeer(t, "a", ca, clientCA), testPeer(t, "b", ca, clientCA)
		identifyPeer(t, b, clientCA, "b")
		listener := testListener{bufconn.Listen(1 << 16), "192.0.2.2"}
		b.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			time.Sleep(250 * time.Millisecond)
			return listener.DialContext(ctx)
		}

		dig := digest.FromString("layer").String()
		server := a.server()
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Docker-Content-Digest", dig)
			if r.URL.Path == "/providers" {
				time.Sleep(600 * time.Millisecond)
				_ = json.NewEncoder(w).Encode([]string{"a"})
				return
			}
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", strings.Replace(r.Header.Get("Range"), "=", " ", 1)+"/5")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "l")
				w.(http.Flusher).Flush()
				if r.Header.Get("Range") == "bytes=0-4" {
					for _, c := range []string{"a", "y", "e", "r"} {
						time.Sleep(peerReadIdle / 2)
						_, _ = io.WriteString(w, c)
						w.(http.Flusher).Flush()
					}
					return
				}
			}
			<-r.Context().Done()
		})
		go server.ServeTLS(listener, "", "") //nolint:errcheck
		defer server.Close()

		// Slow GET headers share the owner lookup budget. A disconnect still interrupts
		// both header waits and an established stream after the budget expires.
		for _, tc := range []struct {
			elapsed               time.Duration
			disconnect, streaming bool
		}{
			{3 * time.Second, false, false},
			{1700 * time.Millisecond, true, false},
			{4 * time.Second, true, true},
			{1100*time.Millisecond + peerReadIdle, false, true},
		} {
			ctx, cancel := context.WithCancel(t.Context())
			if tc.disconnect {
				time.AfterFunc(tc.elapsed, cancel)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v2/team/demo/blobs/"+dig+"?ns=registry.test", nil)
			req.SetPathValue("args", "team/demo/blobs/"+dig)
			if tc.streaming {
				req.Header.Set("Range", "bytes=0-3")
			}
			w := httptest.NewRecorder()
			start := time.Now()
			ok := b.fetch(w, req)
			cancel()
			require.Equal(t, tc.streaming, ok)
			require.Equal(t, tc.elapsed, time.Since(start))
			if tc.streaming {
				require.Equal(t, "l", w.Body.String())
			}
		}
		req := httptest.NewRequest(http.MethodGet, "/v2/team/demo/blobs/"+dig+"?ns=registry.test", nil)
		req.SetPathValue("args", "team/demo/blobs/"+dig)
		req.Header.Set("Range", "bytes=0-4")
		w := httptest.NewRecorder()
		start := time.Now()
		require.True(t, b.fetch(w, req))
		require.Equal(t, "layer", w.Body.String())
		require.Greater(t, time.Since(start), peerReadIdle)

		req.Header.Set("Range", "bytes=0-3")
		stalled := &stalledWriter{ResponseRecorder: httptest.NewRecorder()}
		start = time.Now()
		require.True(t, b.fetch(stalled, req))
		require.Equal(t, 1100*time.Millisecond+peerReadIdle, time.Since(start))
		require.True(t, stalled.deadline.IsZero())
	})
}

func TestAlternateAddress(t *testing.T) {
	ca, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	a, b := testPeer(t, "a", ca, ca), testPeer(t, "b", ca, ca)
	identifyPeer(t, b, ca, "b")
	m := cluster.NewMember(cluster.NamespaceName, "alias")
	m.TypedSpec().NodeID = "a"
	m.TypedSpec().Addresses = []netip.Addr{netip.MustParseAddr("192.0.2.3")}
	require.NoError(t, b.st.Create(t.Context(), m))
	listener := testListener{bufconn.Listen(1 << 16), "192.0.2.2"}
	server := a.server()
	dig := digest.FromString("layer").String()
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", dig)
	})
	go server.ServeTLS(listener, "", "") //nolint:errcheck
	defer server.Close()
	var first atomic.Pointer[string]
	b.dial = func(ctx context.Context, _, addr string) (net.Conn, error) {
		if first.CompareAndSwap(nil, &addr) {
			return nil, net.ErrClosed
		}
		assert.NotEqual(t, *first.Load(), addr)
		return listener.DialContext(ctx)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequest(http.MethodHead, "/v2/team/demo/blobs/"+dig+"?ns=registry.test", nil)
	b.providers.replace("a", []string{"registry.test/team/demo@" + dig})
	req.SetPathValue("args", "team/demo/blobs/"+dig)
	require.True(t, b.fetch(httptest.NewRecorder(), req.WithContext(ctx)))
}

func TestPeerListenerRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca, err := certs.NewSelfSignedCertificateAuthority()
		require.NoError(t, err)
		peer := testPeer(t, "a", ca, ca)
		var attempts atomic.Int32
		fail := make(chan struct{})
		listener := &peerListener{serve: func(ctx context.Context, ready func()) error {
			if attempts.Add(1) == 1 {
				return net.ErrClosed
			}
			ready()
			select {
			case <-fail:
				return net.ErrClosed
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- peer.run(ctx, listener) }()
		check := func(n, status int) {
			synctest.Wait()
			w := httptest.NewRecorder()
			listener.health(w, nil)
			require.EqualValues(t, n, attempts.Load())
			require.Equal(t, status, w.Code)
		}
		check(1, 503)
		time.Sleep(time.Second)
		check(2, 200)
		fail <- struct{}{}
		check(2, 503)
		time.Sleep(2 * time.Second)
		check(3, 200)
		fail <- struct{}{}
		check(3, 503)
		require.NoError(t, peer.st.Destroy(ctx, machineconfig.NewMachineConfig(nil).Metadata()))
		check(3, 503)
		time.Sleep(time.Minute)
		check(3, 503)
		cancel()
		require.NoError(t, <-done)
	})
}

func TestPeerClientRotation(t *testing.T) {
	ca, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	peer := testPeer(t, "b", ca, ca)
	dir := t.TempDir()
	current := filepath.Join(dir, "kubelet-client-current.pem")
	var previous []byte
	for _, name := range []string{"first.pem", "second.pem"} {
		peer.clientPath = filepath.Join(dir, name)
		identifyPeer(t, peer, ca, "b")
		next := filepath.Join(dir, "next")
		require.NoError(t, os.Symlink(name, next))
		require.NoError(t, os.Rename(next, current))
		peer.clientPath = current
		tr := peer.transport(t.Context())
		require.NotNil(t, tr)
		pair := tr.TLSClientConfig.Certificates[0]
		require.NotNil(t, pair.PrivateKey)
		require.NotEqual(t, previous, pair.Certificate[0])
		previous = pair.Certificate[0]
	}
}

func TestPeerBlobFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca, err := certs.NewSelfSignedCertificateAuthority()
		require.NoError(t, err)
		a, b := testPeer(t, "a", ca, ca), testPeer(t, "b", ca, ca)
		identifyPeer(t, b, ca, "b")
		for i, id := range []string{"c", "d", "e", "f"} {
			member := cluster.NewMember(cluster.NamespaceName, id)
			member.TypedSpec().NodeID = id
			member.TypedSpec().Addresses = []netip.Addr{netip.MustParseAddr("192.0.2." + strconv.Itoa(i+3))}
			require.NoError(t, b.st.Create(t.Context(), member))
		}

		listener := testListener{bufconn.Listen(1 << 16), "192.0.2.2"}
		b.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}
		dig := digest.FromString("layer").String()
		var stall atomic.Bool
		var gets atomic.Int32
		server := a.server()
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/providers" {
				_ = json.NewEncoder(w).Encode([]string{"a", "c", "d", "e", "a", "f"})
				return
			}
			w.Header().Set("Docker-Content-Digest", dig)
			if !stall.Load() {
				if r.Method == http.MethodGet {
					gets.Add(1)
				}
				if r.Host != "192.0.2.6:"+peerPort {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = io.WriteString(w, "layer")
				return
			}
			if r.Method == http.MethodHead {
				time.Sleep(time.Second)
				w.Header().Set("Content-Length", strconv.Itoa(2*pieceSize))
				return
			}
			if part := r.Header.Get("Range"); part != "" {
				w.Header().Set("Content-Length", strconv.Itoa(pieceSize))
				w.Header().Set("Content-Range", strings.Replace(part, "=", " ", 1)+"/"+strconv.Itoa(2*pieceSize))
				w.WriteHeader(http.StatusPartialContent)
			} else {
				w.Header().Set("Content-Length", strconv.Itoa(2*pieceSize))
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		go server.ServeTLS(listener, "", "") //nolint:errcheck
		defer server.Close()

		svc := NewService(fstest.MapFS{}, zap.NewNop())
		svc.peers = b
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v2/{args...}", svc.serveHTTP)
		req := httptest.NewRequest(http.MethodGet, "/v2/team/demo/blobs/"+dig+"?ns=registry.test", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		require.Equal(t, "layer", w.Body.String())
		require.EqualValues(t, 5, gets.Load())

		stall.Store(true)
		w = httptest.NewRecorder()
		start := time.Now()
		mux.ServeHTTP(w, req)
		require.Equal(t, assemblyTimeout, time.Since(start))
		require.Less(t, time.Since(start), 30*time.Second)
		require.Equal(t, http.StatusNotFound, w.Code)
		require.Empty(t, w.Body.Bytes())
		require.Empty(t, w.Header().Get("Docker-Content-Digest"))
		require.Empty(t, b.assemblies)
	})
}
