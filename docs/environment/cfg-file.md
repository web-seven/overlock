---
slug: /environment/cfg-file
---

# Environment Config File

Instead of passing every flag on the command line, you can supply environment creation options through a YAML config file. Overlock supports both a single explicit config file and layered automatic discovery.

---

## File Discovery (Layered Loading)

When no `--config` flag is provided, Overlock automatically looks for config files in the current directory and merges them in the following order (later files override earlier ones):

1. `overlock.yaml`
2. `.overlock.yaml`
3. `.overlock.*.yaml` — any files matching this glob, loaded in alphabetical order (e.g. `.overlock.dev.yaml`, `.overlock.ci.yaml`)

This layered approach lets you keep a base config in `overlock.yaml` and override specific values per environment or context in additional files.

## Explicit Config File

To use a specific file, pass the `--config` flag:

```bash
overlock env create my-env --config ./my-config.yaml
```

If the file is not found at the given path, Overlock exits with an error. If the file exists but cannot be parsed, Overlock logs a message and points you to this page.

---

## File Format

The config file is a YAML document. All fields are optional — only set the ones you want to override.

```yaml
name: my-env
engine: kind
http_port: 80
https_port: 443
context: ""
engine_config: ""
mount: []
providers: []
configurations: []
functions: []
create_admin_service_account: false
admin_service_account_name: ""
cpu: ""
max_reconcile_rate: 1
nodes: []
```

### Field Reference

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `name` | string | — | Environment name. Used when `overlock env create` is run without the `<name>` positional argument. If both are given, the CLI argument wins. |
| `engine` | string | `kind` | Kubernetes engine to use: `kind`, `k3s`, `k3d`, `k3s-docker` |
| `http_port` | int | `80` | Host port to map for HTTP traffic |
| `https_port` | int | `443` | Host port to map for HTTPS traffic |
| `context` | string | — | Kubernetes context name to create or use |
| `engine_config` | string | — | Path to an engine-specific config file (e.g. a KinD config YAML) |
| `mount` | list of strings | — | Bind mounts in `host:container` format, e.g. `/data:/storage` |
| `providers` | list of strings | — | Providers to install at creation time |
| `configurations` | list of strings | — | Configurations to install at creation time |
| `functions` | list of strings | — | Functions to install at creation time |
| `create_admin_service_account` | bool | `false` | Create a `cluster-admin` service account |
| `admin_service_account_name` | string | `overlock-admin` | Name for the admin service account |
| `cpu` | string | — | CPU limit for `k3s-docker` container nodes (e.g. `2`, `0.5`, `50%`) |
| `max_reconcile_rate` | int | `1` | Max concurrent reconciliations for Crossplane |
| `nodes` | list of node objects | — | Nodes to create after the environment is up. Only supported for the `k3s-docker` engine. |

Each entry in `nodes` accepts the same parameters as `overlock env node create`:

| Node Field | Type | Default | Description |
|------------|------|---------|-------------|
| `name` | string | — | Name of the node (required) |
| `host` | string | — | Remote host to create the node on via SSH. Omit for a local node. |
| `user` | string | — | SSH user for the remote host (required with `host`) |
| `port` | int | — | SSH port for the remote host (required with `host`) |
| `key` | string | — | Path to the SSH private key (required with `host`) |
| `tunnel_port` | int | `51820` | UDP port of the tunnel on the remote host |
| `scopes` | list of strings | — | Node scopes, e.g. `engine`, `workloads` |
| `taints` | list of strings | — | Node taints in `key:value` format, e.g. `dedicated:gpu` |
| `cpu` | string | — | CPU limit for the node container (e.g. `2`, `0.5`, `50%`) |
| `mount` | list of strings | — | Bind mounts in `host:container` format. Local nodes only. |

### `environment` section

The optional `environment` section holds the operator-compatible part of the
configuration: what is installed inside the cluster. It uses the same schema as
the `spec` of the [Environment custom resource](spec.md) (camelCase keys), so
the same block can be converted into a Kubernetes resource.

```yaml
name: my-env
engine: k3s-docker        # CLI-specific: how the cluster is created
nodes: []                 # CLI-specific
environment:              # operator-compatible: what is installed in the cluster
  crossplane:
    maxReconcileRate: 5
  providers:
    - xpkg.upbound.io/crossplane-contrib/provider-helm:v0.19.0
  tools:
    kyverno:
      enabled: false
```

Settings are split as follows:

| CLI-specific (top level) | Operator-compatible (`environment`) |
|--------------------------|-------------------------------------|
| `engine`, `engine_config`, ports, `context`, `mount`, `cpu`, `nodes` | `crossplane`, `providers`, `configurations`, `functions`, `tools`, `adminServiceAccount` |

The legacy top-level keys (`providers`, `configurations`, `functions`, max
reconcile rate and admin service account options) keep working. When a value
is set both at the top level and in `environment`, the `environment` section
wins. Layered files merge the `environment` section field by field.

`overlock env create` submits the resulting specification to the
[Overlock operator](operator.md), which installs the components.

### Converting to a Kubernetes resource

`overlock env manifest` prints the `environment` part of the configuration
(including legacy keys) as an `Environment` custom resource:

```bash
overlock env manifest my-env > environment.yaml
kubectl apply -f environment.yaml
```

CLI-specific settings are not included in the resource.

---

## Examples

### Minimal config

```yaml
engine: k3s-docker
max_reconcile_rate: 5
```

### Naming the environment in the config file

```yaml
name: my-env
engine: k3s-docker
```

With `name` set, `overlock env create` can be run without the positional argument:

```bash
overlock env create
```

### Pre-installing packages

```yaml
engine: kind
configurations:
  - xpkg.upbound.io/devops-toolkit/dot-application:v3.0.31
providers:
  - xpkg.upbound.io/crossplane-contrib/provider-helm:v0.19.0
```

### Declaring nodes

Bring up the control plane and its nodes in one `overlock env create` call:

```yaml
engine: k3s-docker
nodes:
  - name: worker-1
    host: 10.0.0.5
    user: root
    port: 22
    key: ~/.ssh/id_rsa
    scopes: [engine, workloads]
    taints: [dedicated:gpu]
  - name: local-1
    scopes: [workloads]
```

Local nodes are created in list order before the components are installed. Nodes with a `host` are submitted to the operator as [RemoteNode](../guide/remote-nodes.md) resources, which joins them in parallel. `nodes` is only supported for the `k3s-docker` engine.

### Layered config workflow

Keep a base file checked into your project:

```yaml
# overlock.yaml
engine: kind
max_reconcile_rate: 1
```

Add a local override that you `.gitignore`:

```yaml
# .overlock.local.yaml
max_reconcile_rate: 10
http_port: 8080
https_port: 8443
```

Overlock merges both files, with `.overlock.local.yaml` taking precedence.

---

## Related

- [Environments](environments.md) — full guide to creating and managing environments
- [Environment Specification](spec.md) — the `Environment` custom resource
- [Getting Started](../guide/getting-started.md) — end-to-end walkthrough
