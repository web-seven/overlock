package environment

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/web-seven/overlock/pkg/environment"
	overlockerrors "github.com/web-seven/overlock/pkg/errors"
)

type nodeCmd struct {
	Create   nodeCreateCmd   `cmd:"" help:"Create a node in an Environment: a container on this machine, or with --host a remote machine joined by the operator"`
	Delete   nodeDeleteCmd   `cmd:"" help:"Delete a node from an Environment"`
	Manifest nodeManifestCmd `cmd:"" help:"Print the RemoteNode custom resource of a remote machine for the operator"`
}

// nodeTarget selects the cluster of a node.
type nodeTarget struct {
	Environment string `optional:"" help:"Name of the target environment (k3s-docker engine)."`
	Context     string `optional:"" short:"c" help:"Kubernetes context of the target environment, for remote nodes of environments not created by the CLI, e.g. with Docker Compose."`
	Engine      string `optional:"" help:"Specifies the Kubernetes engine to use for the runtime environment." default:"k3s-docker"`
}

func (t *nodeTarget) validate() error {
	if t.Environment == "" && t.Context == "" {
		return overlockerrors.NewInvalidConfigError("environment", "", "either --environment or --context is required")
	}
	return nil
}

// contextName returns the Kubernetes context of the environment.
func (t *nodeTarget) contextName() string {
	if t.Context != "" {
		return t.Context
	}
	return environment.New(t.Engine, t.Environment).GetContextName()
}

// nodeSettings are the settings of local and remote nodes.
type nodeSettings struct {
	Scopes     []string `optional:"" help:"Comma-separated list of node scopes (engine, workloads)."`
	User       string   `optional:"" help:"SSH user for the remote host." default:"root"`
	Port       int      `optional:"" help:"SSH port for the remote host." default:"22"`
	Cpu        string   `optional:"" help:"CPU limit for the node container (e.g., 2, 0.5, 50%)." default:""`
	Taints     []string `optional:"" help:"Comma-separated list of node taints in key:value format (e.g., dedicated:gpu,team:ml)."`
	TunnelPort int      `optional:"" help:"UDP port of the tunnel on the remote host. Must be unique per environment on a host." default:"51820"`
}

func (s *nodeSettings) spec(name, host string) environment.NodeSpec {
	return environment.NodeSpec{
		Name:       name,
		Host:       host,
		User:       s.User,
		Port:       s.Port,
		Scopes:     s.Scopes,
		Taints:     s.Taints,
		Cpu:        s.Cpu,
		TunnelPort: s.TunnelPort,
	}
}

type nodeCreateCmd struct {
	Name string `arg:"" required:"" help:"Name of the node."`
	nodeTarget
	nodeSettings
	Host  string        `optional:"" help:"Remote host to join as a node via SSH."`
	Key   string        `optional:"" help:"Path to SSH private key." default:"~/.ssh/id_rsa"`
	Wait  time.Duration `optional:"" help:"How long to wait for a remote node to become ready. 0 does not wait." default:"5m"`
	Mount []string      `optional:"" help:"Bind mount in host:container format (e.g., /data:/storage). Can be specified multiple times. Local nodes only."`
}

func (c *nodeCreateCmd) Run(ctx context.Context, logger *zap.SugaredLogger) error {
	if err := c.validate(); err != nil {
		return err
	}
	spec := c.spec(c.Name, c.Host)
	spec.Key = c.Key
	spec.Mount = c.Mount
	if c.Host != "" {
		return environment.CreateRemoteNode(ctx, c.contextName(), spec, c.Wait, logger)
	}
	if c.Environment == "" {
		return overlockerrors.NewInvalidConfigError("environment", "", "--environment is required for local nodes")
	}
	return environment.New(c.Engine, c.Environment).CreateNodeFromSpec(ctx, spec, logger)
}

type nodeDeleteCmd struct {
	Name string `arg:"" required:"" help:"Name of the node to delete."`
	nodeTarget
	Host string `optional:"" help:"Remote host of the node. When set, only a remote node is deleted."`
}

func (c *nodeDeleteCmd) Run(ctx context.Context, logger *zap.SugaredLogger) error {
	if err := c.validate(); err != nil {
		return err
	}
	found, err := environment.DeleteRemoteNode(ctx, c.contextName(), c.Name, logger)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	if c.Environment == "" || c.Host != "" {
		return fmt.Errorf("remote node %q not found", c.Name)
	}
	if err := environment.New(c.Engine, c.Environment).DeleteNode(ctx, c.Name, logger); err != nil {
		return fmt.Errorf("failed to delete node %q: %w", c.Name, err)
	}
	return nil
}

type nodeManifestCmd struct {
	Name string `arg:"" required:"" help:"Name of the node."`
	nodeSettings
	Host string `required:"" help:"Remote host to join as a node via SSH."`
}

// Run prints the RemoteNode. The private key is not part of it; it must be
// stored in the Secret the resource refers to.
func (c *nodeManifestCmd) Run() error {
	out, err := environment.RemoteNodeManifest(c.spec(c.Name, c.Host))
	if err != nil {
		return err
	}
	fmt.Print(string(out))
	return nil
}
