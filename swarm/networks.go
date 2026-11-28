package swarm

import (
	"context"
	"sort"
	"strings"
)

// Redes do usuário: overlay attachable com o label dokk.network. Apps só se
// alcançam se estiverem numa rede em comum (a privada de cada ambiente é só
// dele e do Caddy).

// Network é uma rede do usuário e os ambientes conectados.
type Network struct {
	Name string   `json:"name"`
	Apps []EnvRef `json:"apps"`
}

type EnvRef struct {
	App string `json:"app"`
	Env string `json:"env"`
}

var reservedNetworks = map[string]bool{"ingress": true, "bridge": true, "host": true, "none": true, "docker_gwbridge": true, "dokk": true}

// ValidNetworkName segue a regra do nome de app e não pode colidir com as
// redes privadas (dokk-*) nem com as do Docker.
func ValidNetworkName(n string) bool {
	return ValidAppName(n) && !reservedNetworks[n] && !strings.HasPrefix(n, "dokk-")
}

// networkNames mapeia ID → nome de todas as redes.
func (c *Client) networkNames(ctx context.Context) (map[string]string, error) {
	out, err := c.Runner.Run(ctx, "docker", "network", "ls", "--no-trunc", "--format", "{{.ID}} {{.Name}}")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if id, name, ok := strings.Cut(strings.TrimSpace(l), " "); ok {
			m[id] = name
		}
	}
	return m, nil
}

// Networks lista as redes do usuário com os ambientes conectados.
func (c *Client) Networks(ctx context.Context) ([]Network, error) {
	out, err := c.Runner.Run(ctx, "docker", "network", "ls", "--no-trunc", "--filter", "label="+LabelNetwork, "--format", "{{.ID}} {{.Name}}")
	if err != nil {
		return nil, err
	}
	snap, err := c.services(ctx)
	if err != nil {
		return nil, err
	}
	list := []Network{}
	for _, l := range strings.Split(out, "\n") {
		id, name, ok := strings.Cut(strings.TrimSpace(l), " ")
		if !ok {
			continue
		}
		n := Network{Name: name, Apps: []EnvRef{}}
		for _, s := range snap.services {
			for _, sn := range s.Spec.TaskTemplate.Networks {
				if r := s.ref(); sn.Target == id && r.Valid() {
					n.Apps = append(n.Apps, EnvRef{r.App, r.Env})
				}
			}
		}
		sort.Slice(n.Apps, func(i, j int) bool {
			if n.Apps[i].App != n.Apps[j].App {
				return n.Apps[i].App < n.Apps[j].App
			}
			return envLess(n.Apps[i].Env, n.Apps[j].Env)
		})
		list = append(list, n)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

func (c *Client) network(ctx context.Context, name string) (Network, error) {
	list, err := c.Networks(ctx)
	if err != nil {
		return Network{}, err
	}
	for _, n := range list {
		if n.Name == name {
			return n, nil
		}
	}
	return Network{}, &NetworkNotFoundError{Network: name}
}

func (c *Client) CreateNetwork(ctx context.Context, name string) error {
	if !ValidNetworkName(name) {
		return &InvalidNameError{Kind: "network", Name: name}
	}
	_, err := c.Runner.Run(ctx, "docker", "network", "create", "--driver", "overlay", "--attachable", "--label", LabelNetwork+"="+name, name)
	return err
}

// RemoveNetwork recusa rede em uso (NetworkInUseError).
func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	n, err := c.network(ctx, name)
	if err != nil {
		return err
	}
	if len(n.Apps) > 0 {
		apps := []string{}
		for _, a := range n.Apps {
			apps = append(apps, a.App+"/"+a.Env)
		}
		return &NetworkInUseError{Network: name, Apps: apps}
	}
	_, err = c.Runner.Run(ctx, "docker", "network", "rm", name)
	return err
}

// Connect liga o ambiente à rede do usuário.
func (c *Client) Connect(ctx context.Context, name string, r Ref) error {
	if _, err := c.network(ctx, name); err != nil {
		return err
	}
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	return c.serviceNetwork(ctx, r.Service(), "--network-add", name, s.Spec.Labels[LabelImage] != "")
}

func (c *Client) Disconnect(ctx context.Context, name string, r Ref) error {
	if _, err := c.network(ctx, name); err != nil {
		return err
	}
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	return c.serviceNetwork(ctx, r.Service(), "--network-rm", name, s.Spec.Labels[LabelImage] != "")
}

// serviceNetwork recebe um alvo Swarm genérico (nome de serviço).
func (c *Client) serviceNetwork(ctx context.Context, target, flag, network string, wait bool) error {
	detach := "--detach"
	if wait {
		detach = "--detach=false"
	}
	_, err := c.Runner.Run(ctx, "docker", "service", "update", "--quiet", detach, flag, network, target)
	return err
}
