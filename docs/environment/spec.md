---
slug: /environment/spec
---

# Environment Specification

`Environment` is the canonical Overlock API for what is installed inside a
Kubernetes cluster: Crossplane, its packages and supporting tools. It is a
Kubernetes custom resource, so the same specification can be stored in Git,
applied with `kubectl`, and reconciled by an operator.

How the cluster itself is created (engine, ports, mounts, local nodes) is
CLI-specific and is **not** part of this API. Those settings stay at the top
level of [overlock.yaml](cfg-file.md). Remote machines are joined with
[RemoteNode](../guide/remote-nodes.md) resources.

---

## Resource

`Environment` is a cluster-scoped resource in the `overlock.app/v1alpha1` API
group. One `Environment` describes the installation of one cluster.

```yaml
apiVersion: overlock.app/v1alpha1
kind: Environment
metadata:
  name: default
spec:
  deletionPolicy: Orphan
  crossplane:
    version: 2.5.0
    policy: Auto
    maxReconcileRate: 5
    args: []
  providers:
    - xpkg.upbound.io/crossplane-contrib/provider-helm:v0.19.0
  configurations: []
  functions: []
  tools:
    kyverno:
      enabled: true
    certManager:
      enabled: true
      policy: Auto
  adminServiceAccount:
    name: overlock-admin
```

## Fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `deletionPolicy` | `Orphan` \| `Delete` | `Orphan` | What happens to owned components when the Environment is deleted. See [Operator](operator.md#deletion) |
| `crossplane.version` | string | shipped with the operator (`2.5.0`) | Crossplane Helm chart version, at least `2.0.0` |
| `crossplane.registryCABundle` | `{name, key}` | — | ConfigMap key in the Crossplane namespace with CA certificates Crossplane trusts when pulling packages |
| `crossplane.policy` | `Auto` \| `Adopt` \| `External` | `Auto` | How an existing Crossplane installation is treated. See [Operator](operator.md#management-policies) |
| `crossplane.maxReconcileRate` | int | Crossplane default | Maximum reconciliations per second for Crossplane |
| `crossplane.args` | list of strings | — | Additional arguments for the Crossplane core container |
| `providers` | list of strings | — | Crossplane provider packages to install |
| `configurations` | list of strings | — | Crossplane configuration packages to install |
| `functions` | list of strings | — | Crossplane function packages to install |
| `tools.<tool>.enabled` | bool | `true` | Install the tool (`kyverno`, `certManager`). Disabling an owned tool removes it |
| `tools.<tool>.version` | string | shipped with the operator | Tool Helm chart version |
| `tools.<tool>.policy` | `Auto` \| `Adopt` \| `External` | `Auto` | How an existing installation of the tool is treated |
| `imageStore.enabled` | bool | `true` for `k3s-docker` environments created by the CLI | Serve packages to Crossplane from the nodes' containerd instead of a registry. Requires cert-manager. See [Operator](operator.md#image-store) |
| `imageStore.cache` | list of strings | - | Package image prefixes, e.g. `xpkg.crossplane.io/`, pulled through and cached in containerd. Pods of cached packages do not start on [remote nodes](operator.md#images-on-remote-nodes) |
| `imageStore.containerdSocket` | string | `/run/k3s/containerd/containerd.sock` | containerd socket on the nodes |
| `registries[]` | list | — | Package image rules, each becoming a Crossplane `ImageConfig` reconciled before packages |
| `registries[].name` | string | — | Rule name (DNS label) |
| `registries[].prefixes` | list of strings | — | Fully qualified image prefixes the rule applies to; the longest matching prefix wins |
| `registries[].rewritePrefix` | string | — | Replacement of the matched prefix, e.g. a local registry; also applies to dependencies |
| `registries[].pullSecret` | string | — | `kubernetes.io/dockerconfigjson` Secret in the Crossplane namespace to pull matching images |
| `scheduling.nodeSelector` | map | — | Node selector for Crossplane, tools and package runtimes |
| `scheduling.tolerations` | list of tolerations | — | Tolerations for Crossplane, tools and package runtimes |
| `adminServiceAccount` | object | — | When set, create a service account with `cluster-admin` privileges |
| `adminServiceAccount.name` | string | `overlock-admin` | Name of the admin service account |

## Status

| Field | Description |
|-------|-------------|
| `observedGeneration` | Generation of the resource last processed |
| `conditions` | Standard Kubernetes conditions. `Ready` is `True` when everything in `spec` is installed and ready |
| `components` | State of each component: `name`, `state` (`Installed`, `External`, `Missing`, `Disabled`, `Pending`, `Failed`), `owned`, `ready`, `version`, `message` |

---

## Mapping from overlock.yaml

| overlock.yaml (legacy top level) | Environment `spec` |
|----------------------------------|--------------------|
| `providers` | `providers` |
| `configurations` | `configurations` |
| `functions` | `functions` |
| max reconcile rate | `crossplane.maxReconcileRate` |
| create admin service account + name | `adminServiceAccount.name` |
| — | `crossplane.version`, `crossplane.policy`, `crossplane.args`, `tools`, `scheduling`, `deletionPolicy` |
| `engine: k3s-docker` | `scheduling.nodeSelector: {overlock.app/scope: engine}` unless `scheduling` is set |
| `engine`, `engine_config`, ports, `context`, `mount`, `cpu`, `nodes` | not mapped (CLI-specific) |

The `environment` section of overlock.yaml uses the `spec` schema directly and
overrides the legacy keys. See [Config File](cfg-file.md#environment-section).

## Converting overlock.yaml

```bash
overlock env manifest my-env > environment.yaml
```

prints the `Environment` resource built from the configuration file(s) in the
current directory, or from `--config`.

## Installing the CRD

The CustomResourceDefinition is generated from `api/v1alpha1` and stored in
`config/crd`:

```bash
make manifests            # regenerate CRD and deepcopy code
kubectl apply -k config/crd
```
