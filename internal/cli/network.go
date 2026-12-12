package cli

import (
	"errors"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/mananbatraa/mini-container-runtime/internal/network"
)

func (a *app) network(args []string) error {
	if len(args) == 0 {
		return usageError{errors.New("expected ls or prune")}
	}
	switch args[0] {
	case "ls":
		return a.networkLs(args[1:])
	case "prune":
		return a.networkPrune(args[1:])
	case "-h", "--help", "help":
		_, _ = fmt.Fprintln(a.env.Stdout, "Usage: mcr network ls|prune")
		return nil
	default:
		return usageError{fmt.Errorf("unknown network command %q (want ls or prune)", args[0])}
	}
}

func (a *app) networkManager() (*network.Manager, error) {
	cfg, err := network.ConfigFromEnv(a.env.Getenv)
	if err != nil {
		return nil, err
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("the bridge network needs root")
	}
	return network.NewManager(cfg), nil
}

// networkLs prints the bridge's settings and its live leases. Leases are
// host-wide, so containers of other state roots show up too.
func (a *app) networkLs(args []string) error {
	fs := a.flagSet("network ls", "")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	m, err := a.networkManager()
	if err != nil {
		return err
	}
	leases, err := m.Leases()
	if err != nil {
		return err
	}
	c := m.Config
	_, _ = fmt.Fprintf(a.env.Stdout, "bridge %s  subnet %s  gateway %s  nftables table ip %s\n",
		c.Bridge, c.Subnet, c.Gateway, c.Table())
	tw := tabwriter.NewWriter(a.env.Stdout, 0, 4, 3, ' ', 0)
	_, _ = fmt.Fprintln(tw, "IP\tCONTAINER ID\tPID\tHOST VETH\tPORTS")
	for _, l := range leases {
		id := l.ContainerID
		if len(id) > 12 {
			id = id[:12]
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", l.IP, id, l.Pid, l.HostVeth, network.FormatPorts(l.Ports))
	}
	return tw.Flush()
}

func (a *app) networkPrune(args []string) error {
	fs := a.flagSet("network prune", "")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	m, err := a.networkManager()
	if err != nil {
		return err
	}
	removed, err := m.Prune()
	if err != nil {
		return err
	}
	if removed {
		_, _ = fmt.Fprintf(a.env.Stdout, "removed bridge %s and table ip %s\n", m.Config.Bridge, m.Config.Table())
	} else {
		_, _ = fmt.Fprintln(a.env.Stdout, "nothing to remove")
	}
	return nil
}
