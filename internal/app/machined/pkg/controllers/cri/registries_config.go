// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package cri

import (
	"context"
	"fmt"
	"strings"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/gen/optional"
	"github.com/siderolabs/gen/xslices"
	"go.uber.org/zap"

	config2 "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/cri"
)

// RegistriesConfigController watches v1alpha1.Config, updates registry.RegistriesConfig.
type RegistriesConfigController struct{}

// Name implements controller.Controller interface.
func (ctrl *RegistriesConfigController) Name() string {
	return "cri.RegistriesConfigController"
}

// Inputs implements controller.Controller interface.
func (ctrl *RegistriesConfigController) Inputs() []controller.Input {
	return []controller.Input{
		{
			Namespace: config.NamespaceName,
			Type:      config.MachineConfigType,
			ID:        optional.Some(config.ActiveID),
			Kind:      controller.InputWeak,
		},
		{
			Namespace: cri.NamespaceName,
			Type:      cri.ImageCacheConfigType,
			Kind:      controller.InputWeak,
		},
	}
}

// Outputs implements controller.Controller interface.
func (ctrl *RegistriesConfigController) Outputs() []controller.Output {
	return []controller.Output{
		{
			Type: cri.RegistriesConfigType,
			Kind: controller.OutputExclusive,
		},
	}
}

// Run implements controller.Controller interface.
//
//nolint:gocyclo
func (ctrl *RegistriesConfigController) Run(ctx context.Context, r controller.Runtime, logger *zap.Logger) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.EventCh():
		}

		r.StartTrackingOutputs()

		cfg, err := safe.ReaderGetByID[*config.MachineConfig](ctx, r, config.ActiveID)
		if err != nil && !state.IsNotFoundError(err) {
			return fmt.Errorf("failed to get machine config: %w", err)
		}

		imageCacheConfig, err := safe.ReaderGetByID[*cri.ImageCacheConfig](ctx, r, cri.ImageCacheConfigID)
		if err != nil && !state.IsNotFoundError(err) {
			return fmt.Errorf("failed to get image cache config: %w", err)
		}

		if err := safe.WriterModify(ctx, r, cri.NewRegistriesConfig(), func(res *cri.RegistriesConfig) error {
			spec := res.TypedSpec()

			spec.RegistryAuths = clearInit(spec.RegistryAuths)
			spec.RegistryMirrors = clearInit(spec.RegistryMirrors)
			spec.RegistryTLSs = clearInit(spec.RegistryTLSs)

			if cfg != nil {
				for k, v := range cfg.Config().RegistryMirrorConfigs() {
					spec.RegistryMirrors[k] = &cri.RegistryMirrorConfig{
						MirrorEndpoints: xslices.Map(
							v.Endpoints(),
							func(endpoint config2.RegistryEndpointConfig) cri.RegistryEndpointConfig {
								return cri.RegistryEndpointConfig{
									EndpointEndpoint:     endpoint.Endpoint(),
									EndpointOverridePath: endpoint.OverridePath(),
								}
							},
						),
						MirrorSkipFallback: v.SkipFallback(),
					}
				}

				for k, v := range cfg.Config().RegistryAuthConfigs() {
					spec.RegistryAuths[k] = &cri.RegistryAuthConfig{
						RegistryUsername:      v.Username(),
						RegistryPassword:      v.Password(),
						RegistryAuth:          v.Auth(),
						RegistryIdentityToken: v.IdentityToken(),
					}
				}

				for k, v := range cfg.Config().RegistryTLSConfigs() {
					spec.RegistryTLSs[k] = &cri.RegistryTLSConfig{
						TLSCA:                 v.CA(),
						TLSInsecureSkipVerify: v.InsecureSkipVerify(),
						TLSClientIdentity:     v.ClientIdentity(),
					}
				}
			}

			static := imageCacheConfig != nil && imageCacheConfig.TypedSpec().Status == cri.ImageCacheStatusReady
			var patterns []string
			if cfg != nil && cfg.Config().ImageCacheConfig() != nil {
				patterns = cfg.Config().ImageCacheConfig().PeerRepositories()
			}
			configureRegistryD(spec, patterns, static)

			return nil
		}); err != nil {
			return fmt.Errorf("failed to write registries config: %w", err)
		}

		if err := safe.CleanupOutputs[*cri.RegistriesConfig](ctx, r); err != nil {
			return fmt.Errorf("failed to clean up outputs: %w", err)
		}
	}
}

func clearInit[M ~map[K]V, K comparable, V any](m M) M {
	if m == nil {
		return make(M)
	}

	clear(m)

	return m
}

func configureRegistryD(spec *cri.RegistriesConfigSpec, patterns []string, static bool) {
	peers := map[string]bool{}
	for _, pattern := range patterns {
		host, _, _ := strings.Cut(pattern, "/")
		peers[host] = true
	}

	mirrors := spec.RegistryMirrors
	if static || peers["*"] {
		if mirrors["*"] == nil {
			mirrors["*"] = &cri.RegistryMirrorConfig{}
		}
	}

	// Registry-specific hosts.toml files shadow _default, including TLS-only entries.
	if peers["*"] {
		for host := range spec.RegistryTLSs {
			peers[host] = true
		}
		for host := range spec.RegistryAuths {
			peers[host] = true
		}
	}
	for host := range peers {
		if mirrors[host] == nil {
			mirror := &cri.RegistryMirrorConfig{}
			if wildcard := mirrors["*"]; wildcard != nil {
				*mirror = *wildcard
			}
			mirrors[host] = mirror
		}
	}

	for host, mirror := range mirrors {
		switch {
		case peers["*"] || peers[host]:
			mode := cri.PeerCacheOnly
			if static {
				mode = cri.PeerCacheWithStatic
			}
			prependRegistryD(mirror, mode)
		case static:
			prependRegistryD(mirror, cri.PeerCacheDisabled)
		}
	}
}

func prependRegistryD(mirror *cri.RegistryMirrorConfig, mode cri.PeerCache) {
	const endpoint = "http://" + constants.RegistrydListenAddress
	// Preserve the position and capabilities of an explicitly configured
	// registryd. Repeating a host table also makes hosts.toml invalid.
	for _, existing := range mirror.MirrorEndpoints {
		if existing.EndpointEndpoint == endpoint {
			return
		}
	}

	mirror.MirrorEndpoints = append([]cri.RegistryEndpointConfig{{EndpointEndpoint: endpoint, PeerCache: mode}}, mirror.MirrorEndpoints...)
}
