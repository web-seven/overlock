package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// RemoteNodeKind is the kind of the RemoteNode resource.
	RemoteNodeKind = "RemoteNode"

	// LabelRemoteNode is set on Kubernetes nodes joined by a RemoteNode, with
	// its name as value.
	LabelRemoteNode = "overlock.app/remote-node"

	// DefaultSSHSecretName and DefaultSSHSecretKey locate the SSH private key
	// used when a RemoteNode has no sshKeySecretRef.
	DefaultSSHSecretName = "overlock-ssh"
	DefaultSSHSecretKey  = corev1.SSHAuthPrivateKey

	// DefaultTunnelPort is the UDP port of the tunnel on the remote machine.
	DefaultTunnelPort = 51820
)

// RemoteNodeSpec describes a remote Linux machine with Docker that the
// operator joins to its cluster as a K3s agent, over SSH.
type RemoteNodeSpec struct {
	// Host is the address of the machine, for SSH and the tunnel.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([A-Za-z0-9.:-]*[A-Za-z0-9])?$`
	Host string `json:"host"`

	// User is the SSH user, who must be allowed to use Docker.
	// +kubebuilder:default=root
	// +kubebuilder:validation:MinLength=1
	// +optional
	User string `json:"user,omitempty"`

	// Port is the SSH port.
	// +kubebuilder:default=22
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// SSHKeySecretRef selects the SSH private key from a Secret in the
	// namespace of the operator.
	// +kubebuilder:default={name: "overlock-ssh", key: "ssh-privatekey"}
	// +optional
	SSHKeySecretRef SecretKeyRef `json:"sshKeySecretRef,omitempty"`

	// HostKey is the SSH public key of the machine, e.g. "ssh-ed25519 AAAA...".
	// When empty, the key seen on the first connection is trusted and stored
	// in the status.
	// +optional
	HostKey string `json:"hostKey,omitempty"`

	// TunnelPort is the UDP port of the machine the WireGuard tunnel uses. It
	// must be reachable from the cluster and unique per cluster on a machine.
	// +kubebuilder:default=51820
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	TunnelPort int32 `json:"tunnelPort,omitempty"`

	// CPU limits the CPUs of the node: a number of CPUs, e.g. "2" or "0.5", or
	// a share of the machine, e.g. "50%". Unlimited when empty.
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?%?)?$`
	// +optional
	CPU string `json:"cpu,omitempty"`

	// Labels of the Kubernetes node.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Taints of the Kubernetes node.
	// +optional
	Taints []corev1.Taint `json:"taints,omitempty"`
}

// SecretKeyRef selects a key of a Secret.
type SecretKeyRef struct {
	// Name of the Secret.
	Name string `json:"name"`

	// Key in the Secret. Defaults to ssh-privatekey.
	// +kubebuilder:default=ssh-privatekey
	// +optional
	Key string `json:"key,omitempty"`
}

// RemoteNodeStatus is the observed state of a RemoteNode.
type RemoteNodeStatus struct {
	// ObservedGeneration is the generation last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions of the RemoteNode. Ready is true once the Kubernetes node is
	// ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Address of the node in the tunnel network.
	// +optional
	Address string `json:"address,omitempty"`

	// HostKey is the SSH public key trusted for the machine.
	// +optional
	HostKey string `json:"hostKey,omitempty"`
}

// RemoteNode is a remote machine joined to the cluster of the operator as a
// Kubernetes node with the same name. Environments select it with
// spec.scheduling, like any other node.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=rnode
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="name must be at most 63 characters"
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.spec.host`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type RemoteNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RemoteNodeSpec   `json:"spec,omitempty"`
	Status RemoteNodeStatus `json:"status,omitempty"`
}

// RemoteNodeList contains a list of RemoteNode.
//
// +kubebuilder:object:root=true
type RemoteNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RemoteNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RemoteNode{}, &RemoteNodeList{})
}
