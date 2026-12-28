package tunnel

import (
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	// routeTable holds the routes into the tunnel. Encrypted packets carry
	// routeMark and skip it, so a peer address may also be a tunnel route.
	routeTable    = 51820
	routeMark     = 0xca6c
	rulePriority  = 100
	mtu           = 1420
	keepalive     = 25 * time.Second
	nftablesTable = "overlock-tunnel"
)

// ApplyCluster configures the tunnel of a local node: the gateway terminates
// it, other nodes route to the gateway. Without peers it is removed.
func ApplyCluster(node string, c Cluster) error {
	if len(c.Config.Peers) == 0 {
		return errors.Join(Remove(), removeGatewayRoutes())
	}
	if node == c.Gateway {
		if err := removeGatewayRoutes(); err != nil {
			return err
		}
		return Apply(c.Config)
	}
	if err := Remove(); err != nil {
		return err
	}
	_, subnet, err := net.ParseCIDR(Subnet)
	if err != nil {
		return err
	}
	gw := net.ParseIP(c.GatewayIP)
	if gw == nil {
		return fmt.Errorf("invalid gateway address %q", c.GatewayIP)
	}
	if err := netlink.RouteReplace(&netlink.Route{Dst: subnet, Gw: gw}); err != nil {
		return fmt.Errorf("failed to route %s via %s: %w", Subnet, gw, err)
	}
	return nil
}

// Apply creates or updates the WireGuard interface, its routes and NAT rules
// in the current network namespace. It keeps established sessions.
func Apply(c Config) error {
	routes, err := peerNetworks(c.Peers)
	if err != nil {
		return err
	}
	if err := checkConflicts(routes); err != nil {
		return err
	}

	link, err := ensureLink()
	if err != nil {
		return err
	}
	if err := configureDevice(c); err != nil {
		return err
	}
	if err := ensureAddress(link, c.Address); err != nil {
		return err
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("failed to enable %s: %w", Interface, err)
	}

	// Packets of the tunnel may arrive on another interface than the route
	// back, which strict reverse path filtering drops.
	for path, value := range map[string]string{
		"/proc/sys/net/ipv4/conf/all/rp_filter": "2",
		"/proc/sys/net/ipv4/ip_forward":         "1",
	} {
		if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
			return fmt.Errorf("failed to set %s: %w", path, err)
		}
	}
	if err := applyRoutes(link, routes); err != nil {
		return err
	}
	return applyMasquerade(c.Masquerade)
}

// Remove deletes the interface with its routes and rules, if present.
func Remove() error {
	link, err := netlink.LinkByName(Interface)
	var notFound netlink.LinkNotFoundError
	switch {
	case errors.As(err, &notFound):
	case err != nil:
		return err
	default:
		if err := netlink.LinkDel(link); err != nil {
			return fmt.Errorf("failed to remove %s: %w", Interface, err)
		}
	}
	if err := netlink.RuleDel(routeRule()); err != nil && !errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("failed to remove the routing rule: %w", err)
	}
	return applyMasquerade(nil)
}

func ensureLink() (netlink.Link, error) {
	link, err := netlink.LinkByName(Interface)
	if err == nil {
		return link, nil
	}
	var notFound netlink.LinkNotFoundError
	if !errors.As(err, &notFound) {
		return nil, err
	}
	attrs := netlink.NewLinkAttrs()
	attrs.Name = Interface
	attrs.MTU = mtu
	if err := netlink.LinkAdd(&netlink.GenericLink{LinkAttrs: attrs, LinkType: "wireguard"}); err != nil {
		return nil, fmt.Errorf("failed to create a WireGuard interface, the kernel may lack WireGuard support: %w", err)
	}
	return netlink.LinkByName(Interface)
}

// configureDevice updates keys and peers. Peers are not replaced as a whole,
// which would drop their sessions.
func configureDevice(c Config) error {
	wg, err := wgctrl.New()
	if err != nil {
		return fmt.Errorf("failed to access WireGuard: %w", err)
	}
	defer wg.Close()

	device, err := wg.Device(Interface)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", Interface, err)
	}
	key, err := wgtypes.ParseKey(c.PrivateKey)
	if err != nil {
		return fmt.Errorf("invalid private key: %w", err)
	}

	mark := routeMark
	cfg := wgtypes.Config{PrivateKey: &key, FirewallMark: &mark}
	if c.ListenPort != 0 {
		cfg.ListenPort = &c.ListenPort
	}
	desired := map[wgtypes.Key]bool{}
	for _, p := range c.Peers {
		peer, err := peerConfig(p)
		if err != nil {
			return err
		}
		desired[peer.PublicKey] = true
		cfg.Peers = append(cfg.Peers, peer)
	}
	for _, p := range device.Peers {
		if !desired[p.PublicKey] {
			cfg.Peers = append(cfg.Peers, wgtypes.PeerConfig{PublicKey: p.PublicKey, Remove: true})
		}
	}
	if err := wg.ConfigureDevice(Interface, cfg); err != nil {
		return fmt.Errorf("failed to configure %s: %w", Interface, err)
	}
	return nil
}

func peerConfig(p Peer) (wgtypes.PeerConfig, error) {
	key, err := wgtypes.ParseKey(p.PublicKey)
	if err != nil {
		return wgtypes.PeerConfig{}, fmt.Errorf("invalid peer key: %w", err)
	}
	networks, err := peerNetworks([]Peer{p})
	if err != nil {
		return wgtypes.PeerConfig{}, err
	}
	interval := keepalive
	cfg := wgtypes.PeerConfig{
		PublicKey:                   key,
		ReplaceAllowedIPs:           true,
		AllowedIPs:                  networks,
		PersistentKeepaliveInterval: &interval,
	}
	if p.Endpoint != "" {
		if cfg.Endpoint, err = net.ResolveUDPAddr("udp", p.Endpoint); err != nil {
			// The other peers must keep working when one name does not
			// resolve; the next run tries again.
			fmt.Fprintf(os.Stderr, "cannot resolve %s: %v\n", p.Endpoint, err)
		}
	}
	return cfg, nil
}

// peerNetworks returns the networks reached through peers.
func peerNetworks(peers []Peer) ([]net.IPNet, error) {
	var networks []net.IPNet
	for _, p := range peers {
		for _, a := range p.Addresses {
			if !strings.Contains(a, "/") {
				a += "/32"
			}
			_, network, err := net.ParseCIDR(a)
			if err != nil {
				return nil, fmt.Errorf("invalid peer address: %w", err)
			}
			networks = append(networks, *network)
		}
	}
	return networks, nil
}

// checkConflicts rejects peer addresses this machine already uses itself.
func checkConflicts(networks []net.IPNet) error {
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	for _, link := range links {
		if link.Attrs().Name == Interface {
			continue
		}
		addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, addr := range addrs {
			for _, network := range networks {
				if network.Contains(addr.IP) {
					return fmt.Errorf("address %s of %s is also used on the other side of the tunnel (%s)", addr.IP, link.Attrs().Name, network.String())
				}
			}
		}
	}
	return nil
}

func ensureAddress(link netlink.Link, address string) error {
	_, subnet, err := net.ParseCIDR(Subnet)
	if err != nil {
		return err
	}
	ip := net.ParseIP(address)
	if ip == nil || !subnet.Contains(ip) {
		return fmt.Errorf("invalid tunnel address %q", address)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	found := false
	for i := range addrs {
		if addrs[i].IP.Equal(ip) {
			found = true
			continue
		}
		if err := netlink.AddrDel(link, &addrs[i]); err != nil {
			return err
		}
	}
	if found {
		return nil
	}
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: &net.IPNet{IP: ip, Mask: subnet.Mask}}); err != nil {
		return fmt.Errorf("failed to set address %s: %w", address, err)
	}
	return nil
}

func routeRule() *netlink.Rule {
	rule := netlink.NewRule()
	rule.Family = netlink.FAMILY_V4
	rule.Priority = rulePriority
	rule.Mark = routeMark
	rule.Invert = true
	rule.Table = routeTable
	return rule
}

// applyRoutes makes networks the only routes of routeTable.
func applyRoutes(link netlink.Link, networks []net.IPNet) error {
	for i := range networks {
		route := &netlink.Route{LinkIndex: link.Attrs().Index, Dst: &networks[i], Table: routeTable, Scope: netlink.SCOPE_LINK}
		if err := netlink.RouteReplace(route); err != nil {
			return fmt.Errorf("failed to route %s: %w", networks[i].String(), err)
		}
	}
	current, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: routeTable}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return err
	}
	for i := range current {
		dst := current[i].Dst
		if dst == nil || slices.ContainsFunc(networks, func(n net.IPNet) bool { return n.String() == dst.String() }) {
			continue
		}
		if err := netlink.RouteDel(&current[i]); err != nil {
			return fmt.Errorf("failed to remove route %s: %w", dst, err)
		}
	}
	if err := netlink.RuleAdd(routeRule()); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("failed to add the routing rule: %w", err)
	}
	return nil
}

// removeGatewayRoutes deletes the route to the tunnel over another node.
func removeGatewayRoutes() error {
	_, subnet, err := net.ParseCIDR(Subnet)
	if err != nil {
		return err
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: subnet}, netlink.RT_FILTER_DST)
	if err != nil {
		return err
	}
	for i := range routes {
		if routes[i].Gw == nil {
			continue
		}
		if err := netlink.RouteDel(&routes[i]); err != nil {
			return fmt.Errorf("failed to remove route to %s: %w", Subnet, err)
		}
	}
	return nil
}

// applyMasquerade replaces the NAT rules of the tunnel.
func applyMasquerade(destinations []string) error {
	conn, err := nftables.New()
	if err != nil {
		return fmt.Errorf("failed to access nftables: %w", err)
	}
	// Adding the table first makes the deletion valid when it does not exist.
	table := &nftables.Table{Family: nftables.TableFamilyIPv4, Name: nftablesTable}
	conn.AddTable(table)
	conn.DelTable(table)

	if len(destinations) > 0 {
		_, subnet, err := net.ParseCIDR(Subnet)
		if err != nil {
			return err
		}
		conn.AddTable(table)
		chain := conn.AddChain(&nftables.Chain{
			Name: "postrouting", Table: table,
			Type: nftables.ChainTypeNAT, Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource,
		})
		for _, d := range destinations {
			ip := net.ParseIP(d).To4()
			if ip == nil {
				return fmt.Errorf("invalid masquerade address %q", d)
			}
			conn.AddRule(&nftables.Rule{Table: table, Chain: chain, Exprs: []expr.Any{
				// ip saddr <subnet>
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: subnet.Mask, Xor: []byte{0, 0, 0, 0}},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: subnet.IP.To4()},
				// ip daddr <destination>
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip},
				&expr.Masq{},
			}})
		}
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("failed to apply NAT rules: %w", err)
	}
	return nil
}
