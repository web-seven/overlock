package remotenode

import (
	"os/exec"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/web-seven/overlock/internal/tunnel"
)

func testAgent() Agent {
	return Agent{
		Container: "overlock-1234-worker", Node: "worker", Image: "rancher/k3s:v1", TunnelImage: "operator:1",
		Server: "https://172.18.0.2:6443", Token: "K10ab::id.secret", CPU: "50%",
		Labels: map[string]string{"overlock.app/scope": "engine", "node-role.kubernetes.io/engine": "", "x": "it's"},
		Taints: []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}},
		Tunnel: tunnel.Config{PrivateKey: "k", Address: "10.213.0.2", ListenPort: 51821},

		LocalRegistry: "registry.test.svc.cluster.local",
	}
}

func TestCreateScript(t *testing.T) {
	script, err := createScript(testAgent(), []byte("{}"), 8)
	if err != nil {
		t.Fatal(err)
	}
	script = strings.ReplaceAll(script, " \\\n  ", " ")
	for _, want := range []string{
		"-p 51821:51821/udp", "--cpus 4", "'--node-ip' '10.213.0.2'", "'--flannel-iface' 'overlock'",
		"'--node-label' 'overlock.app/scope=engine'", `'x=it'\''s'`, "'--node-taint' 'dedicated=gpu:NoSchedule'",
		"'registry.test.svc.cluster.local' | docker run", "'--private-registry' '/overlock/registries.yaml'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %s:\n%s", want, script)
		}
	}
	if strings.Contains(script, "node-role.kubernetes.io") {
		t.Error("the kubelet refuses labels reserved for the API")
	}
}

func TestScriptsAreValidShell(t *testing.T) {
	a := testAgent()
	create, err := createScript(a, []byte("{}"), 8)
	if err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"create": create, "start": startScript(a, []byte("{}")), "update": updateScript(a.Container, []byte("{}")),
		"inspect": inspectScript(a.Container), "remove": removeScript(a.Container),
	} {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
}

func TestAgentHashIgnoresLiveSettings(t *testing.T) {
	a := testAgent()
	hash := agentHash(a)
	a.Labels, a.Taints, a.TunnelImage = nil, nil, "operator:2"
	a.Tunnel.Peers = []tunnel.Peer{{PublicKey: "p"}}
	if agentHash(a) != hash {
		t.Error("labels, taints, peers and operator upgrades must not recreate the agent")
	}
	a.Image = "rancher/k3s:v2"
	if agentHash(a) == hash {
		t.Error("a new K3s version must recreate the agent")
	}
}

func TestParseState(t *testing.T) {
	s, err := parseState("server=29\ncpus=8\ndata=true\nstatus=restarting\nhash=abc\nlogs=level=error msg=x\n")
	if err != nil {
		t.Fatal(err)
	}
	if s != (machineState{cpus: 8, data: true, status: "restarting", hash: "abc", logs: "level=error msg=x"}) {
		t.Errorf("state = %+v", s)
	}
}

func TestCPULimit(t *testing.T) {
	for value, want := range map[string]string{"": "", "0": "", "2": "2", "0.5": "0.5", "50%": "4", "100": "8"} {
		if got, err := cpuLimit(value, 8); err != nil || got != want {
			t.Errorf("cpuLimit(%q) = %q, %v, want %q", value, got, err, want)
		}
	}
	if _, err := cpuLimit("x", 8); err == nil {
		t.Error("cpuLimit(x) expected error")
	}
}
