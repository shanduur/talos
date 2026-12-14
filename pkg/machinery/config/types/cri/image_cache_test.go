// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package cri_test

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/merge"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
)

//go:embed testdata/imagecacheconfig.yaml
var expectedImageCacheConfigDocument []byte

func TestImageCacheConfigMarshalStability(t *testing.T) {
	t.Parallel()

	cfg := cri.NewImageCacheConfigV1Alpha1()
	cfg.LocalConfig.ConfigEnabled = new(true)

	marshaled, err := encoder.NewEncoder(cfg, encoder.WithComments(encoder.CommentsDisabled)).Encode()
	require.NoError(t, err)

	t.Log(string(marshaled))

	assert.Equal(t, expectedImageCacheConfigDocument, marshaled)
}

func TestImageCacheConfigUnmarshal(t *testing.T) {
	t.Parallel()

	provider, err := configloader.NewFromBytes(expectedImageCacheConfigDocument)
	require.NoError(t, err)

	docs := provider.Documents()
	require.Len(t, docs, 1)

	assert.Equal(t, &cri.ImageCacheConfigV1Alpha1{
		MetaAPIVersion: "v1alpha1",
		MetaKind:       cri.ImageCacheConfig,
		LocalConfig: cri.LocalImageCacheConfig{
			ConfigEnabled: new(true),
		},
	}, docs[0])
}

func TestImageCacheConfigV1Alpha1Conflict(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		v1alpha1Cfg *v1alpha1.Config
		cfg         func() *cri.ImageCacheConfigV1Alpha1

		expectedError string
	}{
		{
			name:        "empty",
			v1alpha1Cfg: &v1alpha1.Config{},
			cfg:         cri.NewImageCacheConfigV1Alpha1,
		},
		{
			name: "v1alpha1 image cache enabled",
			v1alpha1Cfg: &v1alpha1.Config{
				MachineConfig: &v1alpha1.MachineConfig{
					MachineFeatures: &v1alpha1.FeaturesConfig{
						ImageCacheSupport: &v1alpha1.ImageCacheConfig{ //nolint:staticcheck // test deprecated compatibility
							CacheLocalEnabled: new(true),
						},
					},
				},
			},
			cfg: cri.NewImageCacheConfigV1Alpha1,

			expectedError: "image cache config is already set in v1alpha1 config",
		},
		{
			name: "v1alpha1 image cache disabled",
			v1alpha1Cfg: &v1alpha1.Config{
				MachineConfig: &v1alpha1.MachineConfig{
					MachineFeatures: &v1alpha1.FeaturesConfig{
						ImageCacheSupport: &v1alpha1.ImageCacheConfig{ //nolint:staticcheck // test deprecated compatibility
							CacheLocalEnabled: new(false),
						},
					},
				},
			},
			cfg: cri.NewImageCacheConfigV1Alpha1,

			expectedError: "image cache config is already set in v1alpha1 config",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := test.cfg().V1Alpha1ConflictValidate(test.v1alpha1Cfg)
			if test.expectedError != "" {
				assert.EqualError(t, err, test.expectedError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPeerRepositories(t *testing.T) {
	cfg := cri.NewImageCacheConfigV1Alpha1()
	require.Empty(t, cfg.PeerRepositories())
	cfg.PeerRepositoryList = []string{"registry.test:5000/team/demo", "docker.io/library/busybox", "docker.io/*", "docker.io/library/*", "ghcr.io/org/team/*", "registry.test:5000/*", "*"}
	_, err := cfg.Validate(validationMode{})
	require.NoError(t, err)
	copy := cfg.DeepCopy()
	for _, invalid := range []string{
		"", "alpine", "org/name", "org/*", "*/repo", "*.test/team", "*.example.com/team/*", "**", "registry.test", "registry.test/",
		"registry.test/team*", "registry.test/team/**", "registry.test/*/app", "registry.test/team/?", "registry.test/[abc]",
		"registry.test/team//app", "registry.test/../*", "registry.test/team/*/", "registry.test//*", "registry.test/Team/*",
		"https://registry.test/team/demo", "registry.test/team/demo:v1", "registry.test/team/demo@sha256:abcd",
		"registry.test/team:v1/*", "registry.test:bad/*", "registry.test:65536/*", "registry..test/*", "REGISTRY.test/*",
		"index.docker.io/library/app", "docker.io/busybox", "registry.test/" + strings.Repeat("x", 256),
	} {
		copy.PeerRepositoryList[0] = invalid
		_, err = copy.Validate(validationMode{})
		require.Error(t, err, invalid)
	}
	require.Equal(t, "registry.test:5000/team/demo", cfg.PeerRepositories()[0])
}

func TestPeerRepositoryRemoval(t *testing.T) {
	cfg := cri.NewImageCacheConfigV1Alpha1()
	cfg.PeerRepositoryList = []string{"registry.test/team/old"}
	patch := cri.NewImageCacheConfigV1Alpha1()
	patch.PeerRepositoryList = []string{"registry.test/team/new"}
	require.NoError(t, merge.Merge(cfg, patch))
	require.Equal(t, patch.PeerRepositoryList, cfg.PeerRepositories())
	patch.PeerRepositoryList = []string{}
	require.NoError(t, merge.Merge(cfg, patch))
	require.Empty(t, cfg.PeerRepositories())
}

func TestPeerRepositoryAllowed(t *testing.T) {
	for _, tc := range []struct {
		pattern, repo string
		want          bool
	}{
		{"ghcr.io/org/app", "ghcr.io/org/app", true},
		{"ghcr.io/org/app", "ghcr.io/org/app/child", false},
		{"ghcr.io/org/*", "ghcr.io/org/app", true},
		{"ghcr.io/org/*", "ghcr.io/org/team/sub/app", true},
		{"ghcr.io/org/*", "ghcr.io/org", false},
		{"ghcr.io/org/*", "ghcr.io/org2/app", false},
		{"ghcr.io/org/*", "other.io/org/app", false},
		{"registry.test:5000/*", "registry.test:5000/app", true},
		{"registry.test:5000/*", "registry.test:5000/team/app", true},
		{"registry.test:5000/*", "registry.test/app", false},
		{"registry.test:5000/*", "registry.test:5001/app", false},
		{"registry.test/*", "registry.test.evil/app", false},
		{"registry.test/*", "registry.test:5000/app", false},
		{"*", "docker.io/library/busybox", true},
		{"*", "localhost:5000/a", true},
		{"*", "[::1]:5000/app", true},
		{"*", "org/app", false},
		{"*", "registry.test/app:tag", false},
		{"*", "registry.test/app@sha256:" + strings.Repeat("a", 64), false},
		{"*", "registry.test/team/*", false},
		{"*", "registry.test/team//app", false},
		{"*", "registry.test/team/../app", false},
		{"*", "registry.test:0/app", false},
		{"*", "registry.test/APP", false},
	} {
		host, path, _ := strings.Cut(tc.repo, "/")
		assert.Equal(t, tc.want, cri.PeerRepositoryAllowed([]string{tc.pattern}, host, path), "%s matching %s", tc.pattern, tc.repo)
	}
	assert.False(t, cri.PeerRepositoryAllowed(nil, "registry.test", "app"))
	assert.False(t, cri.PeerRepositoryAllowed([]string{"*"}, "registry.test/team", "app"))
}
