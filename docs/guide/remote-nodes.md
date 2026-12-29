# Remote Nodes

A remote node is a separate Linux machine — a physical server, a VM, or a cloud instance — that joins your Overlock environment as a worker node. The [Overlock operator](../environment/operator.md) connects to it over SSH, starts a K3s agent in a Docker container and adds it to your cluster. Once joined, it behaves like any other Kubernetes worker node.

Traffic between your environment and the machine is encrypted with WireGuard, which the operator sets up on both sides.

> [!NOTE]
> Remote nodes work with K3s based environments: the `k3s-docker` engine and [Docker Compose](../environment/compose.md). You cannot add them to an environment created with `kind`.

---

## Why Use Remote Nodes?

**Production topology mirroring** — In production you likely run Crossplane engine components on dedicated infrastructure, separate from workloads. Remote nodes let you replicate that topology during development.

**Offloading heavy providers** — Some providers are computationally intensive. Moving them to a remote machine with more CPU and RAM keeps your laptop responsive.

**Multi-host integration testing** — Test configurations that manage infrastructure across several machines without a full production cluster.

---

## Prerequisites

The remote machine needs:

- Linux with Docker installed and running, and WireGuard support in the kernel (part of Linux since 5.6)
- An SSH user who can run `docker` commands, with a key without a passphrase
- Its SSH port and one UDP port, `51820` by default, reachable from your environment. Open the UDP port in its firewall or cloud security group

Nothing has to be reachable on your side: your environment opens both the SSH connection and the tunnel, so it can run on a laptop behind NAT.

> [!WARNING]
> Access to Docker is equivalent to root. The SSH key is stored in a Secret of your cluster, so everyone with administrator access to the cluster can control the machine. Use a dedicated key, e.g. from `ssh-keygen -t ed25519 -N '' -f ~/.ssh/overlock`.

---

## Adding a Node

### With the CLI

```bash
overlock env create my-env --engine k3s-docker

overlock env node create my-remote-node \
  --environment my-env \
  --host 192.168.1.100 \
  --key ~/.ssh/overlock \
  --scopes engine
```

The command creates a `RemoteNode` resource and a Secret with the SSH key, and waits until the node is ready. For an environment started with Docker Compose, use its Kubernetes context instead of `--environment`:

```bash
export KUBECONFIG=$PWD/kubeconfig
overlock env node create my-remote-node --context overlock --host 192.168.1.100
```

### With kubectl

Store the SSH key in the namespace of the operator, and describe the machine:

```bash
kubectl -n overlock-system create secret generic overlock-ssh \
  --type=kubernetes.io/ssh-auth --from-file=ssh-privatekey=$HOME/.ssh/overlock
```

```yaml
apiVersion: overlock.app/v1alpha1
kind: RemoteNode
metadata:
  name: my-remote-node
spec:
  host: 192.168.1.100
  labels:
    overlock.app/scope: engine
```

`overlock env node manifest` prints this resource from the same flags as `node create`. Its key is expected in the Secret `<name>-ssh`.

### With Docker Compose

Put the resources in `nodes.yaml` next to `compose.yaml`. See [Docker Compose](../environment/compose.md#remote-nodes).

---

## RemoteNode Reference

| Field | Default | Description |
|-------|---------|-------------|
| `host` | *(required)* | Address of the machine |
| `user` | `root` | SSH user |
| `port` | `22` | SSH port |
| `sshKeySecretRef` | `overlock-ssh`, key `ssh-privatekey` | Secret with the SSH private key, in the namespace of the operator |
| `hostKey` | — | SSH public key of the machine. When empty, the key of the first connection is trusted |
| `tunnelPort` | `51820` | UDP port of the tunnel on the machine |
| `cpu` | — | CPU limit, e.g. `2`, `0.5` or `50%` of the machine |
| `labels` | — | Labels of the Kubernetes node |
| `taints` | — | Taints of the Kubernetes node |

The Kubernetes node has the name of the `RemoteNode`. Labels and taints can be changed at any time; other settings restart the agent.

Check the state with:

```bash
kubectl get remotenodes
```

```text
NAME             HOST            READY   REASON      AGE
my-remote-node   192.168.1.100   True    Available   2m
```

When a node is not ready, the reason tells why and `kubectl describe remotenode` shows the details:

| Reason | Meaning |
|--------|---------|
| `Unreachable` | SSH to the machine fails |
| `SecretNotFound`, `InvalidSSHKey` | The SSH key is missing or cannot be used |
| `HostKeyMismatch` | The machine has another host key than before. If it was reinstalled, set `hostKey` |
| `DockerUnavailable` | Docker is not installed, not running, or not allowed for the user |
| `PortInUse` | Another program or environment uses `tunnelPort` |
| `AgentFailed` | The agent does not start |
| `NameConflict` | Another node of the cluster has the same name |
| `UnsupportedCluster` | The cluster does not run K3s |
| `Progressing` | The agent runs but the node is not ready. If it stays so, check that the UDP port is open |

---

## Placing Workloads

A `RemoteNode` does not belong to an `Environment`. An environment selects nodes with [`spec.scheduling`](../environment/spec.md), like for any other node:

```yaml
apiVersion: overlock.app/v1alpha1
kind: Environment
metadata:
  name: my-env
spec:
  scheduling:
    nodeSelector:
      overlock.app/scope: engine
```

`--scopes` sets the label `overlock.app/scope`, and `--taints key:value` a `NoSchedule` taint and a label. Environments of the `k3s-docker` engine select the scope `engine` by default, so their components can run on the local engine node and on remote nodes with that scope. The operator itself always runs on a local node.

Packages loaded with the CLI can be used on remote nodes as well, see [Images on Remote Nodes](../environment/operator.md#images-on-remote-nodes). After loading a package again under the same tag, pods on a remote node may keep the old image; use a new tag instead.

---

## Sharing a Machine

Several environments can use one machine. Each runs its own agent, which needs its own `tunnelPort`:

```bash
overlock env node create shared --environment env-b --host 192.168.1.100 --tunnel-port 51821
```

CPU limits apply per agent, and each cluster sees the whole machine as its own, so choose limits that fit together.

---

## Restarts

Nodes reconnect on their own after the machine or your environment restarts. Agents keep running while the environment is stopped.

---

## Removing a Node

```bash
overlock env node delete my-remote-node --environment my-env
# or
kubectl delete remotenode my-remote-node
```

The operator drains the node, removes it from the cluster, and deletes the container and its volumes from the machine. `overlock env delete` does this for all remote nodes.

If the machine no longer exists, the deletion waits for it. Release the resource with:

```bash
kubectl patch remotenode my-remote-node --type merge -p '{"metadata":{"finalizers":null}}'
```

---

## Related Guides

- [Local Nodes](local-nodes.md) — add extra nodes using Docker containers on your local machine
- [Environments](environments.md) — create and manage the overall environment lifecycle
- [Operator](../environment/operator.md) — how the operator works
