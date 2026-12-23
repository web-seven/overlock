// Package tunnel connects remote nodes to the nodes of a cluster with a
// WireGuard tunnel. One local node is the gateway: it dials every remote node,
// so only the remote nodes need a reachable port.
package tunnel

import (
	"encoding/json"
	"fmt"
	"os"
)

const (
	// Interface is the WireGuard interface on both sides of the tunnel.
	Interface = "overlock"
	// Subnet is the network of the tunnel and GatewayAddress the address of
	// the gateway in it.
	Subnet         = "10.213.0.0/24"
	GatewayAddress = "10.213.0.1"
)

// Config is one end of the tunnel.
type Config struct {
	// PrivateKey is the WireGuard key of this end.
	PrivateKey string `json:"privateKey"`
	// Address of this end in Subnet.
	Address string `json:"address"`
	// ListenPort is the UDP port; a random one when zero.
	ListenPort int    `json:"listenPort,omitempty"`
	Peers      []Peer `json:"peers"`
	// Masquerade lists destinations that have no route back into the tunnel,
	// so traffic from it must come from the address of this node.
	Masquerade []string `json:"masquerade,omitempty"`
}

// Peer is the other end of the tunnel.
type Peer struct {
	PublicKey string `json:"publicKey"`
	// Endpoint is the host:port to dial; empty when the peer dials.
	Endpoint string `json:"endpoint,omitempty"`
	// Addresses are the IPv4 addresses or networks reached through the peer.
	Addresses []string `json:"addresses"`
}

// Cluster is the tunnel configuration of all local nodes.
type Cluster struct {
	// Gateway is the name of the gateway node and GatewayIP its address, which
	// the other local nodes use as the route to the tunnel.
	Gateway   string `json:"gateway"`
	GatewayIP string `json:"gatewayIP"`
	Config    Config `json:"config"`
}

// Load reads a JSON configuration file into out.
func Load(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("invalid tunnel configuration %s: %w", path, err)
	}
	return nil
}
