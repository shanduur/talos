// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

//go:build integration_api && integration_k8s

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/google/uuid"
	"github.com/opencontainers/go-digest"
	"github.com/pelletier/go-toml/v2"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/siderolabs/talos/internal/integration/base"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	cricfg "github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/cluster"
	"github.com/siderolabs/talos/pkg/machinery/resources/cri"
	"github.com/siderolabs/talos/pkg/machinery/resources/v1alpha1"
)

// PeerImageCacheSuite exercises kubelet pulls through registryd on a disposable cluster.
type PeerImageCacheSuite struct{ base.K8sSuite }

type peerNode struct {
	ip, name, arch string
	original       []byte
}

func init() {
	allSuites = append(allSuites, new(PeerImageCacheSuite))
}

// SuiteName implements base.NamedSuite.
func (*PeerImageCacheSuite) SuiteName() string { return "api.PeerImageCacheSuite" }

// SetupSuite gates the disruptive test before opening either client.
func (suite *PeerImageCacheSuite) SetupSuite() {
	if !suite.PeerImageCache {
		suite.T().Skip("requires -talos.peer-image-cache (restarts CRI on both nodes)")
	}

	suite.Require().NotNil(suite.Cluster, "requires -talos.provisioner=qemu")
	suite.Require().Equal(base.ProvisionerQEMU, suite.Cluster.Provisioner())
	suite.K8sSuite.SetupSuite()
}

// TestOfflinePull verifies every OCI object crosses the peer link after unpack.
func (suite *PeerImageCacheSuite) TestOfflinePull() {
	ctx, cancel := context.WithTimeout(suite.T().Context(), 10*time.Minute)
	defer cancel()

	ips := suite.DiscoverNodeInternalIPs(ctx)
	suite.Require().Len(ips, 2)
	var nodes [2]peerNode
	for i, ip := range ips {
		node, err := suite.GetK8sNodeByInternalIP(ctx, ip)
		suite.Require().NoError(err)
		nodes[i] = peerNode{ip: ip, name: node.Name, arch: node.Status.NodeInfo.Architecture}
		nodes[i].original = suite.originalPeerConfig(client.WithNode(ctx, ip), ip)
	}
	warm, cold := nodes[0], nodes[1]
	suite.Require().NotEqual(warm.name, cold.name)
	suite.Require().NotEmpty(warm.arch)
	suite.Require().Equal(warm.arch, cold.arch)
	gateways := suite.Cluster.Info().Network.GatewayAddrs
	suite.Require().NotEmpty(gateways)

	id := uuid.NewString()
	registry := "peer-" + id + ".test"
	repo := registry + "/team/demo"
	origin := newPeerOrigin(suite.T(), warm.arch, id)
	endpoint := origin.start(suite.T(), gateways[0])
	ref := repo + "@" + origin.manifest.String()

	suite.configurePeer(ctx, warm, cold, repo, endpoint)
	suite.configurePeer(ctx, cold, warm, repo, endpoint)

	source, consumer := client.WithNode(ctx, warm.ip), client.WithNode(ctx, cold.ip)
	suite.runPeerPod(ctx, warm, ref, origin, id)

	// Give containerd time to collect unreferenced compressed layers after unpack.
	time.Sleep(10 * time.Second)
	suite.Require().Equal(new(netip.MustParseAddr(warm.ip).Unmap()), origin.layerClient.Load(), "expected layer GET from source")
	suite.checkPeerContent(source, origin, true)
	suite.checkPeerContent(consumer, origin, false)

	// In a two-node cluster both nodes own every key. Wait for the
	// consumer to index the manifest, config and retained layer.
	advertised := regexp.MustCompile(fmt.Sprintf(`updated peer provider records.*"keys":\s*%d\b`, len(origin.objects)))
	suite.Require().NoError(wait.PollUntilContextTimeout(consumer, time.Second, time.Minute, true, func(ctx context.Context) (bool, error) {
		return advertised.MatchString(suite.registryLogs(ctx)), nil
	}), "waiting for provider advertisements")

	origin.offline.Store(true)
	suite.runPeerPod(ctx, cold, ref, origin, id)
	suite.checkPeerContent(consumer, origin, true)
	served, received := suite.registryLogs(source), suite.registryLogs(consumer)
	for key := range origin.objects {
		suite.Require().True(peerTransfer(served, "served", key), "source did not serve %s", key)
		suite.Require().True(peerTransfer(received, "received", key), "consumer did not receive %s", key)
		suite.Require().NotRegexp("received peer content.*"+key.String(), served, "source forwarded %s", key)
	}
	suite.Require().Zero(origin.offlineRequests.Load(), "origin contacted during offline pull")
}

func (suite *PeerImageCacheSuite) originalPeerConfig(ctx context.Context, ip string) []byte {
	cfg, err := suite.ReadConfigFromNode(ctx)
	suite.Require().NoError(err)
	suite.Require().Nil(cfg.ImageCacheConfig(), "requires an unseeded cluster without image cache configuration")
	suite.Require().True(suite.discardLayers(ctx, true), "expected default CRI layer discard on %s", ip)
	original, err := cfg.Bytes()
	suite.Require().NoError(err)

	return original
}

func (suite *PeerImageCacheSuite) configurePeer(ctx context.Context, node, other peerNode, repo string, endpoint *url.URL) {
	ctx = client.WithNode(ctx, node.ip)
	before, err := suite.criPID(ctx)
	suite.Require().NoError(err)

	registry, _, _ := strings.Cut(repo, "/")
	cache := cricfg.NewImageCacheConfigV1Alpha1()
	cache.LocalConfig.ConfigEnabled = new(false)
	cache.PeerRepositoryList = []string{repo}
	mirror := cricfg.NewRegistryMirrorConfigV1Alpha1(registry)
	mirror.RegistrySkipFallback = new(true)
	mirror.RegistryEndpoints = []cricfg.RegistryEndpoint{{EndpointURL: meta.URL{URL: endpoint}}}
	retain := cricfg.NewCRICustomizationConfigV1Alpha1(strings.TrimSuffix(registry, ".test"))
	retain.CustomizationContent = `[plugins."io.containerd.cri.v1.images"]
  discard_unpacked_layers = false
`
	hostsPath := filepath.Join(constants.EtcCRIConfdPath, "hosts", registry, "hosts.toml")
	var active int32
	suite.RestoreMachineConfigOnCleanup(node.ip, node.original, func(cleanup context.Context) {
		err := wait.PollUntilContextCancel(cleanup, time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := suite.peerFile(ctx, hostsPath)
			return client.StatusCode(err) == codes.NotFound && suite.discardLayers(ctx, true) && suite.criReady(ctx, active) != 0, nil
		})
		suite.Assert().NoError(err, "waiting for CRI restoration on %s", node.ip)
	})
	suite.PatchMachineConfigWithModeSetter(ctx, func(req *machine.ApplyConfigurationRequest) {
		req.Mode = machine.ApplyConfigurationRequest_NO_REBOOT
	}, cache, mirror, retain)

	addr := netip.MustParseAddr(other.ip)
	err = wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		member, err := safe.StateGetByID[*cluster.Member](ctx, suite.Client.State(), other.name)
		if err != nil || member.TypedSpec().NodeID == "" || !slices.Contains(member.TypedSpec().Addresses, addr) {
			return false, nil
		}
		state, err := safe.StateGetByID[*cri.ImageCacheConfig](ctx, suite.Client.State(), cri.ImageCacheConfigID)
		if err != nil || len(state.TypedSpec().Roots) != 0 || state.TypedSpec().Status != cri.ImageCacheStatusDisabled {
			return false, nil
		}
		data, err := suite.peerFile(ctx, hostsPath)
		var hosts struct {
			Server string
			Host   map[string]struct{ Capabilities []string }
		}
		if err != nil || toml.Unmarshal(data, &hosts) != nil || hosts.Server != endpoint.String() ||
			!slices.Contains(hosts.Host["http://"+constants.RegistrydListenAddress].Capabilities, "pull") {
			return false, nil
		}
		if !suite.serviceReady(ctx, "registryd") || !suite.discardLayers(ctx, false) {
			return false, nil
		}
		active = suite.criReady(ctx, before)
		return active != 0, nil
	})
	suite.Require().NoError(err, "waiting for discovery, registryd, mirror and CRI restart on %s", node.ip)
}

func (suite *PeerImageCacheSuite) peerFile(ctx context.Context, path string) ([]byte, error) {
	r, err := suite.Client.Read(ctx, path)
	if err != nil {
		return nil, err
	}
	defer r.Close() //nolint:errcheck

	return io.ReadAll(r)
}

func (suite *PeerImageCacheSuite) discardLayers(ctx context.Context, want bool) bool {
	data, err := suite.peerFile(ctx, filepath.Join("/etc", constants.CRIConfig))

	return err == nil && hasLayerDiscard(data, want)
}

func hasLayerDiscard(data []byte, want bool) bool {
	var cfg struct {
		Plugins map[string]struct {
			Discard *bool `toml:"discard_unpacked_layers"`
		}
	}
	if toml.Unmarshal(data, &cfg) != nil {
		return false
	}
	discard := cfg.Plugins["io.containerd.cri.v1.images"].Discard

	return discard != nil && *discard == want
}

func (suite *PeerImageCacheSuite) criPID(ctx context.Context) (int32, error) {
	resp, err := suite.Client.Processes(ctx)
	if err != nil {
		return 0, err
	}
	for _, msg := range resp.Messages {
		for _, p := range msg.Processes {
			if strings.Contains(" "+p.Args+" ", " --config "+constants.CRIContainerdConfig+" ") && p.Pid > 0 {
				return p.Pid, nil
			}
		}
	}
	return 0, errors.New("CRI containerd process missing")
}

func (suite *PeerImageCacheSuite) serviceReady(ctx context.Context, id string) bool {
	svc, err := safe.StateGetByID[*v1alpha1.Service](ctx, suite.Client.State(), id)
	return err == nil && svc.TypedSpec().Running && svc.TypedSpec().Healthy
}

func (suite *PeerImageCacheSuite) criReady(ctx context.Context, previous int32) int32 {
	pid, err := suite.criPID(ctx)
	if err != nil || pid == previous || !suite.serviceReady(ctx, "cri") {
		return 0
	}
	if _, err = suite.peerImages(ctx, ""); err != nil {
		return 0
	}
	return pid
}

func peerCRI() *common.ContainerdInstance {
	return &common.ContainerdInstance{Driver: common.ContainerDriver_CRI, Namespace: common.ContainerdNamespace_NS_CRI}
}

// Include CRI's config-digest alias in addition to the repository reference.
func (suite *PeerImageCacheSuite) peerImages(ctx context.Context, key digest.Digest) ([]string, error) {
	stream, err := suite.Client.ImageService().List(ctx, &machine.ImageServiceListRequest{Containerd: peerCRI()})
	if err != nil {
		return nil, err
	}
	var names []string
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		if msg.Digest == key.String() {
			names = append(names, msg.Name)
		}
	}
}

func (suite *PeerImageCacheSuite) checkPeerContent(ctx context.Context, origin *peerOrigin, present bool) {
	names, err := suite.peerImages(ctx, origin.manifest)
	suite.Require().NoError(err)
	suite.Require().Equal(present, len(names) > 0, "CRI images for %s: %v", origin.manifest, names)
	for key := range origin.objects {
		data, err := suite.peerFile(ctx, filepath.Join(constants.CRIContainerdDataPath, "io.containerd.content.v1.content/blobs/sha256", key.Encoded()))
		if !present {
			suite.Require().Equal(codes.NotFound, client.StatusCode(err), "expected cold blob %s, got %v", key, err)
			continue
		}
		suite.Require().NoError(err)
		suite.Require().Equal(key, digest.FromBytes(data))
	}
}

func (suite *PeerImageCacheSuite) runPeerPod(ctx context.Context, node peerNode, ref string, origin *peerOrigin, id string) {
	pods := suite.Clientset.CoreV1().Pods(corev1.NamespaceDefault)
	pod, err := pods.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "peer-cache-"},
		Spec: corev1.PodSpec{
			NodeName:                     node.name,
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: new(false),
			Containers:                   []corev1.Container{{Name: "demo", Image: ref, ImagePullPolicy: corev1.PullAlways}},
		},
	}, metav1.CreateOptions{})
	suite.Require().NoError(err)
	suite.T().Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		err := pods.Delete(cleanup, pod.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})
		if !apierrors.IsNotFound(err) {
			suite.Assert().NoError(err)
		}
		local := client.WithNode(cleanup, node.ip)
		names, err := suite.peerImages(local, origin.manifest)
		suite.Assert().NoError(err)
		for _, name := range names {
			if name != ref && name != origin.config.String() {
				continue
			}
			_, err = suite.Client.ImageService().Remove(local, &machine.ImageServiceRemoveRequest{Containerd: peerCRI(), ImageRef: name})
			if client.StatusCode(err) != codes.NotFound {
				suite.Assert().NoError(err)
			}
		}
	})
	suite.Require().Len(pod.Spec.Containers, 1)
	suite.Require().Equal(ref, pod.Spec.Containers[0].Image)
	suite.Require().Equal(node.name, pod.Spec.NodeName)
	suite.Require().Equal(corev1.PullAlways, pod.Spec.Containers[0].ImagePullPolicy)

	var status corev1.PodStatus
	err = wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		status = current.Status
		if current.UID != pod.UID || status.Phase == corev1.PodFailed {
			return false, fmt.Errorf("pod %s replaced or failed", pod.Name)
		}
		return status.Phase == corev1.PodSucceeded, nil
	})
	suite.Require().NoError(err, "pod %s on %s: %+v", pod.Name, node.name, status)
	suite.Require().Len(status.ContainerStatuses, 1)
	result := status.ContainerStatuses[0].State.Terminated
	suite.Require().NotNil(result)
	suite.Require().Zero(result.ExitCode)
	suite.Require().Equal(id, result.Message)
}

func (suite *PeerImageCacheSuite) registryLogs(ctx context.Context) string {
	stream, err := suite.Client.Logs(ctx, constants.SystemContainerdNamespace, common.ContainerDriver_CONTAINERD, "registryd", false, -1)
	suite.Require().NoError(err)
	r, err := client.ReadStream(stream)
	suite.Require().NoError(err)
	defer r.Close() //nolint:errcheck
	data, err := io.ReadAll(r)
	suite.Require().NoError(err)
	return string(data)
}

var peerBytes = regexp.MustCompile(`"bytes":\s*[1-9][0-9]*`)

func peerTransfer(logs, action string, key digest.Digest) bool {
	for line := range strings.SplitSeq(logs, "\n") {
		if strings.Contains(line, action+" peer content") && strings.Contains(line, key.String()) && peerBytes.MatchString(line) {
			return true
		}
	}
	return false
}
