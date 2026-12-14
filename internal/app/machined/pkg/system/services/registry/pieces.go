// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"context"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	"go.uber.org/zap"
)

const (
	pieceSize       = 4 << 20
	maxAssemblySize = 512 << 20
	maxAssemblies   = 2
	maxSources      = 4
	maxUploads      = 4
	// Leave time to reassign a stalled range before assembly expires.
	pieceTimeout = 5 * time.Second
	// Leave five seconds for fallback before containerd stops waiting for headers.
	assemblyTimeout = 25 * time.Second
	transferTimeout = 5 * time.Minute
)

type blobTransfer struct {
	contributors []peerSource
	tr           *http.Transport
	file         *os.File
	dig          string
	size         int64
}

// Size is only a scheduling hint. Every range must agree, and only the
// requested digest can authenticate the completed file.
func blobSize(ctx context.Context, tr *http.Transport, sources []peerSource, dig string) int64 {
	for _, source := range sources {
		resp := source.request(ctx, tr, http.MethodHead, dig, "")
		if resp == nil {
			continue
		}
		resp.Body.Close() //nolint:errcheck
		if resp.ContentLength >= 0 {
			return resp.ContentLength
		}
	}
	return -1
}

func (peer *peerCache) stage(ctx context.Context, tr *http.Transport, sources iter.Seq[peerSource], p params, r *http.Request) *blobTransfer {
	if !p.isBlob || r.Method != http.MethodGet || r.Header.Get("Range") != "" || len(peer.assemblies) == cap(peer.assemblies) {
		return nil
	}

	var contributors []peerSource
	for source := range sources {
		contributors = append(contributors, source)
		if len(contributors) == maxSources {
			break
		}
	}

	if len(contributors) < 2 {
		return nil
	}

	size := blobSize(ctx, tr, contributors, p.dig)
	if size < 2*pieceSize || size > maxAssemblySize {
		return nil
	}

	select {
	case peer.assemblies <- struct{}{}:
	default:
		return nil
	}
	file, err := os.CreateTemp(peer.stagingDir, ".registryd-*")
	if err == nil {
		// Keep staging outside both content stores and unlink before the first byte.
		if os.Remove(file.Name()) == nil {
			return &blobTransfer{contributors: contributors, tr: tr, file: file, dig: p.dig, size: size}
		}
		file.Close() //nolint:errcheck
	}
	<-peer.assemblies
	return nil
}

func (b blobTransfer) fetchVerified(ctx context.Context, sources iter.Seq[peerSource]) bool {
	if b.downloadPieces(ctx) && b.verify(ctx) {
		return true
	}

	// A failed digest cannot identify the bad contributor. Overwrite the
	// entire file from one provider at a time before checking it again.
	for source := range sources {
		if ctx.Err() != nil {
			break
		}
		if b.download(ctx, source, 0, b.size) && b.verify(ctx) {
			return true
		}
	}

	return false
}

func (b blobTransfer) serve(w http.ResponseWriter, logger *zap.Logger) {
	// A stalled loopback client must not hold the unlinked file forever.
	controller := http.NewResponseController(w)
	if controller.SetWriteDeadline(time.Now().Add(transferTimeout)) == nil {
		defer controller.SetWriteDeadline(time.Time{}) //nolint:errcheck
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(b.size, 10))
	w.Header().Set("Docker-Content-Digest", b.dig)
	w.Header().Set("Accept-Ranges", "bytes")
	n, err := io.Copy(w, io.NewSectionReader(b.file, 0, b.size))
	logger.Info("received peer blob", zap.String("digest", b.dig), zap.Int64("bytes", n), zap.Error(err))
}

// Each round assigns distinct offsets and at most one request per node.
// Retire a failing source and requeue only its piece. This bounds attempts
// by the number of pieces plus the number of sources.
func (b blobTransfer) downloadPieces(ctx context.Context) bool {
	var pending []int64
	for offset := int64(0); offset < b.size; offset += pieceSize {
		pending = append(pending, offset)
	}

	active := b.contributors
	for len(pending) > 0 && len(active) > 0 && ctx.Err() == nil {
		batch := pending[:min(len(active), len(pending))]
		pending = pending[len(batch):]

		var wg sync.WaitGroup
		var success [maxSources]bool
		for i, offset := range batch {
			wg.Go(func() {
				success[i] = b.download(ctx, active[i], offset, min(pieceSize, b.size-offset))
			})
		}
		wg.Wait()

		for i, offset := range slices.Backward(batch) {
			if !success[i] {
				pending = append(pending, offset)
				active = slices.Delete(active, i, i+1)
			}
		}
	}

	return len(pending) == 0
}

func (b blobTransfer) download(ctx context.Context, source peerSource, offset, length int64) bool {
	status := http.StatusOK
	var byteRange, contentRange string
	var cancel context.CancelFunc
	if length == b.size {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithTimeout(ctx, pieceTimeout)

		status = http.StatusPartialContent
		end := offset + length - 1
		byteRange = fmt.Sprintf("bytes=%d-%d", offset, end)
		contentRange = fmt.Sprintf("bytes %d-%d/%d", offset, end, b.size)
	}
	defer cancel()

	resp := source.request(ctx, b.tr, http.MethodGet, b.dig, byteRange)
	if resp == nil {
		return false
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != status || resp.ContentLength != length ||
		resp.Header.Get("Content-Range") != contentRange || resp.Header.Get("Content-Encoding") != "" {
		return false
	}

	timer := time.AfterFunc(peerReadIdle, cancel)
	defer timer.Stop()
	n, err := io.CopyN(io.NewOffsetWriter(b.file, offset), idleReader{resp.Body, timer}, length)
	return err == nil && n == length && ctx.Err() == nil
}

func (b blobTransfer) verify(ctx context.Context) bool {
	v := digest.Digest(b.dig).Verifier()
	reader := io.NewSectionReader(b.file, 0, b.size)
	for left := b.size; left > 0; {
		if ctx.Err() != nil {
			return false
		}
		n, err := io.CopyN(v, reader, min(left, streamBufferSize))
		if err != nil {
			return false
		}
		left -= n
	}
	return v.Verified()
}
