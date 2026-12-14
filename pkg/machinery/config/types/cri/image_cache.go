// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package cri

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/siderolabs/go-pointer"

	"github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/internal/registry"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/siderolabs/talos/pkg/machinery/config/validation"
)

//docgen:jsonschema

// ImageCacheConfig defines the ImageCacheConfig configuration name.
const ImageCacheConfig = "ImageCacheConfig"

func init() {
	registry.Register(ImageCacheConfig, func(version string) config.Document {
		switch version {
		case "v1alpha1": //nolint:goconst
			return &ImageCacheConfigV1Alpha1{}
		default:
			return nil
		}
	})
}

// Check interfaces.
var (
	_ config.Validator                    = &ImageCacheConfigV1Alpha1{}
	_ config.ImageCacheConfig             = &ImageCacheConfigV1Alpha1{}
	_ container.V1Alpha1ConflictValidator = &ImageCacheConfigV1Alpha1{}
)

// ImageCacheConfigV1Alpha1 configures Image Cache feature.
//
//	examples:
//	  - value: exampleImageCacheConfigVAlpha1()
//	  - value: examplePeerImageCacheConfig()
//	alias: ImageCacheConfig
//	schemaRoot: true
//	schemaMeta: v1alpha1/ImageCacheConfig
type ImageCacheConfigV1Alpha1 struct {
	meta.Meta `yaml:",inline"`

	//   description: |
	//     Local (to the machine) image cache configuration.
	LocalConfig LocalImageCacheConfig `yaml:"local"`
	//   description: |
	//     Repositories to fetch from and serve to cluster peers by SHA-256 digest.
	//     Configure all cluster members that may own provider records. Each checks its own list. An empty list disables sharing independently of the static cache.
	//     Tags still resolve through the static cache or configured registries.
	//     Nodes periodically advertise retained content to up to two members selected by repository and digest.
	//     After a static miss, the cache queries these owners and contacts only advertised providers.
	//     Lookup and initial response headers share three seconds. A miss follows the configured mirror and fallback policy.
	//     Streaming reads time out after 30 seconds without data.
	//     For blobs of 8 to 512 MiB, the cache can fetch 4 MiB ranges from up to four providers in parallel.
	//     It retries unavailable ranges and verifies the assembled SHA-256 digest before delivery.
	//     Each node stages up to two blobs under /var and serves up to four concurrent content requests.
	//
	//     Use fully qualified repository names without tags or digests. The host and port must match exactly.
	//     Append `/*` to a registry or namespace to include all descendants. For example, `ghcr.io/example/*` matches
	//     `ghcr.io/example/team/app` and excludes `ghcr.io/example2/app`. Quote wildcards in YAML.
	//     **Warning** Authenticated cluster nodes can read cached private images in every allowed repository
	//     without credentials for the original registry. A standalone `"*"` shares all repositories.
	//
	//     Enable cluster member discovery and allow TCP 3173 between discovered addresses.
	//     Mutual TLS requires a Talos API server certificate valid for the destination IP and a bootstrapped,
	//     rotating kubelet client certificate. The client node name and source IP must match a discovered member.
	//
	//     By default CRI discards compressed layers after unpack. For offline pulls, set `discard_unpacked_layers = false`
	//     under `[plugins."io.containerd.cri.v1.images"]` in the TOML content of a CRICustomizationConfig on source nodes.
	//     Wait for CRI to restart and become healthy before pulling images to populate the cache.
	//     Retention uses additional disk space for compressed layers across all CRI images, including those outside the allowlist.
	//     Shared layers are stored once.
	PeerRepositoryList []string `yaml:"peerRepositories,omitempty" merge:"replace"`
}

// LocalImageCacheConfig configures local image cache.
type LocalImageCacheConfig struct {
	//   description: |
	//     Is the local image cache enabled.
	ConfigEnabled *bool `yaml:"enabled,omitempty"`
}

// NewImageCacheConfigV1Alpha1 creates a new ImageCacheConfig config document.
func NewImageCacheConfigV1Alpha1() *ImageCacheConfigV1Alpha1 {
	return &ImageCacheConfigV1Alpha1{
		MetaKind:       ImageCacheConfig,
		MetaAPIVersion: "v1alpha1",
	}
}

func exampleImageCacheConfigVAlpha1() *ImageCacheConfigV1Alpha1 {
	cfg := NewImageCacheConfigV1Alpha1()
	cfg.LocalConfig.ConfigEnabled = new(true)

	return cfg
}

func examplePeerImageCacheConfig() *ImageCacheConfigV1Alpha1 {
	cfg := NewImageCacheConfigV1Alpha1()
	cfg.LocalConfig.ConfigEnabled = new(false)
	cfg.PeerRepositoryList = []string{"docker.io/library/busybox", "ghcr.io/example/*", "registry.example.com:5000/*"}

	return cfg
}

// Clone implements config.Document interface.
func (s *ImageCacheConfigV1Alpha1) Clone() config.Document {
	return s.DeepCopy()
}

// LocalEnabled implements config.ImageCacheConfig interface.
func (s *ImageCacheConfigV1Alpha1) LocalEnabled() bool {
	return pointer.SafeDeref(s.LocalConfig.ConfigEnabled)
}

// V1Alpha1ConflictValidate implements container.V1Alpha1ConflictValidator interface.
func (s *ImageCacheConfigV1Alpha1) V1Alpha1ConflictValidate(v1alpha1Cfg *v1alpha1.Config) error {
	if v1alpha1Cfg.ImageCacheConfig() != nil {
		return errors.New("image cache config is already set in v1alpha1 config")
	}

	return nil
}

// PeerRepositories implements config.ImageCacheConfig.
func (s *ImageCacheConfigV1Alpha1) PeerRepositories() []string {
	return s.PeerRepositoryList
}

// PeerRepositoryAllowed checks a concrete request against the peer allowlist.
func PeerRepositoryAllowed(patterns []string, host, path string) bool {
	if len(patterns) == 0 || !validPeerRepository(host, path) {
		return false
	}

	repo := host + "/" + path
	for _, pattern := range patterns {
		if pattern == "*" || pattern == repo {
			return true
		}
		if prefix, ok := strings.CutSuffix(pattern, "/*"); ok && strings.HasPrefix(repo, prefix+"/") {
			return true
		}
	}

	return false
}

// ggcr checks the path character set, but allows empty and dot segments.
var peerPathSegment = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
var peerHostLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

func validPeerRepository(host, path string) bool {
	repo, err := name.NewRepository(host+"/"+path, name.StrictValidation)
	if err != nil || repo.RepositoryStr() != path || host == name.DefaultRegistry || len(host)+1+len(path) > 255 || host != strings.ToLower(host) {
		return false
	}

	for segment := range strings.SplitSeq(path, "/") {
		if !peerPathSegment.MatchString(segment) {
			return false
		}
	}

	if colon := strings.LastIndexByte(host, ':'); colon > strings.LastIndexByte(host, ']') {
		port, err := strconv.ParseUint(host[colon+1:], 10, 16)
		if err != nil || port == 0 {
			return false
		}
		host = host[:colon]
	}
	if strings.HasPrefix(host, "[") {
		_, err := netip.ParseAddr(strings.TrimSuffix(host[1:], "]"))
		return err == nil
	}

	for label := range strings.SplitSeq(host, ".") {
		if !peerHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validPeerPattern(pattern string) bool {
	if pattern == "*" {
		return true
	}

	host, path, _ := strings.Cut(pattern, "/")
	// Validate a possible descendant, including Docker Hub's required namespace.
	if path == "*" {
		path = "library/a"
	} else if prefix, ok := strings.CutSuffix(path, "/*"); ok {
		path = prefix + "/a"
	}

	return validPeerRepository(host, path)
}

// Validate implements config.Validator.
func (s *ImageCacheConfigV1Alpha1) Validate(validation.RuntimeMode, ...validation.Option) ([]string, error) {
	for i, pattern := range s.PeerRepositoryList {
		if !validPeerPattern(pattern) {
			return nil, fmt.Errorf("peerRepositories[%d] must be a fully qualified repository without a tag or digest, a registry or namespace followed by /*, or *: %q", i, pattern)
		}
	}

	return nil, nil
}
