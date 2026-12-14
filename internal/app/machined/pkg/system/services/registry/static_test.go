// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestStaticBlobRange(t *testing.T) {
	data := []byte("static layer")
	dig := digest.FromBytes(data)
	svc := NewService(fstest.MapFS{"blob/sha256-" + dig.Encoded(): {Data: data}}, zap.NewNop())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/{args...}", svc.serveHTTP)

	target := "/v2/team/demo/blobs/" + dig.String() + "?ns=registry.test"
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Range", "bytes=7-11")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Equal(t, "bytes 7-11/12", w.Header().Get("Content-Range"))
	require.Equal(t, dig.String(), w.Header().Get("Docker-Content-Digest"))
	require.Equal(t, "layer", w.Body.String())
}
