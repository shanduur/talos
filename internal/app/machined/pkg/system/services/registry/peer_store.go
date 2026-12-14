// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"bufio"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"

	criconfig "github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/constants"
)

const (
	maxDocumentSize   = 8 << 20
	maxTraversalBytes = 32 << 20
	maxDescriptors    = 4096
	streamBufferSize  = 1 << 20
)

// ReadBlob allocates from the opened reader's size, not the descriptor.
// Check and charge that same reader before handing it to images.Children.
type traversalProvider struct {
	content.Provider
	remaining int64
}

func (p *traversalProvider) ReaderAt(ctx context.Context, d ocispec.Descriptor) (content.ReaderAt, error) {
	if d.Size <= 0 || d.Size > maxDocumentSize || d.Size > p.remaining {
		return nil, errors.New("peer metadata exceeds traversal budget")
	}
	r, err := p.Provider.ReaderAt(ctx, d)
	if err != nil {
		return nil, err
	}
	if r.Size() != d.Size {
		r.Close() //nolint:errcheck
		return nil, errors.New("peer metadata size mismatch")
	}
	p.remaining -= d.Size
	return r, nil
}

// Compare the explicit repository before parsing: registry aliases and shorthand
// must not authorize a different containerd record.
func matchesPeerImageRecord(record, repository string) bool {
	if record == repository {
		return true
	}
	suffix, ok := strings.CutPrefix(record, repository)
	if !ok || !(strings.HasPrefix(suffix, ":") || strings.HasPrefix(suffix, "@")) {
		return false
	}
	_, err := name.ParseReference(record, name.StrictValidation)
	return err == nil
}

// Start from image records on every request. A cached digest-to-repository
// mapping could outlive the image that authorized access to the content.
func findDescriptor(ctx context.Context, provider content.Provider, records []images.Image, p params) (ocispec.Descriptor, bool) {
	return walkRepository(ctx, provider, records, p.registry+"/"+p.name, func(d ocispec.Descriptor, manifest bool) bool {
		return d.Digest.String() == p.dig && manifest != p.isBlob
	})
}

func walkRepository(ctx context.Context, provider content.Provider, records []images.Image, repo string, visit func(ocispec.Descriptor, bool) bool) (ocispec.Descriptor, bool) {
	budget := &traversalProvider{Provider: provider, remaining: maxTraversalBytes}
	remaining := maxDescriptors
	var pending []ocispec.Descriptor
	for _, record := range records {
		if ctx.Err() != nil {
			return ocispec.Descriptor{}, false
		}
		if matchesPeerImageRecord(record.Name, repo) &&
			(images.IsManifestType(record.Target.MediaType) || images.IsIndexType(record.Target.MediaType)) {
			if remaining == 0 {
				return ocispec.Descriptor{}, false
			}
			remaining--
			pending = append(pending, record.Target)
		}
	}

	seen := map[digest.Digest]bool{}
	for len(pending) > 0 && ctx.Err() == nil {
		d := pending[0]
		pending = pending[1:]
		manifest := images.IsIndexType(d.MediaType) || images.IsManifestType(d.MediaType)
		if visit(d, manifest) {
			return d, true
		}
		if !manifest || seen[d.Digest] {
			continue
		}
		seen[d.Digest] = true
		// Ignore embedded descriptor data. Only traverse local content.
		d.Data = nil
		children, err := images.Children(ctx, budget, d)
		if err == nil {
			if len(children) > remaining {
				return ocispec.Descriptor{}, false
			}
			remaining -= len(children)
			pending = append(pending, children...)
		}
	}
	return ocispec.Descriptor{}, false
}

// A descriptor in an index or manifest does not imply the bytes are retained.
func (peer *peerCache) inventory(ctx context.Context, patterns []string) ([]string, error) {
	ctx = namespaces.WithNamespace(ctx, constants.K8sContainerdNamespace)
	records, err := peer.images.List(ctx)
	if err != nil {
		return nil, err
	}
	repos := map[string][]images.Image{}
	for _, record := range records {
		host, path, _ := strings.Cut(record.Name, "/")
		path, _, _ = strings.Cut(path, "@")
		path, _, _ = strings.Cut(path, ":")
		if criconfig.PeerRepositoryAllowed(patterns, host, path) {
			repo := host + "/" + path
			repos[repo] = append(repos[repo], record)
		}
	}

	var keys []string
	// Keep the advertised subset stable when the inventory hits its cap.
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		seen := map[digest.Digest]bool{}
		walkRepository(ctx, peer.store, repos[repo], repo, func(d ocispec.Descriptor, _ bool) bool {
			if seen[d.Digest] || !validDigest(d.Digest.String()) {
				return false
			}
			reader, err := peer.store.ReaderAt(ctx, ocispec.Descriptor{Digest: d.Digest})
			if err != nil {
				return false
			}
			defer reader.Close() //nolint:errcheck
			if reader.Size() == d.Size {
				seen[d.Digest] = true
				keys = append(keys, repo+"@"+d.Digest.String())
			}
			return len(keys) == maxDescriptors
		})
		if len(keys) == maxDescriptors || ctx.Err() != nil {
			break
		}
	}
	return keys, ctx.Err()
}

// serveLocal is the entire peer data path. It cannot resolve or pull images.
func (peer *peerCache) serveLocal(w http.ResponseWriter, r *http.Request) {
	p, ok := peer.eligible(r)
	if !ok {
		http.NotFound(w, r)
		return
	}

	ctx := namespaces.WithNamespace(r.Context(), constants.K8sContainerdNamespace)
	// Filter at the image service to avoid transferring unrelated records.
	// findDescriptor still checks each parsed repository before trusting it.
	repo := regexp.QuoteMeta(p.registry + "/" + p.name)
	records, err := peer.images.List(ctx, "name~="+strconv.Quote("^"+repo+"([:@]|$)"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	desc, ok := findDescriptor(ctx, peer.store, records, p)
	if !ok {
		http.NotFound(w, r)
		return
	}

	reader, err := peer.store.ReaderAt(ctx, ocispec.Descriptor{Digest: desc.Digest})
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer reader.Close() //nolint:errcheck
	if reader.Size() != desc.Size {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Docker-Content-Digest", p.dig)
	w.Header().Set("Content-Type", "application/octet-stream")
	if !p.isBlob {
		w.Header().Set("Content-Type", desc.MediaType)
	}
	section := &bufferedSection{section: io.NewSectionReader(reader, 0, reader.Size())}
	counter := &countingWriter{ResponseWriter: w}
	http.ServeContent(counter, r, "", time.Time{}, section)
	peer.logger.Info("served peer content", zap.String("digest", p.dig), zap.Int64("bytes", counter.bytes))
}

type countingWriter struct {
	http.ResponseWriter
	bytes int64
}

func (w *countingWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.bytes += int64(n)
	return n, err
}

// Each ReadAt on containerd's proxy starts a new RPC. Read ahead in bounded
// chunks, lazily so that HEAD requests do not allocate a layer buffer.
type bufferedSection struct {
	section *io.SectionReader
	buffer  *bufio.Reader
}

func (s *bufferedSection) Read(b []byte) (int, error) {
	if s.buffer == nil {
		s.buffer = bufio.NewReaderSize(s.section, int(min(s.section.Size(), streamBufferSize)))
	}
	return s.buffer.Read(b)
}

func (s *bufferedSection) Seek(offset int64, whence int) (int64, error) {
	if s.buffer != nil {
		if whence == io.SeekCurrent {
			offset -= int64(s.buffer.Buffered())
		}
		s.buffer.Reset(s.section)
	}
	return s.section.Seek(offset, whence)
}
