// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	certs "github.com/siderolabs/crypto/x509"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/siderolabs/talos/pkg/machinery/resources/cluster"
)

type measuredUpload struct {
	http.ResponseWriter
	bytes   *atomic.Int64
	corrupt bool
}

func (w measuredUpload) Write(b []byte) (int, error) {
	if w.corrupt && len(b) > 0 {
		b = append([]byte(nil), b...)
		b[0] ^= 1
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes.Add(int64(n))
	return n, err
}

func retainLayer(t *testing.T, node *peerCache, data []byte) {
	t.Helper()
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	layer := storeBlob(t, store, data)
	layer.MediaType = ocispec.MediaTypeImageLayer
	raw, err := json.Marshal(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Layers: []ocispec.Descriptor{layer}})
	require.NoError(t, err)
	manifest := storeBlob(t, store, raw)
	manifest.MediaType = ocispec.MediaTypeImageManifest
	node.store = store
	node.images = testImages{records: []images.Image{{Name: "registry.test/team/demo:latest", Target: manifest}}}
}

func pieceCluster(t *testing.T, ctx context.Context, data []byte) map[string]*peerCache {
	t.Helper()
	ca, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	nodes := map[string]*peerCache{}
	for id, ip := range map[string]string{"a": "192.0.2.1", "b": "192.0.2.2", "c": "192.0.2.3"} {
		node := testPeer(t, id, ca, ca)
		identifyPeer(t, node, ca, id)
		m := cluster.NewMember(cluster.NamespaceName, "c")
		m.TypedSpec().NodeID = "c"
		m.TypedSpec().Addresses = []netip.Addr{netip.MustParseAddr("192.0.2.3")}
		require.NoError(t, node.st.Create(ctx, m))
		nodes[ip] = node
	}
	b := nodes["192.0.2.2"]
	for ip, node := range nodes {
		if node == b {
			continue
		}
		retainLayer(t, node, data)
		node.dial = peerLinks(t, ip, nodes)
		node.reconcile(ctx, map[string]bool{})
	}

	return nodes
}

func TestPeerPieces(t *testing.T) {
	data := make([]byte, 2*pieceSize+1337)
	for i := range data {
		data[i] = byte(i % 251)
	}
	dig := digest.FromBytes(data)
	for _, mode := range []string{"shared", "slots full", "no staging", "busy", "stalled", "bad range", "truncated", "corrupt", "all corrupt", "whole fallback", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			nodes := pieceCluster(t, ctx, data)
			b := nodes["192.0.2.2"]
			stagingDir := b.stagingDir
			switch mode {
			case "slots full":
				for range maxAssemblies {
					b.assemblies <- struct{}{}
				}
			case "no staging":
				b.stagingDir += "/missing"
			}
			// Block the first range until a distinct second range is in flight.
			var sent [2]atomic.Int64
			var whole, attempts atomic.Int32
			var mu sync.Mutex
			ranges := map[string]bool{}
			both := make(chan struct{})
			signal := sync.OnceFunc(func() { close(both) })
			b.dial = peerLinksWithHandler(t, "192.0.2.2", nodes, func(ip string, h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/providers" || r.Method == http.MethodHead {
						h.ServeHTTP(w, r)
						return
					}
					idx := 0
					if ip == "192.0.2.3" {
						idx = 1
					}
					part := r.Header.Get("Range")
					if part == "" {
						whole.Add(1)
					} else {
						attempts.Add(1)
						mu.Lock()
						if mode == "shared" && ranges[part] {
							t.Errorf("duplicate range %s", part)
						}
						ranges[part] = true
						if len(ranges) == 2 {
							signal()
						}
						mu.Unlock()
						select {
						case <-both:
						case <-r.Context().Done():
							return
						}
						switch mode {
						case "cancel":
							cancel()
							<-r.Context().Done()
							return
						case "busy", "whole fallback":
							if idx == 0 || mode == "whole fallback" {
								w.WriteHeader(http.StatusServiceUnavailable)
								return
							}
						case "stalled", "bad range", "truncated":
							if idx == 0 {
								var start, end int64
								if _, err := fmt.Sscanf(part, "bytes=%d-%d", &start, &end); err != nil {
									t.Error(err)
									return
								}
								total := len(data)
								if mode == "bad range" {
									total++
								}
								w.Header().Set("Docker-Content-Digest", dig.String())
								w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
								w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
								w.WriteHeader(http.StatusPartialContent)
								if mode == "stalled" {
									w.(http.Flusher).Flush()
									<-r.Context().Done()
									return
								}
								if mode == "truncated" {
									end = start
								}
								_, _ = w.Write(data[start : end+1])
								return
							}
						}
					}
					h.ServeHTTP(measuredUpload{w, &sent[idx], mode == "all corrupt" || mode == "corrupt" && idx == 0}, r)
				})
			})
			svc := NewService(NewMultiPathFS(func(func(string) bool) {}), zap.NewNop())
			svc.peers = b
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v2/{args...}", svc.serveHTTP)
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v2/team/demo/blobs/"+dig.String()+"?ns=registry.test", nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if mode == "slots full" {
				require.Len(t, b.assemblies, maxAssemblies)
			} else {
				require.Empty(t, b.assemblies)
			}
			entries, err := os.ReadDir(stagingDir)
			require.NoError(t, err)
			require.Empty(t, entries)
			if mode == "slots full" || mode == "no staging" {
				require.Zero(t, attempts.Load())
				require.EqualValues(t, 1, whole.Load())
			} else {
				require.GreaterOrEqual(t, attempts.Load(), int32(2))
			}
			if mode == "all corrupt" || mode == "cancel" {
				require.Equal(t, http.StatusNotFound, w.Code)
				require.Empty(t, w.Body.Bytes())
				require.Empty(t, w.Header().Get("Docker-Content-Digest"))
				if mode == "cancel" {
					require.Zero(t, whole.Load())
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				} else {
					require.EqualValues(t, 2, whole.Load())
				}
				return
			}
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, dig, digest.FromBytes(w.Body.Bytes()))
			switch mode {
			case "shared":
				require.Zero(t, whole.Load())
				require.EqualValues(t, 3, attempts.Load())
				require.Eventually(t, func() bool { return sent[0].Load()+sent[1].Load() == int64(len(data)) }, time.Second, time.Millisecond)
				require.Positive(t, sent[0].Load())
				require.Positive(t, sent[1].Load())
				t.Logf("%s provider a=%d c=%d", dig, sent[0].Load(), sent[1].Load())
				// Model CRI retaining the verified response and its image record.
				// Withdraw both original providers. A must now pull from B alone.
				retainLayer(t, b, w.Body.Bytes())
				b.reconcile(ctx, map[string]bool{})
				for _, owner := range nodes {
					owner.providers.replace("a", nil)
					owner.providers.replace("c", nil)
				}
				a := nodes["192.0.2.1"]
				next := httptest.NewRecorder()
				require.True(t, a.fetch(next, req))
				require.Equal(t, dig, digest.FromBytes(next.Body.Bytes()))
			case "busy", "stalled", "bad range", "truncated":
				require.Zero(t, whole.Load())
				require.EqualValues(t, 4, attempts.Load())
			default:
				require.Positive(t, whole.Load())
			}
		})
	}
}

type blockedImages struct {
	images.Store
	entered chan struct{}
}

func (s blockedImages) List(ctx context.Context, _ ...string) ([]images.Image, error) {
	s.entered <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestPeerUploadLimit(t *testing.T) {
	ca, err := certs.NewSelfSignedCertificateAuthority()
	require.NoError(t, err)
	node := testPeer(t, "a", ca, ca)
	entered := make(chan struct{}, maxUploads+1)
	node.images = blockedImages{entered: entered}
	handler := node.server().Handler
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	get := func(ctx context.Context) int {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v2/team/demo/blobs/"+digest.FromString("layer").String()+"?ns=registry.test", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	var wg sync.WaitGroup
	for range maxUploads {
		wg.Go(func() { get(ctx) })
	}
	for range maxUploads {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("upload did not enter")
		}
	}
	require.Equal(t, http.StatusServiceUnavailable, get(ctx))
	cancel()
	wg.Wait()
	require.Equal(t, http.StatusNotFound, get(ctx), "canceled uploads release their slots")
}
