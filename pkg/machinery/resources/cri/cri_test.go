// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package cri_test

import (
	"testing"

	"github.com/cosi-project/runtime/pkg/resource/meta"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"

	"github.com/siderolabs/talos/pkg/machinery/resources/cri"
)

func TestPeerCacheEndpointYAML(t *testing.T) {
	for _, tc := range []struct {
		mode cri.PeerCache
		text string
	}{
		{cri.PeerCacheDisabled, ""},
		{cri.PeerCacheOnly, "peerCache: peer\n"},
		{cri.PeerCacheWithStatic, "peerCache: static+peer\n"},
	} {
		endpoint := cri.RegistryEndpointConfig{PeerCache: tc.mode}
		data, err := yaml.Marshal(endpoint)
		require.NoError(t, err)
		assert.Equal(t, "endpoint: \"\"\noverridePath: false\n"+tc.text, string(data))

		var decoded cri.RegistryEndpointConfig
		require.NoError(t, yaml.Unmarshal(data, &decoded))
		assert.Equal(t, tc.mode, cri.PeerCacheMode(decoded))
	}

	var endpoint cri.RegistryEndpointConfig
	require.Error(t, yaml.Unmarshal([]byte("peerCache: invalid\n"), &endpoint))
}

func TestRegisterResource(t *testing.T) {
	ctx := t.Context()

	resources := state.WrapCore(inmem.NewState())
	resourceRegistry := registry.NewResourceRegistry(resources)

	for _, resource := range []meta.ResourceWithRD{
		&cri.BaseRuntimeSpecConfig{},
		&cri.CustomizationConfig{},
		&cri.ImageCacheConfig{},
		&cri.SeccompProfile{},
		&cri.RegistriesConfig{},
	} {
		assert.NoError(t, resourceRegistry.Register(ctx, resource))
	}
}

func TestBaseRuntimeSpecConfigSpecMarshalYAML(t *testing.T) {
	t.Parallel()

	marshaled, err := yaml.Marshal(cri.BaseRuntimeSpecConfigSpec{
		Object: map[string]any{
			"linux": map[string]any{
				"cgroupsPath": "/example",
			},
		},
	})
	require.NoError(t, err)

	assert.Equal(t, "linux:\n    cgroupsPath: /example\n", string(marshaled))
}
