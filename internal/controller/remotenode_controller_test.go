package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/web-seven/overlock/api/v1alpha1"
	"github.com/web-seven/overlock/internal/namespace"
	"github.com/web-seven/overlock/internal/remotenode"
	"github.com/web-seven/overlock/internal/tunnel"
)

const testHostKey = "ssh-ed25519 AAAA"

// fakeAgents records the agents that would run on remote machines.
type fakeAgents struct {
	machines map[string]remotenode.Machine
	agents   map[string]remotenode.Agent
	removed  []string
	err      error
}

func (f *fakeAgents) Ensure(_ context.Context, m remotenode.Machine, a remotenode.Agent, beforeJoin func() error) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if _, ok := f.agents[a.Node]; !ok {
		if err := beforeJoin(); err != nil {
			return testHostKey, err
		}
	}
	f.machines[a.Node], f.agents[a.Node] = m, a
	return testHostKey, nil
}

func (f *fakeAgents) Remove(_ context.Context, m remotenode.Machine, container string) error {
	if f.err != nil {
		return f.err
	}
	f.removed = append(f.removed, m.Host+"/"+container)
	return nil
}

func testNode(name, ip, version string, labels map[string]string) *corev1.Node {
	if labels == nil {
		labels = map[string]string{}
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status: corev1.NodeStatus{
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: version},
		},
	}
}

func apiServer(ip string) *discoveryv1.EndpointSlice {
	port := int32(6443)
	return &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "kubernetes", Namespace: "default", Labels: map[string]string{discoveryv1.LabelServiceName: "kubernetes"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{ip}}},
		Ports:       []discoveryv1.EndpointPort{{Port: &port}},
	}
}

func testRemoteNode(name, host string) *v1alpha1.RemoteNode {
	return &v1alpha1.RemoteNode{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Generation: 1},
		Spec: v1alpha1.RemoteNodeSpec{
			Host: host, User: "deploy", Port: 2222,
			Labels: map[string]string{"overlock.app/scope": "engine"},
			Taints: []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}},
		},
	}
}

func newRemoteNodeReconciler(t *testing.T, objs ...client.Object) (*RemoteNodeReconciler, *fakeAgents) {
	t.Helper()
	objs = append(objs,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "cluster"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kube-root-ca.crt", Namespace: "kube-system"}, Data: map[string]string{"ca.crt": "ca"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.DefaultSSHSecretName, Namespace: namespace.Namespace}, Data: map[string][]byte{v1alpha1.DefaultSSHSecretKey: []byte("key")}},
	)
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).WithStatusSubresource(&v1alpha1.RemoteNode{}).Build()
	agents := &fakeAgents{machines: map[string]remotenode.Machine{}, agents: map[string]remotenode.Agent{}}
	return &RemoteNodeReconciler{Client: c, APIReader: c, Agents: agents, TunnelImage: "operator:test"}, agents
}

func reconcileNode(t *testing.T, r *RemoteNodeReconciler, name string) *v1alpha1.RemoteNode {
	t.Helper()
	key := types.NamespacedName{Name: name}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile() unexpected error: %v", err)
	}
	rn := &v1alpha1.RemoteNode{}
	if err := r.Get(context.Background(), key, rn); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return nil
		}
		t.Fatalf("Get() unexpected error: %v", err)
	}
	return rn
}

func assertReady(t *testing.T, rn *v1alpha1.RemoteNode, status metav1.ConditionStatus, reason string) {
	t.Helper()
	cond := meta.FindStatusCondition(rn.Status.Conditions, v1alpha1.ConditionReady)
	if cond == nil || cond.Status != status || cond.Reason != reason {
		t.Fatalf("Ready condition = %+v, want %s %s", cond, status, reason)
	}
}

func gatewayConfig(t *testing.T, r *RemoteNodeReconciler) tunnel.Cluster {
	t.Helper()
	secret := &corev1.Secret{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: namespace.Namespace, Name: tunnelName}, secret); err != nil {
		t.Fatalf("failed to get the tunnel secret: %v", err)
	}
	var c tunnel.Cluster
	if err := json.Unmarshal(secret.Data[tunnelConfigKey], &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRemoteNodeJoins(t *testing.T) {
	r, agents := newRemoteNodeReconciler(t,
		testNode("server", "172.18.0.2", "v1.36.2+k3s1", nil), apiServer("172.18.0.2"),
		testRemoteNode("worker", "192.0.2.10"))

	rn := reconcileNode(t, r, "worker")
	assertReady(t, rn, metav1.ConditionFalse, ReasonProgressing)
	if rn.Status.Address != "10.213.0.2" || rn.Status.HostKey != testHostKey {
		t.Errorf("status = %+v", rn.Status)
	}

	a := agents.agents["worker"]
	if a.Image != "rancher/k3s:v1.36.2-k3s1" || a.Server != "https://172.18.0.2:6443" || a.TunnelImage != "operator:test" || a.LocalRegistry != "registry.overlock-system.svc.cluster.local" {
		t.Errorf("agent = %+v", a)
	}
	// sha256("ca") identifies the CA in the token.
	if !strings.HasPrefix(a.Token, "K106959097001d10501ac7d54c0bdb8db61420f658f2922cc26e46d536119a31126::") {
		t.Errorf("token = %s", a.Token)
	}
	if m := agents.machines["worker"]; m.User != "deploy" || m.Port != 2222 || string(m.PrivateKey) != "key" {
		t.Errorf("machine = %+v", m)
	}
	if peer := a.Tunnel.Peers[0]; peer.Endpoint != "" || strings.Join(peer.Addresses, ",") != "10.213.0.0/24,172.18.0.2" {
		t.Errorf("peer of the remote end = %+v", peer)
	}

	gw := gatewayConfig(t, r)
	if gw.Gateway != "server" || gw.Config.Peers[0].Endpoint != "192.0.2.10:51820" || gw.Config.Peers[0].Addresses[0] != "10.213.0.2" {
		t.Errorf("gateway = %+v", gw)
	}
	if len(gw.Config.Masquerade) != 0 {
		t.Errorf("masquerade = %v, the server is a node with a route to the tunnel", gw.Config.Masquerade)
	}

	node := testNode("worker", "10.213.0.2", "v1.36.2+k3s1", map[string]string{v1alpha1.LabelRemoteNode: "worker"})
	if err := r.Create(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	assertReady(t, reconcileNode(t, r, "worker"), metav1.ConditionTrue, ReasonAvailable)
	if again := agents.agents["worker"]; again.Token != a.Token || again.Tunnel.PrivateKey != a.Tunnel.PrivateKey {
		t.Error("token or key changed between reconciliations, which would recreate the agent")
	}
}

func TestRemoteNodeSettingsFollowSpec(t *testing.T) {
	ctx := context.Background()
	node := testNode("worker", "10.213.0.2", "v1.36.2+k3s1", map[string]string{v1alpha1.LabelRemoteNode: "worker", "other": "kept"})
	node.Spec.Taints = []corev1.Taint{{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoExecute}}
	r, _ := newRemoteNodeReconciler(t, testNode("server", "172.18.0.2", "v1.36.2+k3s1", nil), apiServer("172.18.0.2"), testRemoteNode("worker", "192.0.2.10"), node)

	rn := reconcileNode(t, r, "worker")
	get := func() *corev1.Node {
		n := &corev1.Node{}
		if err := r.Get(ctx, types.NamespacedName{Name: "worker"}, n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := get(); n.Labels["overlock.app/scope"] != "engine" || len(n.Spec.Taints) != 2 {
		t.Fatalf("labels = %v, taints = %v", n.Labels, n.Spec.Taints)
	}

	rn.Spec.Labels = map[string]string{"tier": "gpu"}
	rn.Spec.Taints = nil
	if err := r.Update(ctx, rn); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, "worker")
	n := get()
	if _, ok := n.Labels["overlock.app/scope"]; ok || n.Labels["tier"] != "gpu" || n.Labels["other"] != "kept" || n.Labels[v1alpha1.LabelRemoteNode] != "worker" {
		t.Errorf("labels = %v", n.Labels)
	}
	if len(n.Spec.Taints) != 1 || n.Spec.Taints[0].Key != "node.kubernetes.io/unreachable" {
		t.Errorf("taints = %v, want only the one of Kubernetes", n.Spec.Taints)
	}
}

func TestRemoteNodeProblems(t *testing.T) {
	server := func(version string) client.Object { return testNode("server", "172.18.0.2", version, nil) }
	for name, tc := range map[string]struct {
		objs   []client.Object
		err    error
		mutate func(*v1alpha1.RemoteNode)
		reason string
	}{
		"other node with the name": {objs: []client.Object{server("v1.36.2+k3s1"), testNode("worker", "172.18.0.3", "v1.36.2+k3s1", nil)}, reason: ReasonNameConflict},
		"not K3s":                  {objs: []client.Object{server("v1.33.1")}, reason: ReasonUnsupportedCluster},
		"no SSH key": {objs: []client.Object{server("v1.36.2+k3s1")}, reason: ReasonSecretNotFound,
			mutate: func(rn *v1alpha1.RemoteNode) { rn.Spec.SSHKeySecretRef.Name = "missing" }},
		"machine down": {objs: []client.Object{server("v1.36.2+k3s1")}, reason: remotenode.ReasonUnreachable,
			err: &remotenode.Error{Reason: remotenode.ReasonUnreachable, Err: errors.New("timeout")}},
	} {
		t.Run(name, func(t *testing.T) {
			rn := testRemoteNode("worker", "192.0.2.10")
			if tc.mutate != nil {
				tc.mutate(rn)
			}
			r, agents := newRemoteNodeReconciler(t, append(tc.objs, apiServer("172.18.0.2"), rn)...)
			agents.err = tc.err
			assertReady(t, reconcileNode(t, r, "worker"), metav1.ConditionFalse, tc.reason)
			if len(agents.agents) != 0 {
				t.Error("an agent was started")
			}
		})
	}
}

// The server of the k3s-docker engine is not a node: it is reached through the
// gateway and needs masqueraded traffic, as it has no route to the tunnel.
func TestRemoteNodeWithServerOutsideNodes(t *testing.T) {
	r, agents := newRemoteNodeReconciler(t, testNode("dev-engine", "10.101.5.3", "v1.36.2+k3s1", nil), apiServer("10.101.5.2"),
		testRemoteNode("one", "192.0.2.1"), testRemoteNode("two", "192.0.2.2"))
	one, two := reconcileNode(t, r, "one"), reconcileNode(t, r, "two")
	if one.Status.Address == two.Status.Address {
		t.Errorf("both nodes have address %s", one.Status.Address)
	}
	gw := gatewayConfig(t, r)
	if len(gw.Config.Peers) != 2 || strings.Join(gw.Config.Masquerade, ",") != "10.101.5.2" {
		t.Errorf("gateway = %+v", gw)
	}
	if got := strings.Join(agents.agents["two"].Tunnel.Peers[0].Addresses, ","); got != "10.213.0.0/24,10.101.5.2,10.101.5.3" {
		t.Errorf("addresses = %s", got)
	}
}

func TestRemoteNodeDeletion(t *testing.T) {
	ctx := context.Background()
	r, agents := newRemoteNodeReconciler(t, testNode("server", "172.18.0.2", "v1.36.2+k3s1", nil), apiServer("172.18.0.2"), testRemoteNode("worker", "192.0.2.10"),
		testNode("worker", "10.213.0.2", "v1.36.2+k3s1", map[string]string{v1alpha1.LabelRemoteNode: "worker"}))
	rn := reconcileNode(t, r, "worker")
	if err := r.Delete(ctx, rn); err != nil {
		t.Fatal(err)
	}

	// An unreachable machine keeps the RemoteNode, but not its node.
	agents.err = errors.New("no route to host")
	rn = reconcileNode(t, r, "worker")
	assertReady(t, rn, metav1.ConditionFalse, ReasonDeleting)
	if err := r.Get(ctx, types.NamespacedName{Name: "worker"}, &corev1.Node{}); client.IgnoreNotFound(err) != nil || err == nil {
		t.Errorf("node still exists: %v", err)
	}

	agents.err = nil
	if rn = reconcileNode(t, r, "worker"); rn != nil {
		// The fake DaemonSet has no pods to wait for.
		rn = reconcileNode(t, r, "worker")
	}
	if rn != nil {
		t.Fatalf("RemoteNode still exists: %+v", rn.Status)
	}
	if len(agents.removed) == 0 || !strings.HasPrefix(agents.removed[0], "192.0.2.10/overlock-") {
		t.Errorf("removed = %v", agents.removed)
	}
	for _, obj := range []client.Object{&corev1.Secret{}, &appsv1.DaemonSet{}} {
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace.Namespace, Name: tunnelName}, obj); client.IgnoreNotFound(err) != nil || err == nil {
			t.Errorf("tunnel %T still exists", obj)
		}
	}
	tokens := &corev1.SecretList{}
	if err := r.List(ctx, tokens, client.InNamespace("kube-system")); err != nil || len(tokens.Items) != 0 {
		t.Errorf("join token not revoked: %v %v", tokens.Items, err)
	}
}
