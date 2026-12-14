// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/opencontainers/go-digest"
	"go.uber.org/zap"

	configapi "github.com/siderolabs/talos/pkg/machinery/config/config"
	criconfig "github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/pemutils"
	"github.com/siderolabs/talos/pkg/machinery/resources/cluster"
	machineconfig "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/secrets"
)

const (
	peerPort          = "3173"
	peerLookupTimeout = 3 * time.Second
	peerReadIdle      = 30 * time.Second
)

type peerCache struct {
	providers  *providerTable
	stagingDir string
	assemblies chan struct{}
	st         state.State
	logger     *zap.Logger
	images     images.Store
	store      content.Provider
	clientPath string
	dial       func(context.Context, string, string) (net.Conn, error)
}

func (peer *peerCache) config(ctx context.Context) configapi.ImageCacheConfig {
	cfg, err := safe.StateGetByID[*machineconfig.MachineConfig](ctx, peer.st, machineconfig.ActiveID)
	if err != nil {
		return nil
	}
	return cfg.Config().ImageCacheConfig()
}

func validDigest(s string) bool {
	return strings.HasPrefix(s, "sha256:") && digest.Digest(s).Validate() == nil
}

func (peer *peerCache) eligible(r *http.Request) (params, bool) {
	p, err := extractParams(r)
	if err != nil || len(r.URL.Query()["ns"]) != 1 || !validDigest(p.dig) {
		return params{}, false
	}
	cfg := peer.config(r.Context())
	if args := r.PathValue("args"); cfg == nil || args != path.Clean(args) || !criconfig.PeerRepositoryAllowed(cfg.PeerRepositories(), p.registry, p.name) {
		return params{}, false
	}
	return p, true
}

// Member IDs are Kubernetes node names. Use NodeID to exclude our own member.
func (peer *peerCache) members(ctx context.Context) membership {
	self, err := safe.StateGetByID[*cluster.Identity](ctx, peer.st, cluster.LocalIdentity)
	if err != nil || self.TypedSpec().NodeID == "" {
		return membership{}
	}
	members, err := safe.StateListAll[*cluster.Member](ctx, peer.st)
	if err != nil {
		return membership{}
	}
	peers := map[netip.Addr]*cluster.Member{}
	for member := range members.All() {
		spec := member.TypedSpec()
		if spec.NodeID == "" || spec.NodeID == self.TypedSpec().NodeID {
			continue
		}
		for _, ip := range spec.Addresses {
			if ip.Unmap().IsGlobalUnicast() {
				peers[ip.Unmap()] = member
			}
		}
	}
	m := membership{self: self.TypedSpec().NodeID, byIP: peers, nodes: map[string][]netip.Addr{self.TypedSpec().NodeID: nil}}
	for ip, member := range peers {
		id := member.TypedSpec().NodeID
		m.nodes[id] = append(m.nodes[id], ip)
	}
	return m
}

// Workers have no API client certificate. Use the rotating kubelet client
// identity and require its node name and source IP to match a discovered member.
// The server uses the ordinary Talos API server certificate with IP verification.
func (peer *peerCache) serverTLS(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	ctx := hello.Context()
	remote, err := netip.ParseAddrPort(hello.Conn.RemoteAddr().String())
	if err != nil {
		return nil, err
	}
	member := peer.members(ctx).byIP[remote.Addr().Unmap()]
	if member == nil || member.Metadata().ID() == "" {
		return nil, errors.New("unknown peer")
	}

	api, err := safe.StateGetByID[*secrets.API](ctx, peer.st, secrets.APIID)
	if err != nil {
		return nil, err
	}
	pair := api.TypedSpec().Server
	if pair == nil || api.TypedSpec().SkipVerifyingClientCert {
		return nil, errors.New("no node server identity")
	}
	cert, err := tls.X509KeyPair(pair.Crt, pair.Key)
	if err != nil {
		return nil, err
	}
	kubelet, err := safe.StateGetByID[*secrets.Kubelet](ctx, peer.st, secrets.KubeletID)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemutils.JoinCertificates(kubelet.TypedSpec().AcceptedCAs)) {
		return nil, errors.New("no kubelet CA")
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{cert},
		ClientAuth:             tls.RequireAndVerifyClientCert,
		ClientCAs:              pool,
		SessionTicketsDisabled: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			subject := cs.VerifiedChains[0][0].Subject
			if subject.CommonName != "system:node:"+member.Metadata().ID() || !slices.Contains(subject.Organization, "system:nodes") {
				return errors.New("invalid peer node identity")
			}
			return nil
		},
	}, nil
}

func (peer *peerCache) transport(ctx context.Context) *http.Transport {
	api, err := safe.StateGetByID[*secrets.API](ctx, peer.st, secrets.APIID)
	if err != nil || api.TypedSpec().SkipVerifyingClientCert {
		return nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemutils.JoinCertificates(api.TypedSpec().AcceptedCAs)) {
		return nil
	}
	pem, err := os.ReadFile(peer.clientPath)
	if err != nil {
		return nil
	}
	cert, err := tls.X509KeyPair(pem, pem)
	if err != nil {
		return nil
	}

	return &http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{cert}},
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 32 << 10,
		ResponseHeaderTimeout:  2 * time.Second,
		TLSHandshakeTimeout:    time.Second,
		DialContext:            peer.dial,
	}
}

// RoundTrip never follows redirects. Only forward the range, never credentials.
func (source peerSource) request(ctx context.Context, tr *http.Transport, method, dig, byteRange string) *http.Response {
	for _, target := range source {
		if ctx.Err() != nil {
			return nil
		}

		req, err := http.NewRequestWithContext(ctx, method, target, nil)
		if err != nil {
			continue
		}
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}

		resp, err := tr.RoundTrip(req)
		if err != nil {
			continue
		}

		partial := byteRange != "" && resp.StatusCode == http.StatusPartialContent
		if resp.Header.Get("Docker-Content-Digest") == dig && (resp.StatusCode == http.StatusOK || partial) {
			return resp
		}

		// A definitive miss applies to every address of this node.
		resp.Body.Close() //nolint:errcheck
		return nil
	}

	return nil
}

// Limit only time waiting for the peer. Downstream writes do not consume
// the read budget, and each successful read starts a fresh interval.
type idleReader struct {
	body  io.Reader
	timer *time.Timer
}

func (r idleReader) Read(b []byte) (int, error) {
	r.timer.Reset(peerReadIdle)
	for {
		n, err := r.body.Read(b)
		if n == 0 && err == nil && len(b) > 0 {
			continue
		}
		if !r.timer.Stop() {
			return n, context.DeadlineExceeded
		}
		return n, err
	}
}

type peerWriter struct {
	w          http.ResponseWriter
	controller *http.ResponseController
}

func (w peerWriter) Write(b []byte) (int, error) {
	if w.controller.SetWriteDeadline(time.Now().Add(peerReadIdle)) == nil {
		defer w.controller.SetWriteDeadline(time.Time{}) //nolint:errcheck
	}
	return w.w.Write(b)
}

func (peer *peerCache) fetch(w http.ResponseWriter, r *http.Request) bool {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// One budget covers discovery, owner queries and content headers, but not the stream.
	start := time.Now()
	timer := time.AfterFunc(peerLookupTimeout, cancel)
	defer timer.Stop()

	p, ok := peer.eligible(r.WithContext(ctx))
	if !ok {
		return false
	}

	transport := peer.transport(ctx)
	if transport == nil {
		return false
	}

	discovery, stopDiscovery := context.WithDeadline(ctx, start.Add(peerLookupTimeout))
	defer stopDiscovery()
	sources := peer.sources(discovery, transport, p, r)
	blob := peer.stage(ctx, transport, sources, p, r)
	if blob != nil {
		defer func() { <-peer.assemblies }()
		defer blob.file.Close() //nolint:errcheck

		if !timer.Stop() || ctx.Err() != nil {
			return false
		}

		assembly, stopAssembly := context.WithDeadline(ctx, start.Add(assemblyTimeout))
		defer stopAssembly()
		if !blob.fetchVerified(assembly, sources) {
			return false
		}

		current, ok := peer.eligible(r.WithContext(assembly))
		if !ok || current != p || assembly.Err() != nil {
			return false
		}

		blob.serve(w, peer.logger)
		return true
	}

	var resp *http.Response
	for source := range sources {
		resp = source.request(ctx, transport, r.Method, p.dig, r.Header.Get("Range"))
		if resp != nil {
			break
		}
	}
	if resp == nil {
		return false
	}
	defer resp.Body.Close() //nolint:errcheck

	if !timer.Stop() || ctx.Err() != nil {
		return false
	}
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Docker-Content-Digest"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodGet {
		n, err := io.Copy(peerWriter{w, http.NewResponseController(w)}, idleReader{resp.Body, timer})
		peer.logger.Info("received peer content", zap.String("digest", p.dig), zap.Int64("bytes", n), zap.Error(err))
	}

	return true
}

// Keep listener health independent of the loopback registry and static cache.
type peerListener struct {
	ready atomic.Bool
	serve func(context.Context, func()) error
}

func (l *peerListener) health(w http.ResponseWriter, _ *http.Request) {
	if !l.ready.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func (peer *peerCache) serve(ctx context.Context, ready func()) error {
	listener, err := net.Listen("tcp", ":"+peerPort)
	if err != nil {
		return err
	}
	defer listener.Close() //nolint:errcheck
	conn, err := client.New(constants.CRIContainerdAddress)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck

	local := *peer
	local.images = conn.ImageService()
	local.store = conn.ContentStore()
	server := local.server()
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { local.announce(ctx) })
	defer wg.Wait()
	defer cancel()
	stop := context.AfterFunc(ctx, func() { server.Close() }) //nolint:errcheck
	defer stop()
	defer server.Close() //nolint:errcheck
	ready()
	return server.ServeTLS(listener, "", "")
}

// Reconcile on both configuration changes and failures. Each attempt owns
// its resources and finishes closing them before reporting its result.
func (peer *peerCache) run(ctx context.Context, l *peerListener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan state.Event)
	if err := peer.st.Watch(ctx, machineconfig.NewMachineConfig(nil).Metadata(), events); err != nil {
		return err
	}

	var done chan error
	var shutdown context.CancelFunc
	var retry <-chan time.Time
	backoff := time.Second
	stop := func() {
		if done != nil {
			shutdown()
			<-done
			done = nil
		}
		l.ready.Store(false)
		retry = nil
		backoff = time.Second
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case event := <-events:
			if event.Type == state.Errored {
				return event.Error
			}
		case err := <-done:
			shutdown()
			done = nil
			l.ready.Store(false)
			peer.logger.Warn("peer listener unavailable", zap.Error(err), zap.Duration("retry", backoff))
			retry = time.After(backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		case <-retry:
			retry = nil
		}
		if cfg := peer.config(ctx); cfg == nil || len(cfg.PeerRepositories()) == 0 {
			stop()
			continue
		}
		if done != nil || retry != nil {
			continue
		}
		attempt, cancelAttempt := context.WithCancel(ctx)
		shutdown = cancelAttempt
		done = make(chan error, 1)
		go func() {
			done <- l.serve(attempt, func() {
				l.ready.Store(true)
				peer.logger.Info("peer listener started", zap.String("port", peerPort))
			})
		}()
	}
}

func (peer *peerCache) server() *http.Server {
	mux := http.NewServeMux()
	uploads := make(chan struct{}, maxUploads)
	mux.HandleFunc("GET /v2/{args...}", func(w http.ResponseWriter, r *http.Request) {
		select {
		case uploads <- struct{}{}:
			defer func() { <-uploads }()
			peer.serveLocal(w, r)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("GET /providers", peer.directory)
	mux.HandleFunc("PUT /providers", peer.directory)
	server := &http.Server{
		WriteTimeout:      transferTimeout,
		ReadTimeout:       5 * time.Second,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS13, GetConfigForClient: peer.serverTLS},
	}
	server.SetKeepAlivesEnabled(false)
	return server
}
