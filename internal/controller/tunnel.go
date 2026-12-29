package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/web-seven/overlock/api/v1alpha1"
	"github.com/web-seven/overlock/internal/namespace"
	"github.com/web-seven/overlock/internal/tunnel"
)

const (
	// tunnelName is the name of the DaemonSet of the tunnel and of the Secret
	// with its keys and configuration.
	tunnelName       = "overlock-tunnel"
	tunnelGatewayKey = "gateway.key"
	tunnelConfigKey  = "gateway.json"

	annotationConfigHash = "overlock.app/config-hash"
)

func tunnelNodeKey(name string) string { return "node." + name + ".key" }

// clusterNetwork is what remote nodes need to know about the cluster.
type clusterNetwork struct {
	gateway corev1.Node
	// gatewayIP is the address of the gateway node.
	gatewayIP string
	// addresses of all local nodes and API servers, reached over the tunnel.
	addresses []string
	// servers are the API servers that are not nodes, such as the server of
	// the k3s-docker engine. They have no route to the tunnel.
	servers []string
	// apiURL is the address of the first API server.
	apiURL string
}

// network reads the local nodes and API servers. The oldest ready local node
// is the gateway of the tunnel.
func (r *RemoteNodeReconciler) network(ctx context.Context) (*clusterNetwork, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, err
	}
	var local []corev1.Node
	for _, n := range nodes.Items {
		if n.Labels[v1alpha1.LabelRemoteNode] == "" && nodeAddress(&n) != "" {
			local = append(local, n)
		}
	}
	if len(local) == 0 {
		return nil, fmt.Errorf("the cluster has no local node with an IPv4 address")
	}
	sort.SliceStable(local, func(i, j int) bool {
		a, b := &local[i], &local[j]
		if ra, rb := nodeReady(a), nodeReady(b); ra != rb {
			return ra
		}
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Name < b.Name
	})

	cn := &clusterNetwork{gateway: local[0], gatewayIP: nodeAddress(&local[0])}
	seen := map[string]bool{}
	for i := range local {
		ip := nodeAddress(&local[i])
		seen[ip] = true
		cn.addresses = append(cn.addresses, ip)
	}

	slices := &discoveryv1.EndpointSliceList{}
	if err := r.APIReader.List(ctx, slices, client.InNamespace(metav1.NamespaceDefault), client.MatchingLabels{discoveryv1.LabelServiceName: "kubernetes"}); err != nil {
		return nil, fmt.Errorf("failed to get the API servers: %w", err)
	}
	for _, s := range slices.Items {
		if s.AddressType != discoveryv1.AddressTypeIPv4 || len(s.Ports) == 0 || s.Ports[0].Port == nil {
			continue
		}
		for _, e := range s.Endpoints {
			for _, ip := range e.Addresses {
				if cn.apiURL == "" {
					cn.apiURL = "https://" + net.JoinHostPort(ip, strconv.Itoa(int(*s.Ports[0].Port)))
				}
				if !seen[ip] {
					seen[ip] = true
					cn.addresses = append(cn.addresses, ip)
					cn.servers = append(cn.servers, ip)
				}
			}
		}
	}
	if cn.apiURL == "" {
		return nil, fmt.Errorf("the cluster has no API server with an IPv4 address")
	}
	sort.Strings(cn.addresses)
	sort.Strings(cn.servers)
	return cn, nil
}

func nodeAddress(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if ip := net.ParseIP(a.Address); a.Type == corev1.NodeInternalIP && ip != nil && ip.To4() != nil {
			return a.Address
		}
	}
	return ""
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// reconcileTunnel configures the local end of the tunnel for all remote nodes
// that are not being deleted, and returns the configuration of the end of rn.
// Callers hold r.tunnelLock.
func (r *RemoteNodeReconciler) reconcileTunnel(ctx context.Context, cn *clusterNetwork, rn *v1alpha1.RemoteNode) (tunnel.Config, error) {
	list := &v1alpha1.RemoteNodeList{}
	// Not from the cache, which may lack the address assigned last.
	if err := r.APIReader.List(ctx, list); err != nil {
		return tunnel.Config{}, err
	}
	var peers []v1alpha1.RemoteNode
	for _, n := range list.Items {
		if n.DeletionTimestamp.IsZero() && n.Status.Address != "" {
			peers = append(peers, n)
		}
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].Name < peers[j].Name })

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tunnelName, Namespace: namespace.Namespace}}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		if !apierrors.IsNotFound(err) {
			return tunnel.Config{}, err
		}
		if len(peers) == 0 {
			return tunnel.Config{}, nil
		}
	}

	keys := map[string]wgtypes.Key{}
	data := map[string][]byte{}
	key := func(name string) error {
		k, err := wgtypes.ParseKey(string(secret.Data[name]))
		if err != nil {
			if k, err = wgtypes.GeneratePrivateKey(); err != nil {
				return err
			}
		}
		keys[name] = k
		data[name] = []byte(k.String())
		return nil
	}
	if err := key(tunnelGatewayKey); err != nil {
		return tunnel.Config{}, err
	}

	gateway := tunnel.Cluster{
		Gateway:   cn.gateway.Name,
		GatewayIP: cn.gatewayIP,
		Config: tunnel.Config{
			PrivateKey: keys[tunnelGatewayKey].String(),
			Address:    tunnel.GatewayAddress,
			Masquerade: cn.servers,
		},
	}
	var own tunnel.Config
	for _, n := range peers {
		name := tunnelNodeKey(n.Name)
		if err := key(name); err != nil {
			return tunnel.Config{}, err
		}
		gateway.Config.Peers = append(gateway.Config.Peers, tunnel.Peer{
			PublicKey: keys[name].PublicKey().String(),
			Endpoint:  net.JoinHostPort(n.Spec.Host, strconv.Itoa(int(tunnelPort(&n)))),
			Addresses: []string{n.Status.Address},
		})
		if n.Name == rn.Name {
			own = tunnel.Config{
				PrivateKey: keys[name].String(),
				Address:    n.Status.Address,
				ListenPort: int(tunnelPort(&n)),
				Peers: []tunnel.Peer{{
					PublicKey: keys[tunnelGatewayKey].PublicKey().String(),
					// The gateway forwards between remote nodes.
					Addresses: append([]string{tunnel.Subnet}, cn.addresses...),
				}},
			}
		}
	}

	config, err := json.Marshal(gateway)
	if err != nil {
		return own, err
	}
	data[tunnelConfigKey] = config
	labels := map[string]string{labelManagedBy: managedBy, labelComponent: "tunnel"}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		secret.Labels = labels
		secret.Data = data
		return nil
	}); err != nil {
		return own, fmt.Errorf("failed to apply the tunnel configuration: %w", err)
	}
	return own, r.applyTunnelDaemonSet(ctx, labels, specHash("", map[string]any{"config": string(config)}))
}

// localNodes keeps pods off remote nodes.
func localNodes() *corev1.Affinity {
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: v1alpha1.LabelRemoteNode, Operator: corev1.NodeSelectorOpDoesNotExist}},
		}}},
	}}
}

// applyTunnelDaemonSet runs the tunnel on all local nodes. The pods use the
// network of the node, which for Docker based clusters is that of the node
// container, so nothing changes on the host. A new configuration restarts
// them, as mounted Secrets are updated with a delay.
func (r *RemoteNodeReconciler) applyTunnelDaemonSet(ctx context.Context, labels map[string]string, configHash string) error {
	selector := map[string]string{"app.kubernetes.io/name": tunnelName}
	privileged := true
	root := int64(0)
	unavailable := intstr.FromString("100%")

	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: tunnelName, Namespace: namespace.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ds, func() error {
		ds.Labels = labels
		ds.Spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
		ds.Spec.UpdateStrategy = appsv1.DaemonSetUpdateStrategy{
			Type:          appsv1.RollingUpdateDaemonSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &unavailable},
		}
		ds.Spec.Template.Labels = selector
		ds.Spec.Template.Annotations = map[string]string{annotationConfigHash: configHash}
		ds.Spec.Template.Spec = corev1.PodSpec{
			HostNetwork: true,
			// Names of remote nodes resolve without the cluster DNS.
			DNSPolicy:         corev1.DNSDefault,
			PriorityClassName: "system-node-critical",
			Tolerations:       []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Affinity:          localNodes(),
			Containers: []corev1.Container{{
				Name:    "tunnel",
				Image:   r.TunnelImage,
				Command: []string{"/overlock-tunnel", "gateway", "-config", "/config/" + tunnelConfigKey},
				Env: []corev1.EnvVar{{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
				}}},
				// Needed to create interfaces and change sysctls of the node.
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged, RunAsUser: &root},
				VolumeMounts:    []corev1.VolumeMount{{Name: "config", MountPath: "/config", ReadOnly: true}},
			}},
			Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: tunnelName,
				Items:      []corev1.KeyToPath{{Key: tunnelConfigKey, Path: tunnelConfigKey}},
			}}}},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to apply the tunnel: %w", err)
	}
	return nil
}

// removeTunnel deletes the tunnel once no remote node uses it. It reports
// false while the local nodes still have to remove their end.
func (r *RemoteNodeReconciler) removeTunnel(ctx context.Context) (bool, error) {
	key := types.NamespacedName{Namespace: namespace.Namespace, Name: tunnelName}
	secret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, key, secret); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	var config tunnel.Cluster
	if err := json.Unmarshal(secret.Data[tunnelConfigKey], &config); err != nil {
		return false, fmt.Errorf("invalid tunnel configuration: %w", err)
	}
	if len(config.Config.Peers) > 0 {
		return true, nil
	}

	ds := &appsv1.DaemonSet{}
	if err := r.APIReader.Get(ctx, key, ds); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	} else {
		st := ds.Status
		if st.ObservedGeneration < ds.Generation || st.UpdatedNumberScheduled < st.DesiredNumberScheduled || st.NumberReady < st.DesiredNumberScheduled {
			return false, nil
		}
		if err := r.Delete(ctx, ds); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return true, client.IgnoreNotFound(r.Delete(ctx, secret))
}

func tunnelPort(rn *v1alpha1.RemoteNode) int32 {
	if rn.Spec.TunnelPort == 0 {
		return v1alpha1.DefaultTunnelPort
	}
	return rn.Spec.TunnelPort
}
