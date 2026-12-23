package environment

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/yaml"

	"github.com/web-seven/overlock/api/v1alpha1"
	"github.com/web-seven/overlock/internal/bootstrap"
	"github.com/web-seven/overlock/internal/namespace"
)

const (
	remoteNodePollInterval  = 2 * time.Second
	remoteNodeDeleteTimeout = 3 * time.Minute
)

// remoteNode converts spec to the RemoteNode resource the operator joins to
// the cluster. Its SSH key is expected in the Secret "<name>-ssh".
func remoteNode(spec NodeSpec) (*v1alpha1.RemoteNode, error) {
	if spec.Name == "" {
		return nil, fmt.Errorf("node configuration requires a name")
	}
	if spec.Host == "" || spec.User == "" || spec.Port == 0 {
		return nil, fmt.Errorf("remote node %q requires a host, user and port", spec.Name)
	}
	if len(spec.Mount) > 0 {
		return nil, fmt.Errorf("node %q: mount is only supported for local nodes", spec.Name)
	}

	labels := map[string]string{}
	for _, scope := range spec.Scopes {
		labels[scopeLabel] = scope
		labels["node-role.kubernetes.io/"+scope] = ""
	}
	var taints []corev1.Taint
	for _, taint := range spec.Taints {
		key, value, _ := strings.Cut(strings.Trim(taint, `"'`), ":")
		labels[key] = value
		taints = append(taints, corev1.Taint{Key: key, Value: value, Effect: scopeEffect})
	}
	return &v1alpha1.RemoteNode{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: v1alpha1.RemoteNodeKind},
		ObjectMeta: metav1.ObjectMeta{Name: spec.Name},
		Spec: v1alpha1.RemoteNodeSpec{
			Host:            spec.Host,
			User:            spec.User,
			Port:            int32(spec.Port),
			SSHKeySecretRef: v1alpha1.SecretKeyRef{Name: spec.Name + "-ssh", Key: v1alpha1.DefaultSSHSecretKey},
			TunnelPort:      int32(spec.TunnelPort),
			CPU:             spec.Cpu,
			Labels:          labels,
			Taints:          taints,
		},
	}, nil
}

// remoteNodeObject returns rn without empty status and server managed fields.
func remoteNodeObject(rn *v1alpha1.RemoteNode) (map[string]any, error) {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(rn)
	if err != nil {
		return nil, err
	}
	delete(obj, "status")
	if m, ok := obj["metadata"].(map[string]any); ok {
		delete(m, "creationTimestamp")
	}
	return obj, nil
}

// RemoteNodeManifest returns the RemoteNode resource of spec as YAML. The
// Secret with the SSH key is not part of it.
func RemoteNodeManifest(spec NodeSpec) ([]byte, error) {
	rn, err := remoteNode(spec)
	if err != nil {
		return nil, err
	}
	obj, err := remoteNodeObject(rn)
	if err != nil {
		return nil, err
	}
	return yaml.Marshal(obj)
}

// CreateRemoteNode submits the RemoteNode of spec to the operator of the
// cluster in contextName and waits until it is ready, unless wait is zero.
func CreateRemoteNode(ctx context.Context, contextName string, spec NodeSpec, timeout time.Duration, logger *zap.SugaredLogger) error {
	c, err := contextClient(contextName)
	if err != nil {
		return err
	}
	if err := applyRemoteNode(ctx, c, spec, logger); err != nil {
		return err
	}
	if timeout <= 0 {
		logger.Infof("Not waiting for readiness; check it with: kubectl get remotenode %s", spec.Name)
		return nil
	}
	return waitRemoteNode(ctx, c, spec.Name, timeout, logger)
}

// applyRemoteNode applies the RemoteNode of spec and a Secret with its SSH
// key, which is deleted together with the RemoteNode.
func applyRemoteNode(ctx context.Context, c client.Client, spec NodeSpec, logger *zap.SugaredLogger) error {
	rn, err := remoteNode(spec)
	if err != nil {
		return err
	}
	key, err := readSSHKey(spec.Key)
	if err != nil {
		return fmt.Errorf("node %q: %w", spec.Name, err)
	}

	obj, err := remoteNodeObject(rn)
	if err != nil {
		return err
	}

	err = c.Get(ctx, types.NamespacedName{Name: spec.Name}, &v1alpha1.RemoteNode{})
	if meta.IsNoMatchError(err) {
		return fmt.Errorf("the cluster has no Overlock operator that supports remote nodes; run \"overlock env upgrade\" or update the Overlock K3s image: %w", err)
	}
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to get remote node %s: %w", spec.Name, err)
	}

	// The key comes first, so the operator finds it. Its owner is only known
	// once the RemoteNode exists.
	if err := applySSHKey(ctx, c, spec.Name, key, nil); err != nil {
		return err
	}
	if err := apply(ctx, c, obj); err != nil {
		return fmt.Errorf("failed to apply remote node %s: %w", spec.Name, err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: spec.Name}, rn); err != nil {
		return fmt.Errorf("failed to get remote node %s: %w", spec.Name, err)
	}
	owner := metav1.OwnerReference{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: v1alpha1.RemoteNodeKind, Name: rn.Name, UID: rn.UID,
	}
	if err := applySSHKey(ctx, c, spec.Name, key, []metav1.OwnerReference{owner}); err != nil {
		return err
	}
	logger.Infof("Remote node '%s' submitted", spec.Name)
	return nil
}

// applySSHKey stores the SSH key of a remote node in the Secret "<node>-ssh".
func applySSHKey(ctx context.Context, c client.Client, node string, key []byte, owners []metav1.OwnerReference) error {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            node + "-ssh",
			Namespace:       namespace.Namespace,
			Labels:          map[string]string{"app.kubernetes.io/managed-by": "overlock"},
			OwnerReferences: owners,
		},
		Type: corev1.SecretTypeSSHAuth,
		Data: map[string][]byte{v1alpha1.DefaultSSHSecretKey: key},
	})
	if err != nil {
		return err
	}
	if err := apply(ctx, c, obj); err != nil {
		return fmt.Errorf("failed to store the SSH key of %s: %w", node, err)
	}
	return nil
}

func apply(ctx context.Context, c client.Client, obj map[string]any) error {
	return c.Patch(ctx, &unstructured.Unstructured{Object: obj}, client.Apply, client.FieldOwner(bootstrap.FieldOwner), client.ForceOwnership)
}

// readSSHKey reads a private key file; "~/" is the home directory.
func readSSHKey(path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("an SSH private key is required")
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to determine home directory: %w", err)
		}
		path = filepath.Join(home, rest)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read SSH key: %w", err)
	}
	return key, nil
}

// waitRemoteNode waits until the operator reports the node as ready, logging
// what it waits for.
func waitRemoteNode(ctx context.Context, c client.Client, name string, timeout time.Duration, logger *zap.SugaredLogger) error {
	reported := ""
	err := wait.PollUntilContextTimeout(ctx, remoteNodePollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		rn := &v1alpha1.RemoteNode{}
		if err := c.Get(ctx, types.NamespacedName{Name: name}, rn); apierrors.IsNotFound(err) {
			return false, fmt.Errorf("remote node %s was deleted", name)
		} else if err != nil {
			// The API server may be restarting, or the timeout is close.
			logger.Debugf("Failed to get remote node %s: %v", name, err)
			return false, nil
		}
		cond := meta.FindStatusCondition(rn.Status.Conditions, v1alpha1.ConditionReady)
		if cond == nil || cond.ObservedGeneration < rn.Generation {
			return false, nil
		}
		if cond.Status == metav1.ConditionTrue {
			return true, nil
		}
		if line := cond.Reason + ": " + cond.Message; line != reported {
			reported = line
			logger.Infof("Remote node '%s': %s", name, line)
		}
		return false, nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			if reported == "" {
				reported = "the operator did not report a status, it may not be running"
			}
			return fmt.Errorf("remote node %s is not ready after %s: %s", name, timeout, reported)
		}
		return err
	}
	logger.Infof("Remote node '%s' is ready", name)
	return nil
}

// DeleteRemoteNode deletes a RemoteNode and waits until the operator removed
// it from the cluster and the machine. It reports false when there is none.
func DeleteRemoteNode(ctx context.Context, contextName, name string, logger *zap.SugaredLogger) (bool, error) {
	c, err := contextClient(contextName)
	if err != nil {
		return false, err
	}
	rn := &v1alpha1.RemoteNode{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, rn); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get remote node %s: %w", name, err)
	}
	logger.Infof("Removing remote node '%s' from %s", name, rn.Spec.Host)
	return true, deleteRemoteNodes(ctx, c, []v1alpha1.RemoteNode{*rn})
}

// deleteRemoteNodes deletes nodes and waits until the operator is done.
func deleteRemoteNodes(ctx context.Context, c client.Client, nodes []v1alpha1.RemoteNode) error {
	for i := range nodes {
		if err := client.IgnoreNotFound(c.Delete(ctx, &nodes[i])); err != nil {
			return fmt.Errorf("failed to delete remote node %s: %w", nodes[i].Name, err)
		}
	}
	for i := range nodes {
		rn := &nodes[i]
		err := wait.PollUntilContextTimeout(ctx, remoteNodePollInterval, remoteNodeDeleteTimeout, true, func(ctx context.Context) (bool, error) {
			return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(rn), rn)), nil
		})
		if err != nil {
			reason := err.Error()
			if cond := meta.FindStatusCondition(rn.Status.Conditions, v1alpha1.ConditionReady); wait.Interrupted(err) && cond != nil {
				reason = cond.Message
			}
			return fmt.Errorf("remote node %s was not removed from %s: %s", rn.Name, rn.Spec.Host, reason)
		}
	}
	return nil
}

// deleteRemoteNodes removes all remote nodes of the environment. Problems do
// not stop the deletion of the environment.
func (e *Environment) deleteRemoteNodes(ctx context.Context, logger *zap.SugaredLogger) {
	c, err := contextClient(e.GetContextName())
	if err != nil {
		logger.Debugf("Could not look for remote nodes: %v", err)
		return
	}
	list := &v1alpha1.RemoteNodeList{}
	if err := c.List(ctx, list); err != nil {
		logger.Debugf("Could not list remote nodes: %v", err)
		return
	}
	if len(list.Items) == 0 {
		return
	}
	logger.Infof("Removing %d remote node(s)", len(list.Items))
	if err := deleteRemoteNodes(ctx, c, list.Items); err != nil {
		logger.Warnf("%v; remove its \"overlock-*\" container and volumes by hand", err)
	}
}

// contextClient returns a client for a kubeconfig context.
func contextClient(contextName string) (client.Client, error) {
	restConfig, err := config.GetConfigWithContext(contextName)
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeconfig context %q: %w", contextName, err)
	}
	return newClient(restConfig)
}
