// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

//go:build integration_api && integration_k8s

package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"debug/elf"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestPeerOrigin(t *testing.T) {
	origin := newPeerOrigin(t, "amd64", "test-marker")
	require.Len(t, origin.objects, 3)
	for key, obj := range origin.objects {
		require.Equal(t, key, digest.FromBytes(obj.data))
	}
	var manifest ocispec.Manifest
	require.NoError(t, json.Unmarshal(origin.objects[origin.manifest].data, &manifest))
	require.Len(t, manifest.Layers, 1)
	require.Equal(t, origin.layer, manifest.Layers[0].Digest)
	var config ocispec.Image
	require.NoError(t, json.Unmarshal(origin.objects[manifest.Config.Digest].data, &config))
	require.Equal(t, []string{"/demo"}, config.Config.Entrypoint)

	request := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		origin.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	path := "/v2/team/demo/blobs/" + origin.layer.String() + "?ns=registry.test"
	require.Equal(t, http.StatusOK, request(http.MethodHead, path).Code)
	require.Nil(t, origin.layerClient.Load())
	response := request(http.MethodGet, path)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, origin.layer.String(), response.Header().Get("Docker-Content-Digest"))
	require.NotNil(t, origin.layerClient.Load())
	require.Equal(t, netip.MustParseAddr("192.0.2.1"), *origin.layerClient.Load())
	gz, err := gzip.NewReader(response.Body)
	require.NoError(t, err)
	raw, err := io.ReadAll(gz)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.Equal(t, []digest.Digest{digest.FromBytes(raw)}, config.RootFS.DiffIDs)
	archive := tar.NewReader(bytes.NewReader(raw))
	header, err := archive.Next()
	require.NoError(t, err)
	require.Equal(t, "demo", header.Name)
	require.NotZero(t, header.Mode&0o111)
	binary, err := io.ReadAll(archive)
	require.NoError(t, err)
	executable, err := elf.NewFile(bytes.NewReader(binary))
	require.NoError(t, err)
	require.Equal(t, elf.EM_X86_64, executable.Machine)
	require.Nil(t, executable.Section(".interp"))

	origin.offline.Store(true)
	require.Zero(t, origin.offlineRequests.Load())
	require.Equal(t, http.StatusServiceUnavailable, request(http.MethodHead, path).Code)
	require.Equal(t, http.StatusServiceUnavailable, request(http.MethodGet, path).Code)
	require.Equal(t, http.StatusServiceUnavailable, request(http.MethodGet, "/v2/").Code)
	require.EqualValues(t, 3, origin.offlineRequests.Load())
}

func TestPeerTransfer(t *testing.T) {
	key := digest.FromString("manifest")
	line := `received peer content {"digest": "` + key.String() + `", "bytes": 234}`
	require.True(t, peerTransfer(line, "received", key))
	require.False(t, peerTransfer(line, "served", key))
	require.False(t, peerTransfer(line, "received", digest.FromString("layer")))
	require.False(t, peerTransfer("received peer content "+key.String()+"\n"+`{"bytes": 2}`, "received", key))
	require.False(t, peerTransfer("received peer content "+key.String()+` {"bytes": 0}`, "received", key))
}

func TestPeerRetention(t *testing.T) {
	const images = "[plugins.\"io.containerd.cri.v1.images\"]\n"
	require.True(t, hasLayerDiscard([]byte(images+"discard_unpacked_layers = false"), false))
	require.True(t, hasLayerDiscard([]byte(images+"discard_unpacked_layers = true"), true))
	for _, data := range []string{images, images + "discard_unpacked_layers = true", images + "discard_unpacked_layers = ", "discard_unpacked_layers = false"} {
		require.False(t, hasLayerDiscard([]byte(data), false), data)
	}
}
