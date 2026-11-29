package opnsense_test

import (
	"context"
	"strings"
	"testing"

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense"
	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
)

func newClient(t *testing.T) (*opnsensetest.Server, *opnsense.Client) {
	t.Helper()
	srv := opnsensetest.New(t)
	return srv, opnsense.New(opnsense.Config{URL: srv.URL + "/", APIKey: opnsensetest.APIKey, APISecret: opnsensetest.APISecret})
}

func TestHostOverrideLifecycle(t *testing.T) {
	srv, c := newClient(t)
	ctx := context.Background()

	uuid, err := c.AddHostOverride(ctx, opnsense.HostOverride{
		Enabled: "1", Hostname: "app", Domain: "home.arpa", RR: "A", Server: "192.168.1.10", Description: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := c.SearchHostOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].UUID != uuid || rows[0].FQDN() != "app.home.arpa" || rows[0].Server != "192.168.1.10" {
		t.Fatalf("unexpected rows %+v", rows)
	}
	if err := c.DelHostOverride(ctx, uuid); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconfigureUnbound(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.HostOverrides()); n != 0 {
		t.Fatalf("expected no overrides, got %d", n)
	}
	if srv.Calls("/api/unbound/service/reconfigure") != 1 {
		t.Fatal("reconfigure not called")
	}
}

func TestNATRuleLifecycle(t *testing.T) {
	srv, c := newClient(t)
	ctx := context.Background()

	want := opnsense.NATRule{
		Disabled: "0", Interface: "wan", IPProtocol: "inet", Protocol: "tcp",
		Source:      opnsense.Endpoint{Network: "any"},
		Destination: opnsense.Endpoint{Network: "wanip", Port: "2222"},
		Target:      "192.168.1.10", LocalPort: "22", Pass: "pass", Description: "ssh",
	}
	uuid, err := c.AddNATRule(ctx, want)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := c.SearchNATRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The fake also returns an automatic anti-lockout rule, which must be filtered out.
	want.UUID = uuid
	if len(rules) != 1 || rules[0] != want {
		t.Fatalf("got %+v, want [%+v]", rules, want)
	}
	if err := c.DelNATRule(ctx, uuid); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplyFirewall(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.NATRules()); n != 0 {
		t.Fatalf("expected no rules, got %d", n)
	}
}

func TestValidationFailureIsAnError(t *testing.T) {
	_, c := newClient(t)
	_, err := c.AddHostOverride(context.Background(), opnsense.HostOverride{
		Enabled: "1", Hostname: "app", Domain: "home.arpa", RR: "A", Server: "not-an-ip",
	})
	if err == nil || !strings.Contains(err.Error(), "host.server") {
		t.Fatalf("expected validation error, got %v", err)
	}
	_, err = c.AddNATRule(context.Background(), opnsense.NATRule{Interface: "wan", Protocol: "tcp", Target: "x"})
	if err == nil || !strings.Contains(err.Error(), "rule.target") {
		t.Fatalf("expected validation error, got %v", err)
	}
}

func TestDeleteMissingIsAnError(t *testing.T) {
	_, c := newClient(t)
	if err := c.DelHostOverride(context.Background(), "nope"); err == nil {
		t.Fatal("expected error")
	}
}

func TestAuthFailure(t *testing.T) {
	srv := opnsensetest.New(t)
	c := opnsense.New(opnsense.Config{URL: srv.URL, APIKey: "wrong", APISecret: "wrong"})
	_, err := c.SearchHostOverrides(context.Background())
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
}

func TestSetCredentials(t *testing.T) {
	srv := opnsensetest.New(t)
	c := opnsense.New(opnsense.Config{URL: srv.URL, APIKey: "old", APISecret: "old"})
	c.SetCredentials(opnsensetest.APIKey, opnsensetest.APISecret)
	if _, err := c.SearchHostOverrides(context.Background()); err != nil {
		t.Fatalf("new credentials not used: %v", err)
	}
}

func TestHTTPErrorIsAnError(t *testing.T) {
	srv, c := newClient(t)
	srv.FailNext("/api/firewall/d_nat/search_rule", 1)
	if _, err := c.SearchNATRules(context.Background()); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("expected 500 error, got %v", err)
	}
}

func TestSearchHostOverridesReadsAliases(t *testing.T) {
	srv, c := newClient(t)
	ctx := context.Background()
	host := srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "home.arpa", RR: "A", Server: "192.168.1.5", Description: "manual"})
	srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "solo", Domain: "home.arpa", RR: "A", Server: "192.168.1.6"})
	srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "ws.home.arpa", Description: "alias"})
	srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "0", Hostname: "", Domain: "lan"})
	srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "media", Domain: ""})
	// OPNsense's renderer treats "0" as empty, like PHP's empty().
	srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "0", Domain: "0"})

	rows, err := c.SearchHostOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("aliases must not become rows: %+v", rows)
	}
	var got []string
	for _, a := range rows[0].Aliases {
		got = append(got, a.FQDN()+"/"+a.Enabled)
	}
	if strings.Join(got, ",") != "files.ws.home.arpa/1,nas.lan/0,media.home.arpa/1,nas.home.arpa/1" {
		t.Fatalf("aliases = %v", got)
	}
	if len(rows[1].Aliases) != 0 {
		t.Fatalf("unexpected aliases on %s: %+v", rows[1].FQDN(), rows[1].Aliases)
	}

	// Aliases are never sent back, so an add cannot carry them.
	if _, err := c.AddHostOverride(ctx, rows[0]); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.HostAliases()); n != 4 {
		t.Fatalf("add changed aliases: %d", n)
	}
}

func TestDeletingHostDeletesItsAliases(t *testing.T) {
	srv, c := newClient(t)
	host := srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "home.arpa", RR: "A", Server: "192.168.1.5"})
	other := srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "pi", Domain: "home.arpa", RR: "A", Server: "192.168.1.7"})
	srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "files"})
	srv.SeedHostAlias(other, opnsensetest.HostAlias{Enabled: "1", Hostname: "dns"})
	if err := c.DelHostOverride(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	if a := srv.HostAliases(); len(a) != 1 || a[0].Hostname != "dns" {
		t.Fatalf("aliases after delete = %+v", a)
	}
}

func TestReconfigureUnboundReportsFailedStatus(t *testing.T) {
	srv, c := newClient(t)
	srv.FailReloadStatus(1)
	err := c.ReconfigureUnbound(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Unbound failed to start") {
		t.Fatalf("expected the failed status to be reported, got %v", err)
	}
	if err := c.ReconfigureUnbound(context.Background()); err != nil {
		t.Fatal(err)
	}
}
