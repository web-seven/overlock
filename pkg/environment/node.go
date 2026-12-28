package environment

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	docker "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/web-seven/overlock/internal/nodeimage"

	"github.com/web-seven/overlock/api/v1alpha1"
)

const (
	scopeLabel  = "overlock.app/scope"
	nodeLabel   = "overlock.app/node"
	scopeEngine = "engine"
	scopeEffect = "NoSchedule"
)

// formatTaint converts a user-provided "key:value" taint to K8s format "key=value:NoSchedule".
func formatTaint(taint string) string {
	taint = strings.Trim(taint, `"'`)
	parts := strings.SplitN(taint, ":", 2)
	if len(parts) == 2 {
		return fmt.Sprintf("%s=%s:%s", parts[0], parts[1], scopeEffect)
	}
	return fmt.Sprintf("%s:%s", taint, scopeEffect)
}

// formatLabel converts a user-provided "key:value" taint to a K8s label "key=value".
func formatLabel(taint string) string {
	taint = strings.Trim(taint, `"'`)
	parts := strings.SplitN(taint, ":", 2)
	if len(parts) == 2 {
		return fmt.Sprintf("%s=%s", parts[0], parts[1])
	}
	return taint
}

// nodeContainerName returns the Docker container name for an agent node.
// Pattern: <k3s-docker-prefix><environment>-<nodeName>
func (e *Environment) nodeContainerName(nodeName string) string {
	return k3sDockerContainerPrefix + e.name + "-" + nodeName
}

// NodeSpec declares a node to create as part of an environment, equivalent to
// an "overlock env node create" invocation. It is settable via the Overlock
// configuration file (nodes:) and only meaningful for engines that support
// multi-node topologies (currently k3s-docker).
type NodeSpec struct {
	Name   string   `yaml:"name"`
	Host   string   `yaml:"host,omitempty"`
	User   string   `yaml:"user,omitempty"`
	Port   int      `yaml:"port,omitempty"`
	Key    string   `yaml:"key,omitempty"`
	Scopes []string `yaml:"scopes,omitempty"`
	Taints []string `yaml:"taints,omitempty"`
	Cpu    string   `yaml:"cpu,omitempty"`
	Mount  []string `yaml:"mount,omitempty"`
	// TunnelPort is the UDP port of the tunnel on the remote host.
	TunnelPort int `yaml:"tunnel_port,omitempty"`
}

// CreateNodeFromSpec creates the local node described by spec, applying its
// CPU limit and mounts before delegating to CreateNode.
func (e *Environment) CreateNodeFromSpec(ctx context.Context, spec NodeSpec, logger *zap.SugaredLogger) error {
	if spec.Name == "" {
		return fmt.Errorf("node configuration requires a name")
	}
	for _, m := range spec.Mount {
		if len(strings.SplitN(m, ":", 2)) != 2 {
			return fmt.Errorf("invalid mount format %q for node %q, expected host:container", m, spec.Name)
		}
	}
	e.mounts = spec.Mount
	e.cpu = spec.Cpu

	if err := e.CreateNode(ctx, spec.Name, spec.Scopes, spec.Taints, logger); err != nil {
		return fmt.Errorf("failed to create node %q: %w", spec.Name, err)
	}
	return nil
}

// CreateNode creates a new K3s agent node as a Docker container that joins the
// existing K3s server for this environment. Only supported for the k3s-docker engine.
func (e *Environment) CreateNode(ctx context.Context, nodeName string, scopes []string, taints []string, logger *zap.SugaredLogger) error {
	if e.engine != "k3s-docker" {
		return fmt.Errorf("node management is only supported for the k3s-docker engine, got %q", e.engine)
	}

	dockerClient, err := docker.NewClientWithOpts(docker.FromEnv, docker.WithAPIVersionNegotiation())
	if err != nil {
		return fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer func() {
		if cerr := dockerClient.Close(); cerr != nil {
			logger.Warnf("Failed to close Docker client: %v", cerr)
		}
	}()

	// Find the server container.
	serverContainerName := e.k3sDockerContainerName()
	serverContainer, err := e.findK3sDockerContainer(ctx, dockerClient, serverContainerName)
	if err != nil {
		return err
	}
	if serverContainer == nil {
		return fmt.Errorf("server container %q not found; make sure the environment exists and is running", serverContainerName)
	}

	// Agent nodes must run the same k3s version as the server, so reuse the
	// server container's image. Fall back to the configured image when Docker
	// reports an image digest instead of a tag (e.g. the original tag was removed).
	nodeImage := serverContainer.Image
	if nodeImage == "" || strings.HasPrefix(nodeImage, "sha256:") {
		nodeImage, err = e.k3sImage()
		if err != nil {
			return err
		}
	}

	// Retrieve the K3s node join token from the server container.
	token, err := e.getK3sToken(ctx, dockerClient, serverContainer.ID)
	if err != nil {
		return fmt.Errorf("failed to get K3s token: %w", err)
	}

	contextName := e.K3sDockerContextName()
	restConfig, err := config.GetConfigWithContext(contextName)
	if err != nil {
		return fmt.Errorf("failed to get kubeconfig for environment %q: %w", e.name, err)
	}
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	// If a node with this name already exists, skip creation gracefully.
	existingNode, _ := findNodeByLabel(ctx, kubeClient, nodeName)
	if existingNode != "" {
		logger.Infof("Node %q already exists. Skipping creation.", nodeName)
		return nil
	}

	k3sNodeName := e.name + "-" + nodeName
	agentContainerName := e.nodeContainerName(nodeName)

	// Clear any stale K3s node-password secret from a previous incarnation.
	// Why: re-creating a node container wipes /etc/rancher/node/password (it lives
	// on the container's writable layer, not the data volume), so the new agent
	// generates a fresh password. The server still holds the old one in a Secret
	// and rejects the registration ("Node password rejected, duplicate hostname").
	if err := clearNodePasswordSecret(ctx, kubeClient, k3sNodeName, logger); err != nil {
		logger.Warnf("Failed to clear stale node-password secret for %q: %v", k3sNodeName, err)
	}

	if err := e.createLocalNode(ctx, dockerClient, nodeImage, agentContainerName, k3sNodeName, nodeName, token, scopes, taints, logger); err != nil {
		return err
	}

	// Discover the node by the overlock.app/node label.
	actualNodeName, err := e.waitForNodeReadyByLabel(ctx, kubeClient, nodeName, logger)
	if err != nil {
		return err
	}

	// Apply role labels matching scopes (cannot be set via --node-labels
	// because node-role.kubernetes.io is a protected namespace on the kubelet).
	if err := labelNodeRoles(ctx, kubeClient, actualNodeName, scopes); err != nil {
		logger.Warnf("Failed to label node %q with roles: %v", actualNodeName, err)
	}

	// Find and delete previous nodes that had the same scope.
	e.replaceScopedNodes(ctx, kubeClient, scopes, actualNodeName, logger)

	logger.Infof("Node %q created successfully.", nodeName)
	return nil
}

// replaceScopedNodes finds and deletes previous nodes that had the same scope.
// The new node already has scope labels/taints via K3s agent flags,
// so pods migrate automatically via label selectors. Remote nodes are managed
// by the operator and stay.
func (e *Environment) replaceScopedNodes(ctx context.Context, kubeClient *kubernetes.Clientset, scopes []string, actualNodeName string, logger *zap.SugaredLogger) {
	for _, scope := range scopes {
		oldNodes, err := findNodesWithScope(ctx, kubeClient, scope)
		if err != nil {
			continue
		}
		for i := range oldNodes {
			oldNode := &oldNodes[i]
			if oldNode.Name == actualNodeName || oldNode.Labels[v1alpha1.LabelRemoteNode] != "" {
				continue
			}
			logger.Debugf("Replacing old %s-scoped node %q...", scope, oldNode.Name)

			if err := e.deleteNodeByName(ctx, kubeClient, oldNode.Name, logger); err != nil {
				logger.Warnf("Failed to delete old node %q from cluster: %v", oldNode.Name, err)
			}
			if err := clearNodePasswordSecret(ctx, kubeClient, oldNode.Name, logger); err != nil {
				logger.Warnf("Failed to clear node-password secret for %q: %v", oldNode.Name, err)
			}

			oldShortName := oldNode.Labels[nodeLabel]
			if oldShortName == "" {
				oldShortName = strings.TrimPrefix(oldNode.Name, e.name+"-")
			}
			agentContainer := e.nodeContainerName(oldShortName)
			if err := e.deleteLocalNode(ctx, agentContainer, logger); err != nil {
				logger.Warnf("Failed to delete local container %q: %v", agentContainer, err)
			}
		}
	}
}

// createLocalNode creates a K3s agent container on the local Docker daemon
// using the environment's Docker bridge network.
func (e *Environment) createLocalNode(ctx context.Context, dockerClient *docker.Client, image, agentContainerName, k3sNodeName, nodeName, token string, scopes []string, taints []string, logger *zap.SugaredLogger) error {
	// Remove existing container so a fresh node is always created.
	existing, err := e.findK3sDockerContainer(ctx, dockerClient, agentContainerName)
	if err != nil {
		return err
	}
	if existing != nil {
		logger.Debugf("Removing existing node container %q to create a fresh node.", agentContainerName)
		timeout := 10
		if err := dockerClient.ContainerStop(ctx, existing.ID, container.StopOptions{Timeout: &timeout}); err != nil {
			logger.Warnf("Failed to stop existing node container: %v", err)
		}
		if err := dockerClient.ContainerRemove(ctx, existing.ID, types.ContainerRemoveOptions{Force: true}); err != nil {
			return fmt.Errorf("failed to remove existing node container: %w", err)
		}
		volumeName := agentContainerName + "-data"
		if err := dockerClient.VolumeRemove(ctx, volumeName, true); err != nil {
			logger.Warnf("Failed to remove volume %s: %v", volumeName, err)
		}
	}

	addrs := computeEnvNetAddrs(e.name)

	agentCmd := []string{"agent",
		"--node-name", k3sNodeName,
		"--node-label", fmt.Sprintf("%s=%s", nodeLabel, nodeName),
		"--flannel-iface", "eth0",
	}
	for _, scope := range scopes {
		agentCmd = append(agentCmd, "--node-label", fmt.Sprintf("%s=%s", scopeLabel, scope))
	}
	for _, taint := range taints {
		agentCmd = append(agentCmd, "--node-taint", formatTaint(taint))
		agentCmd = append(agentCmd, "--node-label", formatLabel(taint))
	}

	// Use a named volume for the K3s data directory to avoid the
	// overlayfs-on-overlayfs problem that crashes containerd.
	volumeName := agentContainerName + "-data"

	containerConfig := &container.Config{
		Image:    image,
		Hostname: k3sNodeName,
		Cmd:      agentCmd,
		Env: []string{
			fmt.Sprintf("K3S_URL=https://%s:6443", addrs.serverIP),
			fmt.Sprintf("K3S_TOKEN=%s", token),
		},
		Labels: map[string]string{
			"app.kubernetes.io/managed-by": "overlock",
		},
	}

	nanoCPUs, err := parseCPU(e.cpu)
	if err != nil {
		return fmt.Errorf("invalid --cpu value: %w", err)
	}

	hostConfig := &container.HostConfig{
		Privileged: true,
		Binds: []string{
			"/lib/modules:/lib/modules:ro",
			volumeName + ":/var/lib/rancher/k3s",
			// Shared by the local nodes; K3s imports archives the CLI writes
			// there (see nodeimage.Import).
			nodeimage.VolumeName(e.name) + ":" + nodeimage.ImagesDir,
		},
		Tmpfs: map[string]string{
			"/run":     "",
			"/var/run": "",
		},
		Resources: container.Resources{
			NanoCPUs: nanoCPUs,
		},
	}
	hostConfig.Binds = append(hostConfig.Binds, e.mounts...)

	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			e.envNetworkName(): {},
		},
	}

	// Pull the image (likely already cached from environment creation).
	logger.Debugf("Pulling image %s...", image)
	pullReader, err := dockerClient.ImagePull(ctx, image, types.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull image %s: %w", image, err)
	}
	if _, err := io.Copy(io.Discard, pullReader); err != nil {
		logger.Warnf("Failed to drain pull reader: %v", err)
	}
	if err := pullReader.Close(); err != nil {
		logger.Warnf("Failed to close pull reader: %v", err)
	}

	resp, err := dockerClient.ContainerCreate(ctx, containerConfig, hostConfig, netCfg, nil, agentContainerName)
	if err != nil {
		return fmt.Errorf("failed to create node container: %w", err)
	}

	if err := dockerClient.ContainerStart(ctx, resp.ID, types.ContainerStartOptions{}); err != nil {
		if rerr := dockerClient.ContainerRemove(ctx, resp.ID, types.ContainerRemoveOptions{Force: true}); rerr != nil {
			logger.Warnf("Failed to remove container after start failure: %v", rerr)
		}
		return fmt.Errorf("failed to start node container: %w", err)
	}

	if err := applyMSSClamping(ctx, dockerClient, resp.ID); err != nil {
		logger.Warnf("Failed to apply MSS clamping on node %q: %v", agentContainerName, err)
	}

	logger.Debugf("Node container %q started, waiting for node to join the cluster...", agentContainerName)
	return nil
}

// DeleteNode drains a local node and removes its K3s agent container. Only
// supported for the k3s-docker engine.
func (e *Environment) DeleteNode(ctx context.Context, nodeName string, logger *zap.SugaredLogger) error {
	if e.engine != "k3s-docker" {
		return fmt.Errorf("node management is only supported for the k3s-docker engine, got %q", e.engine)
	}

	// Drain and delete the Kubernetes node before removing the container.
	// Find the actual node name by label since --with-node-id appends a random suffix.
	contextName := e.K3sDockerContextName()
	restConfig, err := config.GetConfigWithContext(contextName)
	if err != nil {
		logger.Warnf("Failed to get kubeconfig, skipping node drain: %v", err)
	} else {
		kubeClient, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			logger.Warnf("Failed to create Kubernetes client, skipping node drain: %v", err)
		} else {
			actualName, err := findNodeByLabel(ctx, kubeClient, nodeName)
			if err != nil {
				logger.Warnf("Failed to find node with label %s=%s: %v", nodeLabel, nodeName, err)
			} else {
				if err := e.drainNode(ctx, kubeClient, actualName, logger); err != nil {
					logger.Warnf("Failed to drain node %q: %v", actualName, err)
				}
				if err := kubeClient.CoreV1().Nodes().Delete(ctx, actualName, metav1.DeleteOptions{}); err != nil {
					logger.Warnf("Failed to delete node %q from cluster: %v", actualName, err)
				} else {
					logger.Debugf("Node %q removed from cluster.", actualName)
				}
				if err := clearNodePasswordSecret(ctx, kubeClient, actualName, logger); err != nil {
					logger.Warnf("Failed to clear node-password secret for %q: %v", actualName, err)
				}
			}
		}
	}

	return e.deleteLocalNode(ctx, e.nodeContainerName(nodeName), logger)
}

// deleteLocalNode stops and removes a node container from the local Docker daemon.
func (e *Environment) deleteLocalNode(ctx context.Context, agentContainerName string, logger *zap.SugaredLogger) error {
	dockerClient, err := docker.NewClientWithOpts(docker.FromEnv, docker.WithAPIVersionNegotiation())
	if err != nil {
		return fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer func() {
		if cerr := dockerClient.Close(); cerr != nil {
			logger.Warnf("Failed to close Docker client: %v", cerr)
		}
	}()

	c, err := e.findK3sDockerContainer(ctx, dockerClient, agentContainerName)
	if err != nil {
		return err
	}
	if c == nil {
		logger.Debugf("Node container %q not found, nothing to delete.", agentContainerName)
		return nil
	}

	timeout := 10
	if err := dockerClient.ContainerStop(ctx, c.ID, container.StopOptions{Timeout: &timeout}); err != nil {
		logger.Warnf("Failed to stop node container %s: %v", c.ID, err)
	}
	if err := dockerClient.ContainerRemove(ctx, c.ID, types.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("failed to remove node container: %w", err)
	}

	// Remove the named volume used for the K3s data directory.
	volumeName := agentContainerName + "-data"
	if err := dockerClient.VolumeRemove(ctx, volumeName, true); err != nil {
		logger.Warnf("Failed to remove volume %s: %v", volumeName, err)
	}

	logger.Debugf("Node container %q deleted successfully.", agentContainerName)
	return nil
}

// drainNode cordons the node and evicts all pods before deletion.
func (e *Environment) drainNode(ctx context.Context, kubeClient *kubernetes.Clientset, nodeName string, logger *zap.SugaredLogger) error {
	// Cordon the node.
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get node %q: %w", nodeName, err)
	}
	node.Spec.Unschedulable = true
	if _, err := kubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("failed to cordon node %q: %w", nodeName, err)
	}
	logger.Debugf("Node %q cordoned.", nodeName)

	// List pods on the node.
	podList, err := kubeClient.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": nodeName}).String(),
	})
	if err != nil {
		return fmt.Errorf("failed to list pods on node %q: %w", nodeName, err)
	}

	// Evict non-DaemonSet pods.
	skipped := 0
	for i := range podList.Items {
		pod := &podList.Items[i]
		if isDaemonSetPod(pod) {
			continue
		}
		eviction := &policyv1.Eviction{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pod.Name,
				Namespace: pod.Namespace,
			},
		}
		if err := kubeClient.CoreV1().Pods(pod.Namespace).EvictV1(ctx, eviction); err != nil {
			logger.Debugf("Could not evict pod %s/%s (skipping): %v", pod.Namespace, pod.Name, err)
			skipped++
		}
	}
	if skipped > 0 {
		logger.Infof("Node %q drain: %d pod(s) could not be evicted and were skipped.", nodeName, skipped)
	}
	logger.Debugf("Node %q drained.", nodeName)
	return nil
}

// isDaemonSetPod returns true if the pod is owned by a DaemonSet.
func isDaemonSetPod(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// findNodesWithScope returns all nodes that have the given scope label.
func findNodesWithScope(ctx context.Context, kubeClient *kubernetes.Clientset, scope string) ([]corev1.Node, error) {
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", scopeLabel, scope),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list nodes with scope %q: %w", scope, err)
	}
	return nodes.Items, nil
}

// getK3sToken reads the K3s node join token from inside the server container.
func (e *Environment) getK3sToken(ctx context.Context, dockerClient *docker.Client, containerID string) (string, error) {
	execID, err := dockerClient.ContainerExecCreate(ctx, containerID, types.ExecConfig{
		Cmd:          []string{"cat", "/var/lib/rancher/k3s/server/node-token"},
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", fmt.Errorf("failed to create exec: %w", err)
	}

	attachResp, err := dockerClient.ContainerExecAttach(ctx, execID.ID, types.ExecStartCheck{})
	if err != nil {
		return "", fmt.Errorf("failed to attach to exec: %w", err)
	}
	defer attachResp.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attachResp.Reader); err != nil {
		return "", fmt.Errorf("failed to read exec output: %w", err)
	}

	token := strings.TrimSpace(stdout.String())
	if token == "" {
		return "", fmt.Errorf("K3s token is empty; server may not be fully initialised yet")
	}
	return token, nil
}

// waitForNodeReadyByLabel polls the Kubernetes API until a node with the
// overlock.app/node=<nodeName> label appears and has the Ready condition.
// Returns the actual Kubernetes node name (which includes the random suffix).
func (e *Environment) waitForNodeReadyByLabel(ctx context.Context, kubeClient *kubernetes.Clientset, nodeName string, logger *zap.SugaredLogger) (string, error) {
	labelSelector := fmt.Sprintf("%s=%s", nodeLabel, nodeName)
	timeoutTimer := time.NewTimer(k3sReadinessTimeout)
	defer timeoutTimer.Stop()
	ticker := time.NewTicker(k3sReadinessPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("context cancelled while waiting for node: %w", ctx.Err())
		case <-timeoutTimer.C:
			return "", fmt.Errorf("timeout waiting for node with label %s to become ready after %s", labelSelector, k3sReadinessTimeout)
		case <-ticker.C:
			nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{
				LabelSelector: labelSelector,
			})
			if err != nil || len(nodes.Items) == 0 {
				logger.Debugf("Waiting for node with label %s to appear...", labelSelector)
				continue
			}
			node := &nodes.Items[0]
			for _, cond := range node.Status.Conditions {
				if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
					logger.Debugf("Node %q is ready.", node.Name)
					return node.Name, nil
				}
			}
			logger.Debugf("Waiting for node %q to be ready...", node.Name)
		}
	}
}

// clearNodePasswordSecret deletes the K3s node-password Secret for the given
// node name. K3s stores per-node join passwords as Secrets named
// "<nodename>.node-password.k3s" in kube-system; if a stale entry remains
// after a node container is recreated, the agent's new password is rejected.
// Missing secrets are not an error.
func clearNodePasswordSecret(ctx context.Context, kubeClient *kubernetes.Clientset, nodeName string, logger *zap.SugaredLogger) error {
	secretName := nodeName + ".node-password.k3s"
	err := kubeClient.CoreV1().Secrets("kube-system").Delete(ctx, secretName, metav1.DeleteOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	logger.Debugf("Cleared stale node-password secret %q.", secretName)
	return nil
}

// findNodeByLabel returns the actual Kubernetes node name for a node with
// the overlock.app/node=<nodeName> label.
func findNodeByLabel(ctx context.Context, kubeClient *kubernetes.Clientset, nodeName string) (string, error) {
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("%s=%s", nodeLabel, nodeName),
	})
	if err != nil {
		return "", fmt.Errorf("failed to list nodes with label %s=%s: %w", nodeLabel, nodeName, err)
	}
	if len(nodes.Items) == 0 {
		return "", fmt.Errorf("no node found with label %s=%s", nodeLabel, nodeName)
	}
	return nodes.Items[0].Name, nil
}

// labelNodeRoles adds node-role.kubernetes.io/<scope> labels to a node.
func labelNodeRoles(ctx context.Context, kubeClient *kubernetes.Clientset, nodeName string, scopes []string) error {
	if len(scopes) == 0 {
		return nil
	}
	// Use a merge patch rather than Get+Update: k3s and the kubelet keep
	// updating a freshly joined node, so an Update races and fails with a
	// resourceVersion conflict.
	labels := make(map[string]string, len(scopes))
	for _, scope := range scopes {
		labels[fmt.Sprintf("node-role.kubernetes.io/%s", scope)] = ""
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": labels}})
	if err != nil {
		return err
	}
	_, err = kubeClient.CoreV1().Nodes().Patch(ctx, nodeName, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// deleteNodeByName drains and deletes a Kubernetes node by its actual name.
func (e *Environment) deleteNodeByName(ctx context.Context, kubeClient *kubernetes.Clientset, actualName string, logger *zap.SugaredLogger) error {
	if err := e.drainNode(ctx, kubeClient, actualName, logger); err != nil {
		logger.Warnf("Failed to drain node %q: %v", actualName, err)
	}
	if err := kubeClient.CoreV1().Nodes().Delete(ctx, actualName, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("failed to delete node %q from cluster: %w", actualName, err)
	}
	logger.Debugf("Node %q removed from cluster.", actualName)
	return nil
}
