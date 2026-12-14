// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package cri_test

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containerd/containerd/v2/core/remotes/docker"
	dockerconfig "github.com/containerd/containerd/v2/core/remotes/docker/config"
	"github.com/opencontainers/go-digest"
	"github.com/pelletier/go-toml/v2"
	"github.com/siderolabs/gen/ensure"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"

	"github.com/siderolabs/talos/internal/app/machined/pkg/controllers/ctest"
	"github.com/siderolabs/talos/internal/pkg/containers/cri/containerd"
	"github.com/siderolabs/talos/internal/pkg/containers/image"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	criconfig "github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/cri"
)

type missTransport struct{ paths *[]string }

func (m missTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	*m.paths = append(*m.paths, req.URL.Host+req.URL.Path)
	w := httptest.NewRecorder()
	w.WriteHeader(http.StatusNotFound)
	return w.Result(), nil
}

func (suite *ConfigSuite) TestPeerResolver() {
	suite.checkPeerResolver("example.com:5443/team/demo")
}

func (suite *ConfigSuite) TestGlobalPeerResolver() {
	suite.checkPeerResolver("*")
}

func (suite *ConfigSuite) checkPeerResolver(pattern string) {
	t := suite.T()
	var calls atomic.Int32
	dgst := digest.FromString("manifest")
	listener := bufconn.Listen(1 << 16)
	origin := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if user, password, ok := r.BasicAuth(); !ok || user != "user" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="origin"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Content-Length", "8")
		w.Header().Set("Docker-Content-Digest", dgst.String())
	})}}
	origin.StartTLS()
	defer origin.Close()
	const host = "example.com:5443"
	cache := criconfig.NewImageCacheConfigV1Alpha1()
	cache.PeerRepositoryList = []string{pattern}
	mirror := criconfig.NewRegistryMirrorConfigV1Alpha1("*")
	mirror.RegistryEndpoints = []criconfig.RegistryEndpoint{
		{EndpointURL: meta.URL{URL: ensure.Value(url.Parse("https://first.test/custom"))}, EndpointOverridePath: new(true)},
		{EndpointURL: meta.URL{URL: ensure.Value(url.Parse("https://second.test"))}},
	}
	auth := criconfig.NewRegistryAuthConfigV1Alpha1(host)
	auth.RegistryUsername = "user"
	auth.RegistryPassword = "secret"
	tls := criconfig.NewRegistryTLSConfigV1Alpha1(host)
	tls.TLSCA = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}))
	suite.Create(config.NewMachineConfig(must(container.New(cache, mirror, auth, tls))))
	for _, static := range []bool{false, true} {
		if static {
			ready := cri.NewImageCacheConfig()
			ready.TypedSpec().Status = cri.ImageCacheStatusReady
			suite.Create(ready)
		}

		var reg cri.RegistriesConfigSpec
		ctest.AssertResource(suite, cri.RegistriesConfigID, func(r *cri.RegistriesConfig, a *assert.Assertions) {
			reg = r.TypedSpec().DeepCopy()
			if a.NotNil(reg.RegistryMirrors[host]) && a.NotEmpty(reg.RegistryMirrors[host].MirrorEndpoints) {
				a.Equal(static, reg.RegistryMirrors[host].MirrorEndpoints[0].PeerCache == cri.PeerCacheWithStatic)
			}
		})
		for _, skip := range []bool{false, true} {
			reg.RegistryMirrors[host].MirrorSkipFallback = skip
			criHosts := loadCRIHosts(t, reg)
			for source, hosts := range map[string]docker.RegistryHosts{"native": image.RegistryHosts(reg), "cri": criHosts} {
				for _, tag := range []bool{true, false} {
					calls.Store(0)

					var paths []string
					resolver := docker.NewResolver(docker.ResolverOptions{Hosts: func(name string) ([]docker.RegistryHost, error) {
						entries, e := hosts(name)
						for i := range entries {
							if entries[i].Host == host {
								tr := entries[i].Client.Transport.(*http.Transport)
								tr.Proxy = nil
								tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return listener.DialContext(ctx) }
							} else {
								entries[i].Client = &http.Client{Transport: missTransport{&paths}}
							}
						}
						return entries, e
					}})

					suffix := "/team/demo/manifests/latest"
					ref := host + "/team/demo:latest"
					var want []string
					if !tag {
						suffix = "/team/demo/manifests/" + dgst.String()
						ref = host + "/team/demo@" + dgst.String()
					}
					if static || !tag {
						want = append(want, constants.RegistrydListenAddress+"/v2"+suffix)
					}
					want = append(want, "first.test/custom"+suffix, "second.test/v2"+suffix)

					_, desc, e := resolver.Resolve(t.Context(), ref)
					if skip {
						assert.Error(t, e, source)
						assert.Zero(t, calls.Load(), source)
						if !tag {
							for _, path := range want {
								want = append(want, strings.Replace(path, "/manifests/", "/blobs/", 1))
							}
						}
					} else {
						assert.NoError(t, e, source)
						assert.Equal(t, dgst, desc.Digest, source)
						assert.EqualValues(t, 2, calls.Load(), source)
					}
					assert.Equal(t, want, paths, source)
				}
			}
		}
	}
}

func loadCRIHosts(t *testing.T, reg cri.RegistriesConfigSpec) docker.RegistryHosts {
	t.Helper()

	root := t.TempDir()
	files, err := containerd.GenerateHosts(reg, root)
	require.NoError(t, err)
	for dir, entries := range files.Directories {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0700))
		for _, f := range entries.Files {
			require.NoError(t, os.WriteFile(filepath.Join(root, dir, f.Name), f.Contents, f.Mode))
		}
	}

	var cfg containerd.Config
	raw, err := containerd.GenerateCRIConfig(reg)
	require.NoError(t, err)
	require.NoError(t, toml.Unmarshal(raw, &cfg))
	require.NotContains(t, cfg.Plugins.CRI.Registry.Configs, constants.RegistrydListenAddress)

	return dockerconfig.ConfigureHosts(t.Context(), dockerconfig.HostOptions{
		HostDir: dockerconfig.HostDirFromRoot(root),
		Credentials: func(name string) (string, string, error) {
			if auth := cfg.Plugins.CRI.Registry.Configs[name].Auth; auth != nil {
				return auth.Username, auth.Password, nil
			}

			return "", "", nil
		},
	})
}
