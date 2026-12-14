// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync/atomic"
	"testing"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/content/proxy"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/containerd/v2/plugins/services/content/contentserver"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// Exercise containerd's proxy and content service over in-memory gRPC.
func proxyStore(t testing.TB) (content.Store, *atomic.Int32) {
	t.Helper()
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	contentapi.RegisterContentServer(server, contentserver.New(store))
	go server.Serve(listener) //nolint:errcheck
	t.Cleanup(server.Stop)

	var streams atomic.Int32
	conn, err := grpc.NewClient("passthrough:///content",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			if desc.StreamName == "Read" {
				streams.Add(1)
			}
			return streamer(ctx, desc, cc, method, opts...)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return proxy.NewContentStore(conn), &streams
}

func storeBlob(t testing.TB, store content.Store, data []byte) ocispec.Descriptor {
	t.Helper()
	d := ocispec.Descriptor{Digest: digest.FromBytes(data), Size: int64(len(data))}
	require.NoError(t, content.WriteBlob(t.Context(), store, d.Digest.String(), bytes.NewReader(data), d))
	return d
}

func TestTraversalBudget(t *testing.T) {
	store, streams := proxyStore(t)
	d := storeBlob(t, store, []byte(`{"manifests":[]}`))
	d.MediaType = ocispec.MediaTypeImageIndex
	budget := &traversalProvider{Provider: store, remaining: 2 * d.Size}
	mismatch := d
	mismatch.Size--
	_, err := images.Children(t.Context(), budget, mismatch)
	require.Error(t, err)
	require.Zero(t, int(streams.Load()))
	for range 2 {
		_, err = images.Children(t.Context(), budget, d)
		require.NoError(t, err)
	}
	_, err = images.Children(t.Context(), budget, d)
	require.Error(t, err)
	require.Equal(t, 2, int(streams.Load()))
	require.Zero(t, budget.remaining)

	// Count every occurrence in the queue, even repeated children.
	child := ocispec.Descriptor{Digest: digest.FromString("manifest"), MediaType: ocispec.MediaTypeImageManifest}
	for _, n := range []int{maxDescriptors - 1, maxDescriptors} {
		index := ocispec.Index{Manifests: make([]ocispec.Descriptor, n)}
		for i := range index.Manifests {
			index.Manifests[i] = child
		}
		data, err := json.Marshal(index)
		require.NoError(t, err)
		d = storeBlob(t, store, data)
		d.MediaType = ocispec.MediaTypeImageIndex
		records := []images.Image{{Name: "registry.test/team/demo:latest", Target: d}}
		_, ok := findDescriptor(t.Context(), store, records, params{registry: "registry.test", name: "team/demo", dig: child.Digest.String()})
		require.Equal(t, n < maxDescriptors, ok)
	}
}

func TestBufferedSection(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), streamBufferSize)
	store, streams := proxyStore(t)
	reader, err := store.ReaderAt(t.Context(), storeBlob(t, store, data))
	require.NoError(t, err)
	defer reader.Close()
	section := &bufferedSection{section: io.NewSectionReader(reader, 0, reader.Size())}
	n, err := io.Copy(io.Discard, section)
	require.NoError(t, err)
	require.Equal(t, int64(len(data)), n)
	require.Equal(t, 4, int(streams.Load()))
	for _, offset := range []int64{3, 1, reader.Size() - 8} {
		_, err = section.Seek(offset, io.SeekStart)
		require.NoError(t, err)
		b := make([]byte, 7)
		_, err = io.ReadFull(section, b)
		require.NoError(t, err)
		require.Equal(t, data[offset:offset+7], b)
		pos, err := section.Seek(0, io.SeekCurrent)
		require.NoError(t, err)
		require.Equal(t, offset+7, pos)
	}
}

func BenchmarkPeerProxy(b *testing.B) {
	store, streams := proxyStore(b)
	reader, err := store.ReaderAt(b.Context(), storeBlob(b, store, make([]byte, 4*streamBufferSize)))
	require.NoError(b, err)
	defer reader.Close()
	for _, mode := range []string{"direct", "buffered"} {
		b.Run(mode, func(b *testing.B) {
			streams.Store(0)
			buf := make([]byte, 32<<10)
			b.SetBytes(reader.Size())
			for b.Loop() {
				section := io.NewSectionReader(reader, 0, reader.Size())
				var src io.Reader = section
				if mode == "buffered" {
					src = &bufferedSection{section: section}
				}
				_, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, src, buf)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(streams.Load())/float64(b.N), "streams/op")
		})
	}
}
