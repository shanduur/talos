// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

//go:build integration_api && integration_k8s

package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

type peerObject struct {
	media string
	data  []byte
}

type peerOrigin struct {
	objects                 map[digest.Digest]peerObject
	manifest, config, layer digest.Digest
	layerClient             atomic.Pointer[netip.Addr]
	offline                 atomic.Bool
	offlineRequests         atomic.Int64
}

// Build a scratch image whose executable, compressed layer, config and manifest
// are unique to this run. The termination message proves the executable ran.
func newPeerOrigin(t *testing.T, arch, id string) *peerOrigin {
	t.Helper()
	dir := t.TempDir()
	program := fmt.Sprintf(`package main
import "os"
func main() {
 if err := os.WriteFile("/dev/termination-log", []byte(%q), 0600); err != nil { panic(err) }
}
`, id)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(program), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", "demo", "main.go")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	binary, err := os.ReadFile(filepath.Join(dir, "demo"))
	require.NoError(t, err)

	var raw, compressed bytes.Buffer
	tw := tar.NewWriter(&raw)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "demo", Mode: 0o755, Size: int64(len(binary))}))
	_, err = tw.Write(binary)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	zw := gzip.NewWriter(&compressed)
	_, err = zw.Write(raw.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	origin := &peerOrigin{objects: map[digest.Digest]peerObject{}}
	add := func(media string, data []byte) ocispec.Descriptor {
		key := digest.FromBytes(data)
		origin.objects[key] = peerObject{media, data}
		return ocispec.Descriptor{MediaType: media, Digest: key, Size: int64(len(data))}
	}
	config, err := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: arch},
		Config:   ocispec.ImageConfig{Entrypoint: []string{"/demo"}, User: "65534"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(raw.Bytes())}},
	})
	require.NoError(t, err)
	layer := add(ocispec.MediaTypeImageLayerGzip, compressed.Bytes())
	cfg := add(ocispec.MediaTypeImageConfig, config)
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    cfg,
		Layers:    []ocispec.Descriptor{layer},
	})
	require.NoError(t, err)
	origin.manifest = add(ocispec.MediaTypeImageManifest, manifest).Digest
	origin.config = cfg.Digest
	origin.layer = layer.Digest
	return origin
}

func (origin *peerOrigin) start(t *testing.T, gateway netip.Addr) *url.URL {
	t.Helper()
	listener, err := net.Listen("tcp", netip.AddrPortFrom(gateway, 0).String())
	require.NoError(t, err)
	server := &http.Server{Handler: origin, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})

	return &url.URL{Scheme: "http", Host: listener.Addr().String()}
}

func (origin *peerOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Count every attempt, including HEAD, unknown paths and failed fallback.
	if origin.offline.Load() {
		origin.offlineRequests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	key := digest.Digest(path.Base(r.URL.Path))
	obj, ok := origin.objects[key]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", obj.media)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("Docker-Content-Digest", key.String())
	if r.Method == http.MethodGet {
		n, err := w.Write(obj.data)
		if err == nil && n == len(obj.data) && key == origin.layer {
			if remote, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
				origin.layerClient.Store(new(remote.Addr().Unmap()))
			}
		}
	}
}
