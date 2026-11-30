package opnsense

import (
	"context"
	"fmt"
	"strings"
)

// HostOverride is an Unbound DNS host override
// (Services > Unbound DNS > Overrides > Hosts).
type HostOverride struct {
	UUID        string `json:"uuid,omitempty"`
	Enabled     string `json:"enabled"`
	Hostname    string `json:"hostname"`
	Domain      string `json:"domain"`
	RR          string `json:"rr"`
	Server      string `json:"server"`
	Description string `json:"description"`
	// Aliases are the host's aliases (Overrides > Hosts > Aliases), read from
	// the search response. They are never sent: OPNsense deletes a host's
	// aliases along with it, and this client does not create them.
	Aliases []HostAlias `json:"-"`
}

// HostAlias is an alias of a host override. OPNsense renders it as another
// name for the host's address. Hostname and Domain are the effective names:
// a blank field in OPNsense falls back to the host's.
type HostAlias struct {
	UUID        string
	Enabled     string
	Hostname    string
	Domain      string
	Description string
}

// FQDN returns hostname.domain.
func (a HostAlias) FQDN() string {
	if a.Hostname == "" {
		return a.Domain
	}
	return a.Hostname + "." + a.Domain
}

// FQDN returns hostname.domain.
func (h HostOverride) FQDN() string {
	if h.Hostname == "" {
		return h.Domain
	}
	return h.Hostname + "." + h.Domain
}

// SearchHostOverrides returns all Unbound host overrides.
func (c *Client) SearchHostOverrides(ctx context.Context) ([]HostOverride, error) {
	// OPNsense lists each host's aliases under "_children". A child row is a
	// copy of its host with the alias's own enabled, hostname, domain and
	// description, which may be blank.
	type row struct {
		HostOverride
		Children []struct {
			UUID        string `json:"uuid"`
			Enabled     string `json:"enabled"`
			Hostname    string `json:"hostname"`
			Domain      string `json:"domain"`
			Description string `json:"description"`
		} `json:"_children"`
	}
	var res struct {
		Rows []row `json:"rows"`
	}
	if err := c.post(ctx, "/api/unbound/settings/search_host_override", searchRequest, &res); err != nil {
		return nil, fmt.Errorf("search host overrides: %w", err)
	}
	hosts := make([]HostOverride, 0, len(res.Rows))
	for _, r := range res.Rows {
		h := r.HostOverride
		for _, c := range r.Children {
			a := HostAlias{UUID: c.UUID, Enabled: c.Enabled, Hostname: c.Hostname, Domain: c.Domain, Description: c.Description}
			// OPNsense's renderer falls back to the host's fields with PHP's
			// empty(), which also treats "0" as empty.
			if a.Hostname == "" || a.Hostname == "0" {
				a.Hostname = h.Hostname
			}
			if a.Domain == "" || a.Domain == "0" {
				a.Domain = h.Domain
			}
			h.Aliases = append(h.Aliases, a)
		}
		hosts = append(hosts, h)
	}
	return hosts, nil
}

// AddHostOverride creates a host override and returns its UUID.
func (c *Client) AddHostOverride(ctx context.Context, h HostOverride) (string, error) {
	h.UUID = ""
	uuid, err := c.mutate(ctx, "/api/unbound/settings/add_host_override", map[string]any{"host": h})
	if err != nil {
		return "", fmt.Errorf("add host override %s: %w", h.FQDN(), err)
	}
	return uuid, nil
}

// DelHostOverride deletes the host override with the given UUID.
func (c *Client) DelHostOverride(ctx context.Context, uuid string) error {
	if _, err := c.mutate(ctx, "/api/unbound/settings/del_host_override/"+uuid, nil); err != nil {
		return fmt.Errorf("delete host override %s: %w", uuid, err)
	}
	return nil
}

// ReconfigureUnbound applies pending Unbound configuration changes.
func (c *Client) ReconfigureUnbound(ctx context.Context) error {
	// OPNsense reports a failed reconfigure as HTTP 200 with a status other
	// than "ok".
	var res struct {
		Status    string `json:"status"`
		StatusMsg string `json:"status_msg"`
	}
	if err := c.post(ctx, "/api/unbound/service/reconfigure", nil, &res); err != nil {
		return fmt.Errorf("reconfigure unbound: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(res.Status), "ok") {
		return fmt.Errorf("reconfigure unbound: status %q: %s", res.Status, res.StatusMsg)
	}
	return nil
}
