// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"iter"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	criconfig "github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/resources/cluster"
)

const (
	refreshInterval = 15 * time.Second
	providerTTL     = 4 * refreshInterval
	maxRecords      = 65536
	maxProviders    = 8
)

type membership struct {
	self  string
	byIP  map[netip.Addr]*cluster.Member
	nodes map[string][]netip.Addr
}

// Rendezvous hashing includes self even when discovery omits the local member.
// Address changes and duplicate member records do not move keys.
func (m membership) owners(key string) []string {
	var ids []string
	var scores [2][sha256.Size]byte
	for id := range m.nodes {
		score := sha256.Sum256([]byte(key + "\x00" + id))
		for i := range scores {
			if i == len(ids) {
				ids = append(ids, id)
				scores[i] = score
				break
			}
			if cmp := bytes.Compare(score[:], scores[i][:]); cmp > 0 || cmp == 0 && id < ids[i] {
				ids[i], id = id, ids[i]
				scores[i], score = score, scores[i]
			}
		}
	}
	return ids
}

type advertisement struct {
	keys    []string
	expires time.Time
}

// Keep one sorted snapshot per authenticated provider. Expiration handles
// missed withdrawals and provider restarts.
type providerTable struct {
	mu      sync.Mutex
	records map[string]advertisement
}

func (t *providerTable) replace(id string, keys []string) (previous int, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.records == nil {
		t.records = map[string]advertisement{}
	}

	now := time.Now()
	previous = len(t.records[id].keys)
	count := len(keys)
	for node, ad := range t.records {
		if !now.Before(ad.expires) {
			delete(t.records, node)
		} else if node != id {
			count += len(ad.keys)
		}
	}

	if len(keys) > maxDescriptors || count > maxRecords {
		return previous, false
	}

	if len(keys) == 0 {
		delete(t.records, id)
	} else {
		keys = slices.Clone(keys)
		slices.Sort(keys)
		t.records[id] = advertisement{keys, now.Add(providerTTL)}
	}

	return previous, true
}

func (t *providerTable) lookup(key string, m membership) []string {
	t.mu.Lock()
	defer t.mu.Unlock()

	var ids []string
	now := time.Now()
	for id, ad := range t.records {
		if _, ok := m.nodes[id]; !ok || !now.Before(ad.expires) {
			continue
		}
		if _, found := slices.BinarySearch(ad.keys, key); found {
			ids = append(ids, id)
			if len(ids) == maxProviders {
				break
			}
		}
	}

	return ids
}

func (peer *peerCache) directory(w http.ResponseWriter, r *http.Request) {
	m := peer.members(r.Context())
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	member := m.byIP[remote.Addr().Unmap()]
	// Recheck the TLS identity against the same snapshot used for ownership.
	if err != nil || member == nil || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 ||
		r.TLS.VerifiedChains[0][0].Subject.CommonName != "system:node:"+member.Metadata().ID() {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	cfg := peer.config(r.Context())
	allowed := func(key string) bool {
		repo, dig, _ := strings.Cut(key, "@")
		host, path, _ := strings.Cut(repo, "/")
		return cfg != nil && validDigest(dig) && criconfig.PeerRepositoryAllowed(cfg.PeerRepositories(), host, path) && slices.Contains(m.owners(key), m.self)
	}
	if r.Method == http.MethodPut {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		var keys []string
		if err != nil || json.Unmarshal(body, &keys) != nil || len(keys) > maxDescriptors {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		keys = slices.DeleteFunc(keys, func(key string) bool { return !allowed(key) })
		id := member.TypedSpec().NodeID
		previous, ok := peer.providers.replace(id, keys)
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if previous != len(keys) {
			peer.logger.Info("updated peer provider records", zap.String("node", id), zap.Int("keys", len(keys)))
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	key := r.URL.Query().Get("key")
	if !allowed(key) {
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(peer.providers.lookup(key, m))
}

// Directory traffic uses the same fixed port, rotating credentials and
// membership addresses as content requests. Neither path follows redirects.
func directoryRequest(ctx context.Context, tr *http.Transport, ips []netip.Addr, key string, keys []string) ([]string, bool) {
	method := http.MethodGet
	target := url.URL{Scheme: "https", Path: "/providers"}
	var body []byte
	if key == "" {
		method = http.MethodPut
		body, _ = json.Marshal(keys)
	} else {
		target.RawQuery = url.Values{"key": {key}}.Encode()
	}
	for _, ip := range ips {
		if ctx.Err() != nil {
			break
		}
		attempt, cancel := context.WithTimeout(ctx, time.Second/time.Duration(len(ips)))
		target.Host = net.JoinHostPort(ip.String(), peerPort)
		req, err := http.NewRequestWithContext(attempt, method, target.String(), bytes.NewReader(body))
		if err != nil {
			cancel()
			return nil, false
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			cancel()
			continue
		}
		defer cancel()
		defer resp.Body.Close() //nolint:errcheck
		if method == http.MethodPut {
			return nil, resp.StatusCode == http.StatusNoContent
		}
		var ids []string
		if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ids) == nil && len(ids) <= maxProviders {
			return ids, true
		}
		break
	}
	return nil, false
}

func (peer *peerCache) announce(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	previous := map[string]bool{}
	for {
		attempt, cancel := context.WithTimeout(ctx, refreshInterval)
		peer.reconcile(attempt, previous)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (peer *peerCache) reconcile(ctx context.Context, previous map[string]bool) {
	cfg := peer.config(ctx)
	m := peer.members(ctx)
	if cfg == nil || m.self == "" {
		return
	}
	keys, err := peer.inventory(ctx, cfg.PeerRepositories())
	if err != nil {
		return
	}
	// Seed previous owners so a lost last key sends an empty snapshot.
	shards := map[string][]string{}
	for id := range previous {
		shards[id] = nil
	}
	clear(previous)

	for _, key := range keys {
		for _, owner := range m.owners(key) {
			shards[owner] = append(shards[owner], key)
		}
	}
	peer.providers.replace(m.self, shards[m.self])
	delete(shards, m.self)
	tr := peer.transport(ctx)
	if tr == nil {
		return
	}
	var group errgroup.Group
	group.SetLimit(8)
	for id, shard := range shards {
		if ctx.Err() != nil {
			break
		}
		if len(shard) > 0 {
			previous[id] = true
		}
		group.Go(func() error {
			if _, ok := directoryRequest(ctx, tr, m.nodes[id], "", shard); !ok {
				peer.logger.Debug("provider announcement failed", zap.String("owner", id))
			}
			return nil
		})
	}
	_ = group.Wait()
}

// Yield one source per advertised node, keeping alternate addresses together.
func (peer *peerCache) sources(ctx context.Context, tr *http.Transport, p params, r *http.Request) iter.Seq[peerSource] {
	m := peer.members(ctx)
	key := p.String()
	owners := m.owners(key)
	if i := slices.Index(owners, m.self); i > 0 {
		owners[0], owners[i] = owners[i], owners[0]
	}

	// Replay owner replies for sequential fallback after selecting contributors.
	// Query each owner only when needed, within the original discovery budget.
	replies := map[string][]string{}
	return func(yield func(peerSource) bool) {
		tried := map[string]bool{m.self: true}
		target := url.URL{Scheme: "https", Path: r.URL.Path, RawQuery: url.Values{"ns": {p.registry}}.Encode()}
		for _, owner := range owners {
			ids, found := replies[owner]
			if !found {
				if ctx.Err() != nil {
					return
				}
				if owner == m.self {
					ids = peer.providers.lookup(key, m)
				} else {
					ids, _ = directoryRequest(ctx, tr, m.nodes[owner], key, nil)
				}
				replies[owner] = ids
			}
			for _, id := range ids {
				if tried[id] {
					continue
				}
				tried[id] = true

				var source peerSource
				ips := m.nodes[id]
				for _, ip := range ips[:min(len(ips), 4)] {
					target.Host = net.JoinHostPort(ip.String(), peerPort)
					source = append(source, target.String())
				}
				if len(source) > 0 && !yield(source) {
					return
				}
			}
		}
	}
}

type peerSource []string
