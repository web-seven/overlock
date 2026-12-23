package environment

import (
	"context"
	"fmt"
	"hash/fnv"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	docker "github.com/docker/docker/client"
	"go.uber.org/zap"
)

// envNetMTU leaves room for the tunnel to remote nodes.
const envNetMTU = "1420"

// envNetAddrs holds the local-side addresses for an environment.
type envNetAddrs struct {
	localDockerSubnet string // 10.101.<idx>.0/24
	localDockerGW     string // 10.101.<idx>.1
	serverIP          string // 10.101.<idx>.2
}

// envSubnetIndex returns a deterministic 0-255 index from the environment name.
func envSubnetIndex(name string) uint8 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return uint8(h.Sum32())
}

// computeEnvNetAddrs computes the local-side addresses for the environment.
func computeEnvNetAddrs(name string) envNetAddrs {
	idx := envSubnetIndex(name)
	return envNetAddrs{
		localDockerSubnet: fmt.Sprintf("10.101.%d.0/24", idx),
		localDockerGW:     fmt.Sprintf("10.101.%d.1", idx),
		serverIP:          fmt.Sprintf("10.101.%d.2", idx),
	}
}

// envNetworkName returns the Docker network name for this environment.
func (e *Environment) envNetworkName() string {
	return "overlock-" + e.name
}

// createEnvironmentNetwork creates (idempotent) the local Docker bridge network.
func (e *Environment) createEnvironmentNetwork(ctx context.Context, dockerClient *docker.Client) error {
	netName := e.envNetworkName()
	addrs := computeEnvNetAddrs(e.name)

	f := filters.NewArgs()
	f.Add("name", netName)
	existing, err := dockerClient.NetworkList(ctx, types.NetworkListOptions{Filters: f})
	if err != nil {
		return fmt.Errorf("failed to list Docker networks: %w", err)
	}
	for _, n := range existing {
		if n.Name == netName {
			return nil
		}
	}

	_, err = dockerClient.NetworkCreate(ctx, netName, types.NetworkCreate{
		Driver: "bridge",
		IPAM: &network.IPAM{
			Config: []network.IPAMConfig{
				{Subnet: addrs.localDockerSubnet, Gateway: addrs.localDockerGW},
			},
		},
		Options: map[string]string{
			"com.docker.network.driver.mtu": envNetMTU,
		},
		Labels: map[string]string{
			"managed-by":               "overlock",
			"overlock.app/environment": e.name,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create Docker network %q: %w", netName, err)
	}
	return nil
}

// deleteEnvironmentNetwork removes the local Docker bridge network.
func (e *Environment) deleteEnvironmentNetwork(ctx context.Context, dockerClient *docker.Client, logger *zap.SugaredLogger) {
	netName := e.envNetworkName()
	f := filters.NewArgs()
	f.Add("name", netName)
	nets, err := dockerClient.NetworkList(ctx, types.NetworkListOptions{Filters: f})
	if err != nil {
		logger.Warnf("Failed to list networks for cleanup: %v", err)
		return
	}
	for _, n := range nets {
		if n.Name == netName {
			if err := dockerClient.NetworkRemove(ctx, n.ID); err != nil {
				logger.Warnf("Failed to remove Docker network %q: %v", netName, err)
			}
			return
		}
	}
}
