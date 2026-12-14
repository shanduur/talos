// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package registry provides a simple container registry service.
package registry

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/siderolabs/gen/xerrors"
	"go.uber.org/zap"

	"github.com/siderolabs/talos/pkg/machinery/constants"
)

// NewService creates a new instance of the registry service.
func NewService(root fs.FS, logger *zap.Logger) *Service {
	return &Service{root: root, logger: logger}
}

// Service is a container registry service.
type Service struct {
	logger *zap.Logger
	root   fs.FS
	peers  *peerCache
}

type config struct {
	st          state.State
	addr        string
	tlsKeyPath  string
	tlsCertPath string
}

// Option is a functional option for configuring the service.
type Option func(*config)

// WithPeers enables native discovery when the active config allows sharing.
func WithPeers(st state.State) Option {
	return func(c *config) { c.st = st }
}

// WithTLS enables TLS with the given certificate and key paths.
func WithTLS(certPath, keyPath string) Option {
	return func(c *config) {
		c.tlsCertPath = certPath
		c.tlsKeyPath = keyPath
	}
}

// WithAddress sets the address to listen on.
func WithAddress(addr string) Option {
	return func(c *config) {
		c.addr = addr
	}
}

// Run is an entrypoint to the API service.
func (svc *Service) Run(ctx context.Context, options ...Option) error {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v2/{args...}", svc.serveHTTP)

	giveOk := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	for _, p := range []string{"v2", "healthz"} {
		mux.HandleFunc("GET /"+p, giveOk)
		mux.HandleFunc("GET /"+p+"/{$}", giveOk)
	}

	cfg := &config{
		addr: constants.RegistrydListenAddress,
	}

	for _, option := range options {
		option(cfg)
	}

	errCh := make(chan error, 1)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	server := http.Server{Addr: cfg.addr, Handler: mux, BaseContext: func(net.Listener) context.Context { return ctx }}

	if cfg.st != nil {
		svc.peers = &peerCache{
			providers:  new(providerTable),
			stagingDir: constants.EphemeralMountPoint,
			assemblies: make(chan struct{}, maxAssemblies),
			st:         cfg.st,
			logger:     svc.logger,
			dial:       (&net.Dialer{Timeout: time.Second}).DialContext,
			clientPath: constants.KubeletPKIDir + "/kubelet-client-current.pem",
		}

		listener := &peerListener{serve: svc.peers.serve}
		mux.HandleFunc("GET /healthz/peers", listener.health)

		var peers sync.WaitGroup
		defer peers.Wait()

		peers.Go(func() {
			if err := svc.peers.run(ctx, listener); err != nil {
				svc.logger.Warn("peer sharing unavailable", zap.Error(err))
			}
		})
	}

	context.AfterFunc(ctx, func() {
		svc.logger.Info("shutting down registry server", zap.String("addr", server.Addr))

		shutdownCtx, shutdownCtxCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCtxCancel()

		errCh <- server.Shutdown(shutdownCtx)
	})

	svc.logger.Info("starting registry server", zap.String("addr", server.Addr))

	var err error

	if cfg.tlsCertPath != "" && cfg.tlsKeyPath != "" {
		err = server.ListenAndServeTLS(cfg.tlsCertPath, cfg.tlsKeyPath)
	} else {
		err = server.ListenAndServe()
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	cancel()

	err = cmp.Or(err, <-errCh)

	svc.logger.Info("registry server stopped", zap.Error(err))

	return err
}

func (svc *Service) serveHTTP(w http.ResponseWriter, req *http.Request) {
	if err := svc.handler(w, req); err != nil {
		status := getStatusCode(err)
		if svc.peers != nil && status == http.StatusNotFound && svc.peers.fetch(w, req) {
			return
		}
		svc.logger.Error("failed to handle request", zap.Error(err))
		w.WriteHeader(status)
	}
}

//nolint:gocyclo
func (svc *Service) handler(w http.ResponseWriter, req *http.Request) (returnErr error) {
	logger := svc.logger.With(
		zap.String("method", req.Method),
		zap.String("url", req.URL.String()),
		zap.String("remote_addr", req.RemoteAddr),
	)

	p, err := extractParams(req)
	if err != nil {
		return fmt.Errorf("failed to extract params: %w", err)
	}

	logger.Info(
		"image request",
		zap.String("name", p.name),
		zap.String("digest", p.dig),
		zap.Bool("is_blob", p.isBlob),
		zap.String("registry", p.registry),
	)

	if p.registry == "" {
		p.registry, err = svc.tryFindRegistry(p)
		if err != nil {
			return err
		}

		if p.registry == "" {
			return fmt.Errorf("failed to extract params: %w", xerrors.NewTaggedf[badRequestTag]("missing ns"))
		}
	}

	ref, err := svc.resolveCanonicalRef(p)
	if err != nil {
		return err
	}

	dir := "blob"
	if !p.isBlob {
		dir = filepath.Join("manifests", handleRegistryWithPort(ref, p), "digest")
	}

	dig := ref.Digest()
	if err := dig.Validate(); err != nil {
		return err
	}

	file, err := svc.root.Open(filepath.Join(dir, digestFilename(dig)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errdefs.ErrNotFound) {
			return xerrors.NewTagged[notFoundTag](err)
		}

		return err
	}
	defer func() { returnErr = cmp.Or(returnErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Docker-Content-Digest", dig.String())

	if p.isBlob {
		reader, ok := file.(io.ReaderAt)
		if !ok {
			return fmt.Errorf("blob %s does not support random access", dig)
		}

		http.ServeContent(w, req, dig.String(), getATime(info), io.NewSectionReader(reader, 0, info.Size()))

		return nil
	}

	manifest := make([]byte, info.Size())
	if _, err = io.ReadFull(file, manifest); err != nil {
		return err
	}

	mediaType, err := manifestMediaType(manifest)
	if err != nil {
		return err
	}

	w.Header().Set("Content-Type", mediaType)
	if req.Method != http.MethodHead {
		http.ServeContent(w, req, dig.String(), getATime(info), bytes.NewReader(manifest))
	}

	return nil
}

func (svc *Service) resolveCanonicalRef(p params) (reference.Canonical, error) {
	ref, err := reference.ParseDockerRef(p.String())
	if err != nil {
		return nil, xerrors.NewTaggedf[badRequestTag]("failed to parse docker ref %q: %w", p.String(), err)
	}

	cRef, ok := ref.(reference.Canonical)
	if ok {
		return cRef, nil
	}

	namedTagged, ok := ref.(reference.NamedTagged)
	if !ok {
		return nil, fmt.Errorf("incorrect reference type: %T", ref)
	}

	namedTaggedName := handleRegistryWithPort(namedTagged, p)

	taggedFile := filepath.Join("manifests", namedTaggedName, "reference", namedTagged.Tag())

	ntSum, err := hashFile(taggedFile, svc.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, xerrors.NewTagged[notFoundTag](err)
		}

		return nil, fmt.Errorf("failed to hash manifest: %w", err)
	}

	dig := digest.NewDigestFromBytes(digest.SHA256, ntSum)
	sha256file := filepath.Join("manifests", namedTaggedName, "digest", digestFilename(dig))

	sSum, err := hashFile(sha256file, svc.root)
	if err != nil {
		return nil, fmt.Errorf("failed to hash '%x': %w", sSum, err)
	}

	if !bytes.Equal(ntSum, sSum) {
		return nil, fmt.Errorf("hash for '%s' is not equal for hash to '%s'", taggedFile, sha256file)
	}

	return reference.WithDigest(namedTagged, dig)
}

func handleRegistryWithPort(namedTagged reference.Named, p params) string {
	namedTaggedName := namedTagged.Name()

	idx := strings.LastIndex(p.registry, ":")
	if idx > 0 {
		path := strings.TrimPrefix(namedTaggedName, p.registry)

		namedTaggedName = p.registry[:idx] + "_" + p.registry[idx+1:] + "_" + path
	}

	return namedTaggedName
}

func createRegistryWithPort(s string) string {
	parts := strings.SplitN(s, "_", 3)
	if len(parts) < 3 {
		return s
	}

	return parts[0] + ":" + parts[1] + parts[2]
}

func hashFile(f string, where fs.FS) (_ []byte, returnErr error) {
	data, err := where.Open(f)
	if err != nil {
		return nil, err
	}

	defer func() { returnErr = cmp.Or(returnErr, data.Close()) }()

	h := sha256.New()
	if _, err = io.Copy(h, data); err != nil {
		return nil, err
	}

	return h.Sum(nil), nil
}

func digestFilename(dig digest.Digest) string {
	return strings.Replace(dig.String(), "sha256:", "sha256-", 1)
}

func manifestMediaType(manifestBlob []byte) (string, error) {
	var manifest struct {
		MediaType string          `json:"mediaType"`
		Manifests json.RawMessage `json:"manifests"`
		Layers    json.RawMessage `json:"layers"`
		Config    json.RawMessage `json:"config"`
	}

	if err := json.Unmarshal(manifestBlob, &manifest); err != nil {
		return "", fmt.Errorf("failed to unmarshal manifest: %w", err)
	}

	mediaType := manifest.MediaType
	if mediaType == "" {
		// OCI manifests may omit the top-level mediaType field; infer from structure.
		switch {
		case manifest.Manifests != nil:
			mediaType = ocispec.MediaTypeImageIndex
		case manifest.Layers != nil || manifest.Config != nil:
			mediaType = ocispec.MediaTypeImageManifest
		default:
			return "", fmt.Errorf("media type is empty and cannot be inferred")
		}
	}

	return mediaType, nil
}

func getStatusCode(err error) int {
	switch {
	case xerrors.TagIs[notFoundTag](err):
		return http.StatusNotFound
	case xerrors.TagIs[badRequestTag](err):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

type (
	notFoundTag   struct{}
	badRequestTag struct{}
)

func (svc *Service) tryFindRegistry(p params) (string, error) {
	entries, err := fs.ReadDir(svc.root, "manifests")
	if err != nil {
		return "", fmt.Errorf("failed to read manifests directory: %w", err)
	}

	for _, entry := range entries {
		p.registry = createRegistryWithPort(entry.Name())

		ref, err := reference.ParseDockerRef(p.String())
		if err != nil {
			return "", xerrors.NewTaggedf[badRequestTag]("failed to parse docker ref %q: %w", p.String(), err)
		}

		namedTaggedName := handleRegistryWithPort(ref, p)

		taggedFile := filepath.Join("manifests", namedTaggedName, "reference")

		if _, err := fs.Stat(svc.root, taggedFile); err == nil {
			return p.registry, nil
		}
	}

	return "", nil
}
