// Package remotenode runs K3s agents on remote machines over SSH. The machine
// only needs Docker: the agent and its end of the tunnel run in one container.
package remotenode

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/web-seven/overlock/internal/tunnel"
)

// Reasons a remote machine cannot be used.
const (
	ReasonUnreachable       = "Unreachable"
	ReasonInvalidSSHKey     = "InvalidSSHKey"
	ReasonHostKeyMismatch   = "HostKeyMismatch"
	ReasonDockerUnavailable = "DockerUnavailable"
	ReasonPortInUse         = "PortInUse"
	ReasonAgentFailed       = "AgentFailed"
)

// Error is a problem of a remote machine with a reason for the status.
type Error struct {
	Reason string
	Err    error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// layoutVersion is part of the hash of the agent container; increase it when
// the container must be created again after an operator upgrade.
const layoutVersion = "2"

const hashLabel = "overlock.app/spec-hash"

// Machine is a remote machine reached over SSH.
type Machine struct {
	Host       string
	Port       int32
	User       string
	PrivateKey []byte
	// HostKey is the trusted key; any key is accepted when empty.
	HostKey string
}

// Agent describes the K3s agent container of a machine.
type Agent struct {
	// Container is the name of the container and prefix of its volumes.
	Container string
	// Node is the name of the Kubernetes node.
	Node string
	// Image is the K3s image and TunnelImage the one with overlock-tunnel.
	Image       string
	TunnelImage string
	// Server is the URL of the Kubernetes API and Token joins the node to it.
	Server string
	Token  string
	// CPU is a number of CPUs or a percentage of the machine.
	CPU string
	// Labels and Taints are set when the node registers; changing them does
	// not affect a running agent.
	Labels map[string]string
	Taints []corev1.Taint
	Tunnel tunnel.Config
	// LocalRegistry is the registry whose images the nodes share.
	LocalRegistry string
}

// Agents manages K3s agents on remote machines.
type Agents interface {
	// Ensure runs the agent on the machine and returns its host key. It calls
	// beforeJoin before starting an agent without earlier state.
	Ensure(ctx context.Context, m Machine, a Agent, beforeJoin func() error) (string, error)
	// Remove deletes the agent container and its volumes.
	Remove(ctx context.Context, m Machine, container string) error
}

// SSHAgents implements Agents over SSH.
type SSHAgents struct{}

// Ensure implements Agents.
func (SSHAgents) Ensure(ctx context.Context, m Machine, a Agent, beforeJoin func() error) (string, error) {
	client, hostKey, err := dial(ctx, m)
	if err != nil {
		return "", err
	}
	defer client.Close()

	state, err := inspect(ctx, client, a.Container)
	if err != nil {
		return hostKey, err
	}
	config, err := json.Marshal(a.Tunnel)
	if err != nil {
		return hostKey, err
	}

	if state.hash != agentHash(a) {
		if !state.data {
			if err := beforeJoin(); err != nil {
				return hostKey, err
			}
		}
		script, err := createScript(a, config, state.cpus)
		if err != nil {
			return hostKey, err
		}
		if _, err := client.script(ctx, script); err != nil {
			return hostKey, createError(err, a.Tunnel.ListenPort)
		}
		return hostKey, nil
	}

	if state.status != "running" {
		// The configuration may be the reason it does not run.
		if _, err := client.script(ctx, startScript(a, config)); err != nil {
			return hostKey, createError(err, a.Tunnel.ListenPort)
		}
		if state.status == "restarting" {
			return hostKey, &Error{ReasonAgentFailed, fmt.Errorf("the agent keeps restarting: %s", lastLines(state.logs, 1))}
		}
		return hostKey, nil
	}
	if _, err := client.script(ctx, updateScript(a.Container, config)); err != nil {
		return hostKey, &Error{ReasonAgentFailed, fmt.Errorf("failed to update the tunnel: %w", err)}
	}
	return hostKey, nil
}

// Remove implements Agents.
func (SSHAgents) Remove(ctx context.Context, m Machine, container string) error {
	client, _, err := dial(ctx, m)
	if err != nil {
		return err
	}
	defer client.Close()
	_, err = client.script(ctx, removeScript(container))
	return err
}

// createError names the reason a container could not be started.
func createError(err error, port int) error {
	msg := err.Error()
	if strings.Contains(msg, "port is already allocated") || strings.Contains(msg, "address already in use") {
		return &Error{ReasonPortInUse, fmt.Errorf("UDP port %d is in use on the machine, e.g. by the node of another cluster; remove it or set another spec.tunnelPort", port)}
	}
	return &Error{ReasonAgentFailed, err}
}

// machineState is what runs on a machine.
type machineState struct {
	cpus   int
	status string // of the container; empty when missing
	hash   string
	data   bool // the data volume of an earlier agent exists
	logs   string
}

func inspect(ctx context.Context, client *sshClient, container string) (machineState, error) {
	out, err := client.script(ctx, inspectScript(container))
	if err != nil {
		return machineState{}, &Error{ReasonDockerUnavailable, fmt.Errorf("Docker is not usable on the machine: %w", err)}
	}
	return parseState(out)
}

func inspectScript(container string) string {
	c := quote(container)
	return `set -e
command -v docker >/dev/null || { echo "docker is not installed" >&2; exit 1; }
docker version --format 'server={{.Server.Version}}'
echo "cpus=$(docker info --format '{{.NCPU}}')"
docker volume inspect ` + quote(container+"-data") + ` >/dev/null 2>&1 && echo data=true
if docker container inspect ` + c + ` >/dev/null 2>&1; then
  docker container inspect --format 'status={{.State.Status}}' ` + c + `
  docker container inspect --format 'hash={{index .Config.Labels "` + hashLabel + `"}}' ` + c + `
  echo "logs=$(docker logs --tail 1 ` + c + ` 2>&1)"
fi
`
}

func parseState(out string) (machineState, error) {
	var s machineState
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "cpus":
			n, err := strconv.Atoi(value)
			if err != nil {
				return s, fmt.Errorf("unexpected number of CPUs %q", value)
			}
			s.cpus = n
		case "data":
			s.data = true
		case "status":
			s.status = value
		case "hash":
			s.hash = value
		case "logs":
			s.logs = value
		}
	}
	return s, nil
}

// agentHash identifies the settings that need a new container. The peers of
// the tunnel are updated in the running container.
func agentHash(a Agent) string {
	data := strings.Join([]string{layoutVersion, a.Image, a.Server, a.Token, a.CPU, a.Node, a.Tunnel.PrivateKey, a.Tunnel.Address, strconv.Itoa(a.Tunnel.ListenPort)}, "\n")
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])[:16]
}

// createScript creates the agent container, replacing an earlier one and
// keeping its data.
func createScript(a Agent, config []byte, cpus int) (string, error) {
	c := quote(a.Container)
	tunnelVolume := quote(a.Container + "-tunnel:/overlock")

	run := []string{
		"docker run -d --name " + c, "--hostname " + quote(a.Node),
		"--privileged --restart unless-stopped",
		"--label app.kubernetes.io/managed-by=overlock", "--label " + quote(hashLabel+"="+agentHash(a)),
		fmt.Sprintf("-p %d:%d/udp", a.Tunnel.ListenPort, a.Tunnel.ListenPort),
		"-v /lib/modules:/lib/modules:ro",
		"-v " + quote(a.Container+"-data:/var/lib/rancher/k3s"),
		// The password K3s identifies the node with.
		"-v " + quote(a.Container+"-node:/etc/rancher/node"),
		"-v " + tunnelVolume,
		"--tmpfs /run --tmpfs /var/run",
		"-e K3S_URL -e K3S_TOKEN",
		"--entrypoint /overlock/overlock-tunnel",
	}
	limit, err := cpuLimit(a.CPU, cpus)
	if err != nil {
		return "", err
	}
	if limit != "" {
		run = append(run, "--cpus "+limit)
	}
	run = append(run, quote(a.Image), "run -config /overlock/tunnel.json /bin/k3s agent")
	for _, arg := range agentArgs(a) {
		run = append(run, quote(arg))
	}

	return `set -e
for image in ` + quote(a.Image) + ` ` + quote(a.TunnelImage) + `; do
  docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image" >/dev/null
done
docker rm -f -v ` + c + ` >/dev/null 2>&1 || true
docker run --rm --user 0 -v ` + tunnelVolume + ` --entrypoint /overlock-tunnel ` + quote(a.TunnelImage) + ` install /overlock
` + writeConfig("docker run --rm -i -v "+tunnelVolume+" --entrypoint sh "+quote(a.Image), config) + `
printf 'mirrors:\n  %s:\n' ` + quote(a.LocalRegistry) + ` | docker run --rm -i -v ` + tunnelVolume + ` --entrypoint sh ` + quote(a.Image) + ` -c 'cat > /overlock/registries.yaml'
export K3S_URL=` + quote(a.Server) + ` K3S_TOKEN=` + quote(a.Token) + `
` + strings.Join(run, " \\\n  ") + ` >/dev/null || { docker rm -f -v ` + c + ` >/dev/null 2>&1; exit 1; }
`, nil
}

// agentArgs returns the arguments of the K3s agent. Labels reserved for the
// API are set later by the operator, as the kubelet refuses them.
func agentArgs(a Agent) []string {
	args := []string{"--node-name", a.Node, "--node-ip", a.Tunnel.Address, "--flannel-iface", tunnel.Interface,
		"--private-registry", "/overlock/registries.yaml"}
	keys := make([]string, 0, len(a.Labels))
	for k := range a.Labels {
		domain, _, _ := strings.Cut(k, "/")
		if strings.HasSuffix(domain, "kubernetes.io") || strings.HasSuffix(domain, "k8s.io") {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--node-label", k+"="+a.Labels[k])
	}
	for _, t := range a.Taints {
		args = append(args, "--node-taint", fmt.Sprintf("%s=%s:%s", t.Key, t.Value, t.Effect))
	}
	return args
}

func updateScript(container string, config []byte) string {
	return "set -e\n" + writeConfig("docker exec -i "+quote(container)+" sh", config) + "\n" +
		"docker exec " + quote(container) + " /overlock/overlock-tunnel apply -config /overlock/tunnel.json\n"
}

func startScript(a Agent, config []byte) string {
	volume := quote(a.Container + "-tunnel:/overlock")
	return "set -e\n" + writeConfig("docker run --rm -i -v "+volume+" --entrypoint sh "+quote(a.Image), config) + "\n" +
		"docker start " + quote(a.Container) + " >/dev/null\n"
}

// writeConfig writes the tunnel configuration with shell, a command that runs
// a shell with the tunnel volume.
func writeConfig(shell string, config []byte) string {
	return "echo " + base64.StdEncoding.EncodeToString(config) + " | base64 -d | " + shell +
		" -c 'umask 077; cat > /overlock/tunnel.json'"
}

func removeScript(container string) string {
	var volumes []string
	for _, v := range []string{"-data", "-node", "-tunnel"} {
		volumes = append(volumes, quote(container+v))
	}
	return `set -e
if docker container inspect ` + quote(container) + ` >/dev/null 2>&1; then docker rm -f -v ` + quote(container) + ` >/dev/null; fi
docker volume rm -f ` + strings.Join(volumes, " ") + ` >/dev/null
`
}

// cpuLimit converts a CPU limit to the value of docker --cpus, for a machine
// with cpus CPUs. It is empty without a limit.
func cpuLimit(value string, cpus int) (string, error) {
	if value == "" {
		return "", nil
	}
	number, percent := strings.CutSuffix(value, "%")
	limit, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return "", fmt.Errorf("invalid CPU limit %q: %w", value, err)
	}
	if percent {
		limit = float64(cpus) * limit / 100
	}
	if limit <= 0 {
		return "", nil
	}
	return strconv.FormatFloat(math.Min(limit, float64(cpus)), 'f', -1, 64), nil
}

// quote quotes s for a POSIX shell.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
