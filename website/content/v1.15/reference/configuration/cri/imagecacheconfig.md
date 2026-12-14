---
description: ImageCacheConfig configures Image Cache feature.
title: ImageCacheConfig
---

<!-- markdownlint-disable -->









{{< highlight yaml >}}
apiVersion: v1alpha1
kind: ImageCacheConfig
# Local (to the machine) image cache configuration.
local:
    enabled: true # Is the local image cache enabled.
{{< /highlight >}}

{{< highlight yaml >}}
apiVersion: v1alpha1
kind: ImageCacheConfig
# Local (to the machine) image cache configuration.
local:
    enabled: false # Is the local image cache enabled.
# Repositories to fetch from and serve to cluster peers by SHA-256 digest.
peerRepositories:
    - docker.io/library/busybox
    - ghcr.io/example/*
    - registry.example.com:5000/*
{{< /highlight >}}


| Field | Type | Description | Value(s) |
|-------|------|-------------|----------|
|`local` |<a href="#ImageCacheConfig.local">LocalImageCacheConfig</a> |Local (to the machine) image cache configuration.  | |
|`peerRepositories` |[]string |Repositories to fetch from and serve to cluster peers by SHA-256 digest.<br>Configure all cluster members that may own provider records. Each checks its own list. An empty list disables sharing independently of the static cache.<br>Tags still resolve through the static cache or configured registries.<br>Nodes periodically advertise retained content to up to two members selected by repository and digest.<br>After a static miss, the cache queries these owners and contacts only advertised providers.<br>Lookup and initial response headers share three seconds. A miss follows the configured mirror and fallback policy.<br>Streaming reads time out after 30 seconds without data.<br>For blobs of 8 to 512 MiB, the cache can fetch 4 MiB ranges from up to four providers in parallel.<br>It retries unavailable ranges and verifies the assembled SHA-256 digest before delivery.<br>Each node stages up to two blobs under /var and serves up to four concurrent content requests.<br><br>Use fully qualified repository names without tags or digests. The host and port must match exactly.<br>Append `/*` to a registry or namespace to include all descendants. For example, `ghcr.io/example/*` matches<br>`ghcr.io/example/team/app` and excludes `ghcr.io/example2/app`. Quote wildcards in YAML.<br>**Warning** Authenticated cluster nodes can read cached private images in every allowed repository<br>without credentials for the original registry. A standalone `"*"` shares all repositories.<br><br>Enable cluster member discovery and allow TCP 3173 between discovered addresses.<br>Mutual TLS requires a Talos API server certificate valid for the destination IP and a bootstrapped,<br>rotating kubelet client certificate. The client node name and source IP must match a discovered member.<br><br>By default CRI discards compressed layers after unpack. For offline pulls, set `discard_unpacked_layers = false`<br>under `[plugins."io.containerd.cri.v1.images"]` in the TOML content of a CRICustomizationConfig on source nodes.<br>Wait for CRI to restart and become healthy before pulling images to populate the cache.<br>Retention uses additional disk space for compressed layers across all CRI images, including those outside the allowlist.<br>Shared layers are stored once.  | |




## local {#ImageCacheConfig.local}

LocalImageCacheConfig configures local image cache.




| Field | Type | Description | Value(s) |
|-------|------|-------------|----------|
|`enabled` |bool |Is the local image cache enabled.  | |








