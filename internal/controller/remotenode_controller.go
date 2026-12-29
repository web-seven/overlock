package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/web-seven/overlock/api/v1alpha1"
	"github.com/web-seven/overlock/internal/engine"
	"github.com/web-seven/overlock/internal/namespace"
	"github.com/web-seven/overlock/internal/remotenode"
	"github.com/web-seven/overlock/internal/tunnel"
)

// Reasons of the Ready condition of a RemoteNode, in addition to those of the
// Environment and of package remotenode.
const (
	ReasonSecretNotFound     = "SecretNotFound"
	ReasonNameConflict       = "NameConflict"
	ReasonUnsupportedCluster = "UnsupportedCluster"
)

const (
	remoteNodeFinalizer = "overlock.app/remote-node"
	// annotationManaged lists the labels and taints of a Kubernetes node that
	// come from its RemoteNode; others are left alone.
	annotationManaged = "overlock.app/managed-by-remote-node"

	// k3sImageRepository provides the agent in the version of the cluster.
	k3sImageRepository = "rancher/k3s"

	remoteNodeWorkers  = 4
	joinInterval       = 5 * time.Second
	remoteNodeInterval = 5 * time.Minute
	remoteNodeRetry    = 30 * time.Second
	// ensureTimeout covers pulling the images on the remote machine.
	ensureTimeout = 10 * time.Minute
	// tunnelRemovalTimeout is how long the deletion of the last RemoteNode
	// waits for the local nodes to remove the tunnel.
	tunnelRemovalTimeout = 2 * time.Minute
)

// RemoteNodeReconciler joins the machines described by RemoteNodes to the
// cluster the operator runs in.
type RemoteNodeReconciler struct {
	client.Client
	// APIReader reads without the cache.
	APIReader client.Reader
	Agents    remotenode.Agents
	// TunnelImage is the image with overlock-tunnel (the operator image).
	TunnelImage string

	// tunnelLock serializes changes of the shared tunnel configuration, while
	// the slow work on machines runs in parallel.
	tunnelLock sync.Mutex
}

// +kubebuilder:rbac:groups=overlock.app,resources=remotenodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=overlock.app,resources=remotenodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=overlock.app,resources=remotenodes/finalizers,verbs=update

// reasonError is an error with a reason for the Ready condition.
func reasonError(reason, format string, args ...any) error {
	return &remotenode.Error{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// Reconcile joins the machine of a RemoteNode and keeps it joined.
func (r *RemoteNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	rn := &v1alpha1.RemoteNode{}
	if err := r.Get(ctx, req.NamespacedName, rn); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rn.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, rn)
	}
	if controllerutil.AddFinalizer(rn, remoteNodeFinalizer) {
		if err := r.Update(ctx, rn); err != nil {
			return ctrl.Result{}, err
		}
	}

	ready, err := r.join(ctx, rn)
	if apierrors.IsConflict(err) {
		return ctrl.Result{Requeue: true}, nil
	}
	cond := metav1.Condition{Status: metav1.ConditionFalse, Reason: ReasonProgressing, Message: "waiting for the node to become ready"}
	result := ctrl.Result{RequeueAfter: joinInterval}
	switch {
	case err != nil:
		cond.Reason, cond.Message = ReasonFailed, err.Error()
		var reason *remotenode.Error
		if errors.As(err, &reason) {
			cond.Reason = reason.Reason
		}
		result.RequeueAfter = remoteNodeRetry
	case ready:
		cond = metav1.Condition{Status: metav1.ConditionTrue, Reason: ReasonAvailable, Message: "the node is ready"}
		result.RequeueAfter = remoteNodeInterval
	}
	log.FromContext(ctx).Info("Reconciled remote node", "ready", cond.Status, "reason", cond.Reason, "message", cond.Message)
	return r.setReady(ctx, rn, cond, result)
}

// setReady updates the Ready condition and returns result, or an immediate
// retry when rn changed meanwhile.
func (r *RemoteNodeReconciler) setReady(ctx context.Context, rn *v1alpha1.RemoteNode, cond metav1.Condition, result ctrl.Result) (ctrl.Result, error) {
	old := rn.Status.DeepCopy()
	cond.Type = v1alpha1.ConditionReady
	cond.ObservedGeneration = rn.Generation
	meta.SetStatusCondition(&rn.Status.Conditions, cond)
	rn.Status.ObservedGeneration = rn.Generation
	if !equality.Semantic.DeepEqual(old, &rn.Status) {
		if err := r.Status().Update(ctx, rn); apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		} else if err != nil {
			return ctrl.Result{}, err
		}
	}
	return result, nil
}

// join runs the agent on the machine and reports whether its node is ready.
func (r *RemoteNodeReconciler) join(ctx context.Context, rn *v1alpha1.RemoteNode) (bool, error) {
	if r.TunnelImage == "" {
		return false, fmt.Errorf("the operator image is unknown, cannot run the tunnel")
	}
	node := &corev1.Node{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: rn.Name}, node)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}
	exists := err == nil
	if exists && node.Labels[v1alpha1.LabelRemoteNode] != rn.Name {
		return false, reasonError(ReasonNameConflict, "the cluster already has another node named %s", rn.Name)
	}

	machine, err := r.machine(ctx, rn)
	if err != nil {
		return false, err
	}
	cn, err := r.network(ctx)
	if err != nil {
		return false, err
	}
	version := cn.gateway.Status.NodeInfo.KubeletVersion
	if !strings.Contains(version, "+k3s") {
		return false, reasonError(ReasonUnsupportedCluster, "remote nodes need a K3s cluster, this one runs %s", version)
	}
	config, err := r.assignTunnel(ctx, cn, rn)
	if err != nil {
		return false, err
	}
	token, err := r.joinToken(ctx, rn)
	if err != nil {
		return false, err
	}
	container, err := r.containerName(ctx, rn)
	if err != nil {
		return false, err
	}

	labels := map[string]string{}
	maps.Copy(labels, rn.Spec.Labels)
	labels[v1alpha1.LabelRemoteNode] = rn.Name

	ensureCtx, cancel := context.WithTimeout(ctx, ensureTimeout)
	defer cancel()
	hostKey, err := r.Agents.Ensure(ensureCtx, machine, remotenode.Agent{
		Container:   container,
		Node:        rn.Name,
		Image:       k3sImageRepository + ":" + strings.ReplaceAll(version, "+", "-"),
		TunnelImage: r.TunnelImage,
		Server:      cn.apiURL,
		Token:       token,
		CPU:         rn.Spec.CPU,
		Labels:      labels,
		Taints:      rn.Spec.Taints,
		Tunnel:      config,

		LocalRegistry: engine.LocalRegistryDomain(),
	}, func() error { return r.removeNodePassword(ctx, rn.Name) })
	if hostKey != "" && rn.Spec.HostKey == "" {
		rn.Status.HostKey = hostKey
	}
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	if err := r.applyNodeSettings(ctx, rn, node); err != nil {
		return false, err
	}
	return nodeReady(node), nil
}

// machine returns how to reach the machine of rn.
func (r *RemoteNodeReconciler) machine(ctx context.Context, rn *v1alpha1.RemoteNode) (remotenode.Machine, error) {
	m := remotenode.Machine{Host: rn.Spec.Host, Port: rn.Spec.Port, User: rn.Spec.User, HostKey: rn.Spec.HostKey}
	if m.HostKey == "" {
		m.HostKey = rn.Status.HostKey
	}
	if m.Port == 0 {
		m.Port = 22
	}
	if m.User == "" {
		m.User = "root"
	}
	ref := rn.Spec.SSHKeySecretRef
	if ref.Name == "" {
		ref.Name = v1alpha1.DefaultSSHSecretName
	}
	if ref.Key == "" {
		ref.Key = v1alpha1.DefaultSSHSecretKey
	}
	secret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: namespace.Namespace, Name: ref.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return m, reasonError(ReasonSecretNotFound, "the Secret %s/%s with the SSH key does not exist", namespace.Namespace, ref.Name)
		}
		return m, err
	}
	m.PrivateKey = secret.Data[ref.Key]
	if len(m.PrivateKey) == 0 {
		return m, reasonError(ReasonSecretNotFound, "the Secret %s/%s has no key %s", namespace.Namespace, ref.Name, ref.Key)
	}
	return m, nil
}

// assignTunnel gives rn a free address in the tunnel, configures the local
// end and returns the configuration of the remote end.
func (r *RemoteNodeReconciler) assignTunnel(ctx context.Context, cn *clusterNetwork, rn *v1alpha1.RemoteNode) (tunnel.Config, error) {
	r.tunnelLock.Lock()
	defer r.tunnelLock.Unlock()

	if rn.Status.Address == "" {
		list := &v1alpha1.RemoteNodeList{}
		if err := r.APIReader.List(ctx, list); err != nil {
			return tunnel.Config{}, err
		}
		address, err := freeAddress(list.Items)
		if err != nil {
			return tunnel.Config{}, err
		}
		rn.Status.Address = address
		if err := r.Status().Update(ctx, rn); err != nil {
			return tunnel.Config{}, err
		}
	}
	return r.reconcileTunnel(ctx, cn, rn)
}

func freeAddress(nodes []v1alpha1.RemoteNode) (string, error) {
	used := map[string]bool{tunnel.GatewayAddress: true}
	for _, n := range nodes {
		used[n.Status.Address] = true
	}
	_, subnet, err := net.ParseCIDR(tunnel.Subnet)
	if err != nil {
		return "", err
	}
	for i := byte(1); i < 255; i++ {
		ip := net.IPv4(subnet.IP[0], subnet.IP[1], subnet.IP[2], i).String()
		if !used[ip] {
			return ip, nil
		}
	}
	return "", fmt.Errorf("no free address in %s", tunnel.Subnet)
}

// tokenID returns the ID of the join token of rn.
func tokenID(rn *v1alpha1.RemoteNode) string {
	sum := sha256.Sum256([]byte(rn.UID))
	return hex.EncodeToString(sum[:])[:6]
}

func tokenSecretName(rn *v1alpha1.RemoteNode) string {
	return "bootstrap-token-" + tokenID(rn)
}

// joinToken returns the join token of rn: a bootstrap token that only allows
// joining agents and is revoked with the RemoteNode, unlike the server token.
// The hash of the cluster CA lets the agent verify the server.
func (r *RemoteNodeReconciler) joinToken(ctx context.Context, rn *v1alpha1.RemoteNode) (string, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tokenSecretName(rn), Namespace: metav1.NamespaceSystem}}
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(secret), secret)
	if client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if err != nil {
		random := make([]byte, 8)
		if _, err := rand.Read(random); err != nil {
			return "", err
		}
		secret.Labels = map[string]string{labelManagedBy: managedBy, v1alpha1.LabelRemoteNode: rn.Name}
		secret.Type = corev1.SecretTypeBootstrapToken
		secret.Data = map[string][]byte{
			"token-id":                       []byte(tokenID(rn)),
			"token-secret":                   []byte(hex.EncodeToString(random)),
			"description":                    []byte("Overlock remote node " + rn.Name),
			"usage-bootstrap-authentication": []byte("true"),
			"usage-bootstrap-signing":        []byte("true"),
			"auth-extra-groups":              []byte("system:bootstrappers:k3s:default-node-token"),
		}
		if err := r.Create(ctx, secret); err != nil {
			return "", fmt.Errorf("failed to create the join token: %w", err)
		}
	}

	ca := &corev1.ConfigMap{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: "kube-root-ca.crt"}, ca); err != nil {
		return "", fmt.Errorf("failed to get the cluster CA: %w", err)
	}
	return fmt.Sprintf("K10%x::%s.%s", sha256.Sum256([]byte(ca.Data["ca.crt"])), secret.Data["token-id"], secret.Data["token-secret"]), nil
}

// containerName is unique per cluster, so clusters can share a machine.
func (r *RemoteNodeReconciler) containerName(ctx context.Context, rn *v1alpha1.RemoteNode) (string, error) {
	ns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: metav1.NamespaceSystem}, ns); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(ns.UID))
	return fmt.Sprintf("overlock-%s-%s", hex.EncodeToString(sum[:])[:8], rn.Name), nil
}

// removeNodePassword makes K3s accept a new agent with the name of an earlier
// one, whose password it stores.
func (r *RemoteNodeReconciler) removeNodePassword(ctx context.Context, node string) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: node + ".node-password.k3s", Namespace: metav1.NamespaceSystem}}
	return client.IgnoreNotFound(r.Delete(ctx, secret))
}

// managedSettings are the labels and taints of a node set from a RemoteNode.
type managedSettings struct {
	Labels []string `json:"labels,omitempty"`
	// Taints are key:effect pairs.
	Taints []string `json:"taints,omitempty"`
}

func taintID(t corev1.Taint) string { return t.Key + ":" + string(t.Effect) }

// applyNodeSettings updates the labels and taints of the node, removing those
// set earlier and no longer specified.
func (r *RemoteNodeReconciler) applyNodeSettings(ctx context.Context, rn *v1alpha1.RemoteNode, node *corev1.Node) error {
	var previous, current managedSettings
	if v := node.Annotations[annotationManaged]; v != "" {
		if err := json.Unmarshal([]byte(v), &previous); err != nil {
			return fmt.Errorf("invalid annotation %s: %w", annotationManaged, err)
		}
	}
	old := node.DeepCopy()

	for _, k := range previous.Labels {
		if _, ok := rn.Spec.Labels[k]; !ok {
			delete(node.Labels, k)
		}
	}
	for k, v := range rn.Spec.Labels {
		if k != v1alpha1.LabelRemoteNode {
			node.Labels[k] = v
			current.Labels = append(current.Labels, k)
		}
	}
	slices.Sort(current.Labels)

	desired := map[string]bool{}
	for _, t := range rn.Spec.Taints {
		desired[taintID(t)] = true
		current.Taints = append(current.Taints, taintID(t))
	}
	slices.Sort(current.Taints)
	var taints []corev1.Taint
	for _, t := range node.Spec.Taints {
		if !desired[taintID(t)] && !slices.Contains(previous.Taints, taintID(t)) {
			taints = append(taints, t)
		}
	}
	for _, t := range rn.Spec.Taints {
		// Keep the time the taint was added.
		for _, existing := range node.Spec.Taints {
			if taintID(existing) == taintID(t) && existing.Value == t.Value {
				t = existing
			}
		}
		taints = append(taints, t)
	}
	node.Spec.Taints = taints

	managed, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[annotationManaged] = string(managed)
	if equality.Semantic.DeepEqual(old, node) {
		return nil
	}
	return r.Patch(ctx, node, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
}

// finalize removes the node from the cluster and the agent from the machine.
// The machine comes last, so only that is left behind when the finalizer of a
// RemoteNode with a lost machine is removed by hand.
func (r *RemoteNodeReconciler) finalize(ctx context.Context, rn *v1alpha1.RemoteNode) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(rn, remoteNodeFinalizer) {
		return ctrl.Result{}, nil
	}
	done, err := r.leave(ctx, rn)
	if err != nil || !done {
		cond := metav1.Condition{Status: metav1.ConditionFalse, Reason: ReasonDeleting, Message: "waiting for the tunnel to be removed"}
		result := ctrl.Result{RequeueAfter: 2 * time.Second}
		if err != nil {
			cond.Message = err.Error()
			result.RequeueAfter = remoteNodeRetry
		}
		return r.setReady(ctx, rn, cond, result)
	}
	controllerutil.RemoveFinalizer(rn, remoteNodeFinalizer)
	return ctrl.Result{}, r.Update(ctx, rn)
}

func (r *RemoteNodeReconciler) leave(ctx context.Context, rn *v1alpha1.RemoteNode) (bool, error) {
	if err := r.removeNode(ctx, rn); err != nil {
		return false, err
	}
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tokenSecretName(rn), Namespace: metav1.NamespaceSystem}}
	if err := client.IgnoreNotFound(r.Delete(ctx, token)); err != nil {
		return false, err
	}

	// Without a known host key, the operator never reached the machine.
	if rn.Status.HostKey != "" || (rn.Spec.HostKey != "" && rn.Status.Address != "") {
		machine, err := r.machine(ctx, rn)
		if err != nil {
			return false, err
		}
		container, err := r.containerName(ctx, rn)
		if err != nil {
			return false, err
		}
		removeCtx, cancel := context.WithTimeout(ctx, tunnelRemovalTimeout)
		defer cancel()
		if err := r.Agents.Remove(removeCtx, machine, container); err != nil {
			return false, fmt.Errorf("failed to remove the agent from %s: %w", rn.Spec.Host, err)
		}
	}

	r.tunnelLock.Lock()
	defer r.tunnelLock.Unlock()
	cn, err := r.network(ctx)
	if err != nil {
		return false, err
	}
	if _, err := r.reconcileTunnel(ctx, cn, rn); err != nil {
		return false, err
	}
	removed, err := r.removeTunnel(ctx)
	if err != nil {
		return false, err
	}
	return removed || time.Since(rn.DeletionTimestamp.Time) > tunnelRemovalTimeout, nil
}

// removeNode drains the Kubernetes node of rn and deletes it.
func (r *RemoteNodeReconciler) removeNode(ctx context.Context, rn *v1alpha1.RemoteNode) error {
	node := &corev1.Node{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: rn.Name}, node); err != nil {
		return client.IgnoreNotFound(err)
	}
	if node.Labels[v1alpha1.LabelRemoteNode] != rn.Name {
		return nil
	}
	if !node.Spec.Unschedulable {
		old := node.DeepCopy()
		node.Spec.Unschedulable = true
		if err := r.Patch(ctx, node, client.MergeFrom(old)); err != nil {
			return fmt.Errorf("failed to cordon the node: %w", err)
		}
	}

	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods); err != nil {
		return fmt.Errorf("failed to list pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if owner := metav1.GetControllerOf(pod); pod.Spec.NodeName != rn.Name || (owner != nil && owner.Kind == "DaemonSet") {
			continue
		}
		eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}}
		if err := r.SubResource("eviction").Create(ctx, pod, eviction); client.IgnoreNotFound(err) != nil {
			// Pods that must not be evicted are stopped with the node.
			log.FromContext(ctx).Info("Cannot evict pod", "pod", client.ObjectKeyFromObject(pod), "error", err.Error())
		}
	}
	if err := client.IgnoreNotFound(r.Delete(ctx, node)); err != nil {
		return fmt.Errorf("failed to delete the node: %w", err)
	}
	return r.removeNodePassword(ctx, rn.Name)
}

// SetupWithManager registers the reconciler with the manager. Nodes are
// watched to repair remote nodes when they or the local nodes change.
func (r *RemoteNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.RemoteNode{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.remoteNodesOf), builder.WithPredicates(nodeChanged())).
		WithOptions(controller.Options{MaxConcurrentReconciles: remoteNodeWorkers}).
		Complete(r)
}

// remoteNodesOf returns the RemoteNode of a remote node, and all of them for a
// local node, whose address is part of their configuration.
func (r *RemoteNodeReconciler) remoteNodesOf(ctx context.Context, obj client.Object) []ctrl.Request {
	if name := obj.GetLabels()[v1alpha1.LabelRemoteNode]; name != "" {
		return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	}
	list := &v1alpha1.RemoteNodeList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "failed to list remote nodes")
		return nil
	}
	var requests []ctrl.Request
	for _, n := range list.Items {
		requests = append(requests, ctrl.Request{NamespacedName: types.NamespacedName{Name: n.Name}})
	}
	return requests
}

// nodeChanged ignores the frequent heartbeats of nodes.
func nodeChanged() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		a, okA := e.ObjectOld.(*corev1.Node)
		b, okB := e.ObjectNew.(*corev1.Node)
		if !okA || !okB {
			return false
		}
		return nodeReady(a) != nodeReady(b) || nodeAddress(a) != nodeAddress(b) ||
			a.Status.NodeInfo.KubeletVersion != b.Status.NodeInfo.KubeletVersion ||
			!maps.Equal(a.Labels, b.Labels) || !equality.Semantic.DeepEqual(a.Spec.Taints, b.Spec.Taints)
	}}
}
