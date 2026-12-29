package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense"
	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
	"github.com/boblangley/homelab-ingress-manager/internal/unboundtest"
)

type fakeDocker struct {
	mu         sync.Mutex
	containers []container.Summary
	listErr    error
	events     chan events.Message
	errs       chan error
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{events: make(chan events.Message, 10), errs: make(chan error, 1)}
}

func (f *fakeDocker) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]container.Summary(nil), f.containers...), f.listErr
}

func (f *fakeDocker) Events(context.Context, events.ListOptions) (<-chan events.Message, <-chan error) {
	return f.events, f.errs
}

func (f *fakeDocker) set(cs ...container.Summary) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers = cs
}

func ctr(name string, labels map[string]string) container.Summary {
	return container.Summary{ID: name + "0123456789abcdef", Names: []string{"/" + name}, Labels: labels}
}

type env struct {
	srv    *opnsensetest.Server
	local  *fakeDocker
	remote *fakeDocker
	r      *Reconciler
}

func setup(t *testing.T, cfg Config) *env {
	t.Helper()
	srv := opnsensetest.New(t)
	gw := opnsense.New(opnsense.Config{URL: srv.URL, APIKey: opnsensetest.APIKey, APISecret: opnsensetest.APISecret})
	local, remote := newFakeDocker(), newFakeDocker()
	hosts := []DockerHost{
		{Name: "local", IP: "192.168.1.10", API: local},
		{Name: "remote", IP: "192.168.1.20", API: remote},
	}
	if cfg.DNSTarget == "" {
		cfg.DNSTarget = "192.168.1.10"
	}
	return &env{srv: srv, local: local, remote: remote, r: New(cfg, gw, hosts, zap.NewNop())}
}

func (e *env) reconcile(t *testing.T) {
	t.Helper()
	if err := e.r.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func (e *env) fqdns() []string {
	var out []string
	for _, h := range e.srv.HostOverrides() {
		out = append(out, h.Hostname+"."+h.Domain+"="+h.Server)
	}
	sort.Strings(out)
	return out
}

func (e *env) forwards() []string {
	var out []string
	for _, r := range e.srv.NATRules() {
		out = append(out, r.Protocol+":"+r.DestinationPort+"->"+r.Target+":"+r.LocalPort)
	}
	sort.Strings(out)
	return out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestReconcileCreatesAndRemovesRecords(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(
		ctr("web", map[string]string{"caddy": "web.home.arpa", "caddy.reverse_proxy": "{{upstreams 80}}"}),
		ctr("plain", map[string]string{"other": "label"}),
	)
	e.remote.set(ctr("nas", map[string]string{
		"caddy_0":                        "nas.home.arpa files.home.arpa",
		"gateway.portforward.0.protocol": "tcp",
		"gateway.portforward.0.src_port": "2222",
		"gateway.portforward.0.dst_port": "22",
	}))

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"files.home.arpa=192.168.1.10", "nas.home.arpa=192.168.1.10", "web.home.arpa=192.168.1.10"})
	equal(t, e.forwards(), []string{"tcp:2222->192.168.1.20:22"})
	rule := e.srv.NATRules()[0]
	if rule.Interface != "wan" || rule.DestinationNetwork != "wanip" || rule.SourceNetwork != "any" || rule.Pass != "pass" || rule.IPProtocol != "inet" {
		t.Errorf("unexpected rule fields %+v", rule)
	}
	if rule.Description != "[homelab-ingress-manager] nas" {
		t.Errorf("unexpected description %q", rule.Description)
	}
	if e.srv.Calls("/api/unbound/service/reconfigure") != 1 || e.srv.Calls("/api/firewall/d_nat/apply") != 1 {
		t.Error("expected one reconfigure and one apply")
	}

	// A second pass with no changes is a no-op.
	e.reconcile(t)
	if e.srv.Calls("/api/unbound/settings/add_host_override") != 3 || e.srv.Calls("/api/firewall/d_nat/add_rule") != 1 {
		t.Error("second reconcile should not add records")
	}
	if e.srv.Calls("/api/unbound/service/reconfigure") != 1 || e.srv.Calls("/api/firewall/d_nat/apply") != 1 {
		t.Error("second reconcile should not apply")
	}

	// Stopping the remote container removes its records.
	e.remote.set()
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"web.home.arpa=192.168.1.10"})
	equal(t, e.forwards(), nil)
	if e.srv.Calls("/api/unbound/service/reconfigure") != 2 || e.srv.Calls("/api/firewall/d_nat/apply") != 2 {
		t.Error("removal should reconfigure and apply")
	}
}

func TestReconcileLeavesUnmanagedRecordsAlone(t *testing.T) {
	e := setup(t, Config{})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "router", Domain: "home.arpa", RR: "A", Server: "192.168.1.1", Description: "manual"})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "web", Domain: "home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
	e.srv.SeedNATRule(opnsensetest.NATRule{Interface: "wan", Protocol: "tcp", DestinationPort: "443", Target: "192.168.1.5", LocalPort: "443", Description: "manual https"})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "other", Domain: "home.arpa", RR: "A", Server: "192.168.1.30", Description: "[homelab-ingress-manager:other] x"})

	e.local.set(ctr("web", map[string]string{
		"caddy":                          "web.home.arpa",
		"gateway.portforward.0.protocol": "tcp",
		"gateway.portforward.0.src_port": "443",
		"gateway.portforward.0.dst_port": "8443",
	}))
	e.reconcile(t)

	// web.home.arpa is already defined manually and port 443 is already
	// forwarded, so nothing is added; nothing that is not ours is removed.
	equal(t, e.fqdns(), []string{"other.home.arpa=192.168.1.30", "router.home.arpa=192.168.1.1", "web.home.arpa=192.168.1.99"})
	equal(t, e.forwards(), []string{"tcp:443->192.168.1.5:443"})
}

func TestReconcileRemovesDuplicatesAndStaleOwnedRecords(t *testing.T) {
	e := setup(t, Config{})
	tag := "[homelab-ingress-manager] old"
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "web", Domain: "home.arpa", RR: "A", Server: "192.168.1.10", Description: tag})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "web", Domain: "home.arpa", RR: "A", Server: "192.168.1.10", Description: tag})
	// Points at an old caddy address: replaced.
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "api", Domain: "home.arpa", RR: "A", Server: "192.168.1.50", Description: tag})
	// Forward moved to another host: replaced.
	e.srv.SeedNATRule(opnsensetest.NATRule{Interface: "wan", Protocol: "udp", DestinationPort: "51820", Target: "192.168.1.20", LocalPort: "51820", Description: tag})

	e.local.set(ctr("web", map[string]string{
		"caddy":                          "web.home.arpa api.home.arpa",
		"gateway.portforward.0.protocol": "udp",
		"gateway.portforward.0.src_port": "51820",
		"gateway.portforward.0.dst_port": "51820",
	}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"api.home.arpa=192.168.1.10", "web.home.arpa=192.168.1.10"})
	equal(t, e.forwards(), []string{"udp:51820->192.168.1.10:51820"})
}

func TestInstanceTagIsolation(t *testing.T) {
	e := setup(t, Config{Instance: "edge"})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "a", Domain: "home.arpa", RR: "A", Server: "192.168.1.10", Description: "[homelab-ingress-manager] default instance"})
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"a.home.arpa=192.168.1.10"})
	if e.r.Tag() != "[homelab-ingress-manager:edge]" {
		t.Errorf("unexpected tag %q", e.r.Tag())
	}
}

func TestDockerFailureSkipsReconcile(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("web", map[string]string{"caddy": "web.home.arpa"}))
	e.reconcile(t)

	e.remote.listErr = errors.New("connection refused")
	e.local.set()
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	// The record must survive: a host being unreachable is not the same as
	// its containers being gone.
	equal(t, e.fqdns(), []string{"web.home.arpa=192.168.1.10"})
}

func TestDNSDisabledWithoutTarget(t *testing.T) {
	e := setup(t, Config{})
	e.r.cfg.DNSTarget = ""
	e.local.set(ctr("web", map[string]string{"caddy": "web.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), nil)
}

func TestIPv6DNSTarget(t *testing.T) {
	e := setup(t, Config{DNSTarget: "fd00::10"})
	e.local.set(ctr("web", map[string]string{"caddy": "web.home.arpa"}))
	e.reconcile(t)
	h := e.srv.HostOverrides()
	if len(h) != 1 || h[0].RR != "AAAA" || h[0].Server != "fd00::10" {
		t.Fatalf("unexpected overrides %+v", h)
	}
}

func TestPartialFailureStillApplies(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("web", map[string]string{"caddy": "a.home.arpa b.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if len(e.srv.HostOverrides()) != 1 || e.srv.Calls("/api/unbound/service/reconfigure") != 1 {
		t.Fatal("successful additions should still be applied")
	}
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"a.home.arpa=192.168.1.10", "b.home.arpa=192.168.1.10"})
}

func TestRunReactsToEvents(t *testing.T) {
	e := setup(t, Config{Debounce: 10 * time.Millisecond, ResyncInterval: time.Hour})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.r.Run(ctx)

	waitFor(t, func() bool { return e.srv.Calls("/api/unbound/settings/search_host_override") >= 1 })
	e.remote.set(ctr("web", map[string]string{"caddy": "web.home.arpa"}))
	e.remote.events <- events.Message{Type: events.ContainerEventType, Action: events.ActionStart}
	waitFor(t, func() bool { return len(e.srv.HostOverrides()) == 1 })

	// A broken event stream triggers a resubscribe and a reconcile.
	e.remote.set()
	e.remote.errs <- errors.New("stream closed")
	waitFor(t, func() bool { return len(e.srv.HostOverrides()) == 0 })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// unboundLoads applies Unbound's rule for redirect zones to the fake's final
// records and to every configuration Unbound was reconfigured with: no
// enabled record or alias may sit at or under the domain of an enabled
// wildcard, other than the wildcard itself.
func unboundLoads(t *testing.T, srv *opnsensetest.Server) {
	t.Helper()
	checkLoads(t, append(srv.Reloads(), opnsensetest.Snapshot{Hosts: srv.HostOverrides(), Aliases: srv.HostAliases()}), true)
}

// checkLoads fails unless Unbound would load each snapshot. With final set,
// the last one is the records OPNsense holds rather than a reload.
func checkLoads(t *testing.T, snaps []opnsensetest.Snapshot, final bool) {
	t.Helper()
	u := unboundtest.Available(t)
	for i, snap := range snaps {
		what := fmt.Sprintf("reload %d", i+1)
		if final && i == len(snaps)-1 {
			what = "the final records"
		}
		if n, zone := redirectConflict(snap); n != "" {
			t.Fatalf("%s: Unbound would not start: %s is inside redirect zone %s", what, n, zone)
		}
		if u == nil {
			continue
		}
		for _, txt := range []bool{false, true} {
			if err := u.Check(t, unboundtest.Render(snap, unboundtest.Options{TXTSupport: txt})); err != nil {
				t.Fatalf("%s, TXT support %v: %v", what, txt, err)
			}
		}
	}
}

type servedRecord struct{ name, rr string }

// servedRecords returns the records an Unbound configuration holds. An alias
// has its host's record type.
func servedRecords(snap opnsensetest.Snapshot) []servedRecord {
	byUUID := map[string]opnsensetest.HostOverride{}
	var out []servedRecord
	for _, h := range snap.Hosts {
		byUUID[h.UUID] = h
		if h.Enabled == "1" {
			out = append(out, servedRecord{fqdn(h.Hostname, h.Domain), h.RR})
		}
	}
	for _, a := range snap.Aliases {
		h, ok := byUUID[a.Host]
		if !ok || h.Enabled != "1" || a.Enabled != "1" {
			continue
		}
		// OPNsense falls back with PHP's empty(), which treats "0" as empty.
		host, domain := a.Hostname, a.Domain
		if host == "" || host == "0" {
			host = h.Hostname
		}
		if domain == "" || domain == "0" {
			domain = h.Domain
		}
		out = append(out, servedRecord{fqdn(host, domain), h.RR})
	}
	return out
}

// fqdn returns the lowercased name OPNsense renders for host and domain: the
// domain alone when host is blank.
func fqdn(host, domain string) string {
	if host == "" {
		return strings.ToLower(domain)
	}
	return strings.ToLower(host + "." + domain)
}

// servedNames returns the names of the records an Unbound configuration holds.
func servedNames(snap opnsensetest.Snapshot) []string {
	var names []string
	for _, r := range servedRecords(snap) {
		names = append(names, r.name)
	}
	return names
}

func isAddressRR(rr string) bool { return rr == "A" || rr == "AAAA" }

// redirectConflict returns a record Unbound would refuse: one under the
// domain of its closest redirect zone, which only an A or AAAA row with host
// "*" makes. A zone's own wildcard rows are served at its domain, and Unbound
// accepts records there.
func redirectConflict(snap opnsensetest.Snapshot) (name, zone string) {
	recs := servedRecords(snap)
	var zones []string
	for _, w := range recs {
		if z, ok := strings.CutPrefix(w.name, "*."); ok && isAddressRR(w.rr) {
			zones = append(zones, z)
		}
	}
	for _, r := range recs {
		owner := r.name
		if z, ok := strings.CutPrefix(r.name, "*."); ok && isAddressRR(r.rr) {
			owner = z
		}
		closest := ""
		for _, z := range zones {
			if (owner == z || strings.HasSuffix(owner, "."+z)) && len(z) > len(closest) {
				closest = z
			}
		}
		if closest != "" && owner != closest {
			return r.name + " " + r.rr, closest
		}
	}
	return "", ""
}

// lastReloadAnswers fails unless the last configuration Unbound was
// reconfigured with has an A answer for each name, directly or through a
// wildcard.
func lastReloadAnswers(t *testing.T, srv *opnsensetest.Server, names ...string) {
	t.Helper()
	reloads := srv.Reloads()
	if len(reloads) == 0 {
		t.Fatal("Unbound was never reconfigured")
	}
	last := reloads[len(reloads)-1]
	for _, want := range names {
		if !answersA(last, want) {
			t.Errorf("Unbound has no A answer for %s; it serves %v", want, servedRecords(last))
		}
	}
	if u := unboundtest.Available(t); u != nil {
		s := u.Start(t, unboundtest.Render(reloads[len(reloads)-1], unboundtest.Options{}))
		for _, want := range names {
			if ips, err := s.A(want); err != nil || len(ips) == 0 {
				t.Errorf("the real Unbound has no A answer for %s: %v", want, err)
			}
		}
	}
}

func reloads(srv *opnsensetest.Server) int { return len(srv.Reloads()) }

func TestWildcardSiteCreatesWildcardOverride(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{
		"caddy_0": "t3.ws.home.arpa",
		"caddy_1": "*.ws.home.arpa",
		"caddy_2": "app.other.home.arpa",
	}))
	e.reconcile(t)
	// t3 is answered by the wildcard, so it gets no record of its own.
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10", "app.other.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)

	e.local.set()
	e.reconcile(t)
	equal(t, e.fqdns(), nil)
}

func TestWildcardReplacesOwnedRecordsUnderItInOnePass(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=192.168.1.10", "workflows.ws.home.arpa=192.168.1.10"})

	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa", "caddy_2": "*.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
	if n := e.srv.Calls("/api/unbound/service/reconfigure"); n != 2 {
		t.Errorf("expected one reconfigure per changing pass, got %d", n)
	}

	// Removing the wildcard label brings the exact records back.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=192.168.1.10", "workflows.ws.home.arpa=192.168.1.10"})
}

func TestWildcardWaitsForFailedDeleteUnderIt(t *testing.T) {
	e := setup(t, Config{})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "t3", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.10", Description: "[homelab-ingress-manager] ws"})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/del_host_override", 1)

	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed delete to be reported")
	}
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
}

func TestWildcardLeftOutWhenItWouldHideUnmanagedRecord(t *testing.T) {
	for _, hidden := range []opnsensetest.HostOverride{
		{Enabled: "1", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"},
		{Enabled: "1", Hostname: "a", Domain: "b.ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"},
		{Enabled: "1", Hostname: "", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"},
		{Enabled: "0", Hostname: "off", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"},
		{Enabled: "1", Hostname: "nas", Domain: "WS.home.arpa", RR: "A", Server: "192.168.1.99", Description: "[homelab-ingress-manager:other] x"},
	} {
		t.Run(hidden.Hostname+"."+hidden.Domain+" "+hidden.Description, func(t *testing.T) {
			e := setup(t, Config{})
			e.srv.SeedHostOverride(hidden)
			e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
			e.reconcile(t)
			want := []string{hidden.Hostname + "." + hidden.Domain + "=192.168.1.99", "t3.ws.home.arpa=192.168.1.10"}
			sort.Strings(want)
			equal(t, e.fqdns(), want)
			unboundLoads(t, e.srv)
		})
	}

	t.Run("a sibling domain is not hidden", func(t *testing.T) {
		e := setup(t, Config{})
		e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "xws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
		e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
		e.reconcile(t)
		equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10", "nas.xws.home.arpa=192.168.1.99"})
	})
}

func TestWildcardLeftOutWhenItWouldHideAnAlias(t *testing.T) {
	for _, alias := range []opnsensetest.HostAlias{
		{Enabled: "1", Hostname: "files", Domain: "ws.home.arpa"},
		{Enabled: "1", Hostname: "", Domain: "ws.home.arpa"}, // nas.ws.home.arpa, hostname from the host
	} {
		t.Run(alias.Hostname+"."+alias.Domain, func(t *testing.T) {
			e := setup(t, Config{})
			host := e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "other.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
			e.srv.SeedHostAlias(host, alias)
			e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
			e.reconcile(t)
			equal(t, e.fqdns(), []string{"nas.other.home.arpa=192.168.1.99", "t3.ws.home.arpa=192.168.1.10"})
			unboundLoads(t, e.srv)
		})
	}
}

func TestOwnedRecordWithAliasesIsNotDeleted(t *testing.T) {
	e := setup(t, Config{})
	host := e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "old", Domain: "home.arpa", RR: "A", Server: "192.168.1.10", Description: "[homelab-ingress-manager] gone"})
	e.srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "manual", Domain: "home.arpa"})
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"old.home.arpa=192.168.1.10"})
	if n := len(e.srv.HostAliases()); n != 1 {
		t.Fatalf("alias deleted: %d left", n)
	}
}

func TestNothingAddedUnderUnmanagedWildcard(t *testing.T) {
	e := setup(t, Config{})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.99", "app.other.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
}

func TestOwnedWildcardRemovedWhenUnmanagedRecordAppears(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "t3.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})

	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"nas.ws.home.arpa=192.168.1.99", "t3.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
}

func TestRecordsWaitForFailedWildcardDelete(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})

	// The wildcard label goes, but deleting the wildcard fails: t3 must not be
	// added under it, or the reconfigure at the end of the pass stops Unbound.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/del_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed delete to be reported")
	}
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
}

func TestNothingAddedUnderWildcardAlias(t *testing.T) {
	t.Run("explicit", func(t *testing.T) {
		e := setup(t, Config{})
		host := e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
		e.srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa"})
		e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "app.other.home.arpa"}))
		e.reconcile(t)
		equal(t, e.fqdns(), []string{"app.other.home.arpa=192.168.1.10", "nas.home.arpa=192.168.1.99"})
		unboundLoads(t, e.srv)
	})

	t.Run("hostname from a wildcard host", func(t *testing.T) {
		e := setup(t, Config{})
		e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
		e.reconcile(t)
		uuid := e.srv.HostOverrides()[0].UUID
		// Someone adds an alias in another domain to the owned wildcard. Its
		// blank hostname makes it *.other.home.arpa.
		e.srv.SeedHostAlias(uuid, opnsensetest.HostAlias{Enabled: "1", Domain: "other.home.arpa"})
		e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "app.other.home.arpa"}))
		e.reconcile(t)
		equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})
		unboundLoads(t, e.srv)
	})
}

func TestNothingAddedUnderAliasNamedZeroOnWildcardHost(t *testing.T) {
	// OPNsense renders an alias with hostname "0" with its host's hostname,
	// here "*", so it is a redirect for other.home.arpa.
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)
	e.srv.SeedHostAlias(e.srv.HostOverrides()[0].UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "0", Domain: "other.home.arpa"})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
}

func TestManualTXTRecordDoesNotHideAddressAnswer(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "t3.ws.home.arpa"}))
	e.reconcile(t)

	// A TXT record under the wildcard's domain: the wildcard goes, and t3
	// gets its own A record next to the TXT one.
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "t3", Domain: "ws.home.arpa", RR: "TXT", Description: "manual"})
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=", "t3.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestNoReloadWithLiteralWildcardTXTUnderRedirect(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "t3.ws.home.arpa"}))
	e.reconcile(t)

	// A TXT alias with host "*" is a literal record below the redirect apex.
	// Deleting the wildcard fails while an unrelated record is added, so the
	// pass must not reload.
	host := e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "note", Domain: "home.arpa", RR: "TXT", Description: "manual"})
	e.srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa"})
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/del_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed delete to be reported")
	}
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected no reload while the TXT record is under the redirect, got %d reloads", n)
	}

	e.reconcile(t)
	lastReloadAnswers(t, e.srv, "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestReloadReportedFailedIsRetried(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.srv.FailReloadStatus(1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed reconfigure to be reported")
	}
	if n := reloads(e.srv); n != 0 {
		t.Fatalf("expected no applied reload, got %d", n)
	}

	// Nothing to write, but the reload is still pending.
	e.reconcile(t)
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa")
}

func TestFailedWildcardAddKeepsAnswers(t *testing.T) {
	e := setup(t, Config{})
	exact := map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa"}
	e.local.set(ctr("ws", exact))
	e.reconcile(t)

	// Both exact records are deleted, then adding the wildcard fails. Unbound
	// must keep answering t3 and workflows from its current configuration.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa", "caddy_2": "*.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	equal(t, e.fqdns(), nil)
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected no reload after the failed add, got %d reloads", n)
	}

	// The add fails again while another, unrelated record is added. Unbound
	// still answers the names, so the reload still waits.
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected no reload while the names would be lost, got %d reloads", n)
	}
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa")

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10", "app.other.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestFailedExactAddKeepsWildcardAnswers(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa", "caddy_2": "*.ws.home.arpa"}))
	e.reconcile(t)

	// The wildcard label goes. The wildcard is deleted and t3 is added, but
	// adding workflows fails.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected no reload after the failed add, got %d reloads", n)
	}
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa")

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=192.168.1.10", "workflows.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestNoReloadWhileWildcardConflictRemains(t *testing.T) {
	for _, tc := range []struct {
		name   string
		add    func(srv *opnsensetest.Server)
		served string
	}{
		{"host override", func(srv *opnsensetest.Server) {
			srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
		}, "nas.ws.home.arpa=192.168.1.99"},
		{"alias", func(srv *opnsensetest.Server) {
			host := srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
			srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "ws.home.arpa"})
		}, "nas.home.arpa=192.168.1.99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, Config{})
			e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "t3.ws.home.arpa"}))
			e.reconcile(t)

			// Someone adds a name under the wildcard, and deleting the
			// wildcard fails while an unrelated record is added. Reloading
			// now would load the conflict.
			tc.add(e.srv)
			e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
			e.srv.FailNext("/api/unbound/settings/del_host_override", 1)
			if err := e.r.Reconcile(context.Background()); err == nil {
				t.Fatal("expected the failed delete to be reported")
			}
			if n := reloads(e.srv); n != 1 {
				t.Fatalf("expected no reload while the conflict remains, got %d reloads", n)
			}

			e.reconcile(t)
			want := []string{"app.other.home.arpa=192.168.1.10", tc.served, "t3.ws.home.arpa=192.168.1.10"}
			sort.Strings(want)
			equal(t, e.fqdns(), want)
			lastReloadAnswers(t, e.srv, "app.other.home.arpa", "t3.ws.home.arpa")
			unboundLoads(t, e.srv)
		})
	}
}

func TestSkippedReloadRunsOnALaterPassWithoutChanges(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa"}))
	e.reconcile(t)

	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}

	// The container goes: this pass writes nothing, but Unbound still has to
	// load the deleted t3.
	e.local.set()
	e.reconcile(t)
	if n := reloads(e.srv); n != 2 {
		t.Fatalf("expected the deferred reload, got %d reloads", n)
	}
	equal(t, servedNames(e.srv.Reloads()[1]), nil)

	e.reconcile(t)
	if n := reloads(e.srv); n != 2 {
		t.Fatalf("expected no further reload, got %d reloads", n)
	}
}

func TestNoReverseDNSWildcard(t *testing.T) {
	e := setup(t, Config{})
	// OPNsense adds the PTR 10.1.168.192.in-addr.arpa for this record. A
	// wildcard over it would stop Unbound from starting.
	e.local.set(ctr("app", map[string]string{"caddy_0": "plain.other.home.arpa", "caddy_1": "*.1.168.192.in-addr.arpa", "caddy_2": "*.8.b.d.0.1.0.0.2.ip6.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"plain.other.home.arpa=192.168.1.10"})
}

func TestFailedParentWildcardAddKeepsChildWildcardAnswers(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.child.ws.home.arpa"}))
	e.reconcile(t)

	// The parent wildcard replaces the child, which is deleted, but adding the
	// parent fails. Unbound must keep answering under the child.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.child.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	equal(t, e.fqdns(), nil)
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected no reload after the failed add, got %d reloads", n)
	}
	lastReloadAnswers(t, e.srv, "api.child.ws.home.arpa")

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "api.child.ws.home.arpa", "t3.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestNameWantedWhileReloadIsHeldKeepsItsAnswer(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	e.reconcile(t)

	// The wildcard label goes and adding t3 fails, so the reload is held.
	e.local.set(ctr("ws", map[string]string{"caddy": "t3.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}

	// A container now wants aaa, which the wildcard Unbound still serves
	// answers. Adding aaa fails; t3 and an unrelated record are added.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "aaa.ws.home.arpa"}))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected no reload while aaa would be lost, got %d reloads", n)
	}
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "aaa.ws.home.arpa")

	e.reconcile(t)
	equal(t, e.fqdns(), []string{"aaa.ws.home.arpa=192.168.1.10", "app.other.home.arpa=192.168.1.10", "t3.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "aaa.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestRecordAtWildcardDomainDoesNotHoldReloads(t *testing.T) {
	for _, rr := range []string{"A", "TXT"} {
		t.Run(rr, func(t *testing.T) {
			e := setup(t, Config{})
			// Unbound loads a record at the top of a redirect zone.
			e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "*", Domain: "lab.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
			e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "lab", Domain: "home.arpa", RR: rr, Server: "192.168.1.99", Description: "manual"})
			e.local.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
			e.reconcile(t)
			if n := reloads(e.srv); n != 1 {
				t.Fatalf("expected a reload, got %d", n)
			}
			lastReloadAnswers(t, e.srv, "app.other.home.arpa")
			unboundLoads(t, e.srv)
		})
	}
}

func TestDisabledUnmanagedWildcardIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(srv *opnsensetest.Server)
	}{
		{"host override", func(srv *opnsensetest.Server) {
			srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "0", Hostname: "*", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
		}},
		{"alias", func(srv *opnsensetest.Server) {
			host := srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "nas", Domain: "home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
			srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "0", Hostname: "*", Domain: "ws.home.arpa"})
		}},
		{"alias on a disabled host", func(srv *opnsensetest.Server) {
			host := srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "0", Hostname: "nas", Domain: "home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
			srv.SeedHostAlias(host, opnsensetest.HostAlias{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, Config{})
			e.local.set(ctr("ws", map[string]string{"caddy": "t3.ws.home.arpa"}))
			e.reconcile(t)

			// OPNsense does not serve a disabled wildcard, so t3 keeps its
			// record and new names are still added and loaded.
			tc.seed(e.srv)
			e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa"}))
			e.reconcile(t)
			lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa")
			unboundLoads(t, e.srv)
		})
	}
}

func TestNestedUnmanagedWildcardsDoNotHoldReloads(t *testing.T) {
	e := setup(t, Config{})
	// Each redirect zone's records sit at its own top, so Unbound loads them.
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "*", Domain: "lab.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "*", Domain: "sub.lab.home.arpa", RR: "A", Server: "192.168.1.98", Description: "manual"})
	e.local.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	if n := reloads(e.srv); n != 1 {
		t.Fatalf("expected a reload, got %d", n)
	}
	lastReloadAnswers(t, e.srv, "app.other.home.arpa", "x.lab.home.arpa", "x.sub.lab.home.arpa")
	unboundLoads(t, e.srv)
}

func TestWildcardLeftOutOverOwnedRecordWithAlias(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa"}))
	e.reconcile(t)
	for _, h := range e.srv.HostOverrides() {
		if h.Hostname == "t3" {
			e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "t3-alt", Domain: "other.home.arpa"})
		}
	}

	// t3 cannot be deleted without its alias, so the wildcard is left out and
	// both names keep their records.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa", "caddy_2": "*.ws.home.arpa"}))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"app.other.home.arpa=192.168.1.10", "t3.ws.home.arpa=192.168.1.10", "workflows.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestWiderWildcardNestsOverOwnedWildcardWithAlias(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.sub.ws.home.arpa"}))
	e.reconcile(t)
	for _, h := range e.srv.HostOverrides() {
		if h.Hostname == "*" {
			e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "other.home.arpa"})
		}
	}

	// *.sub.ws cannot be deleted without its alias. Unbound loads nested
	// zones, so *.ws is added around it and answers t3 and workflows.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "workflows.ws.home.arpa", "caddy_2": "*.ws.home.arpa"}))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=192.168.1.10", "*.ws.home.arpa=192.168.1.10", "app.other.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "workflows.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestUnmanagedWildcardOfOtherTypeKeepsOwnedAnswers(t *testing.T) {
	aaaa := opnsensetest.HostOverride{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "AAAA", Server: "fd00::99", Description: "manual"}
	t.Run("record at its domain", func(t *testing.T) {
		e := setup(t, Config{})
		e.local.set(ctr("ws", map[string]string{"caddy": "ws.home.arpa"}))
		e.reconcile(t)
		e.srv.SeedHostOverride(aaaa)
		e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
		e.reconcile(t)
		equal(t, e.fqdns(), []string{"*.ws.home.arpa=fd00::99", "app.other.home.arpa=192.168.1.10", "ws.home.arpa=192.168.1.10"})
		lastReloadAnswers(t, e.srv, "ws.home.arpa", "app.other.home.arpa")
		unboundLoads(t, e.srv)
	})
	t.Run("beside an owned wildcard", func(t *testing.T) {
		e := setup(t, Config{})
		e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
		e.reconcile(t)
		e.srv.SeedHostOverride(aaaa)
		e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
		e.reconcile(t)
		equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10", "*.ws.home.arpa=fd00::99", "app.other.home.arpa=192.168.1.10"})
		lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "app.other.home.arpa")
		unboundLoads(t, e.srv)
	})
}

func TestWildcardThatCannotBeAddedDoesNotHoldReloads(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)

	// *.ws gives way to t3 and *.sub.ws, but adding *.sub.ws fails, so the
	// reload is held.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.sub.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected the failed add to be reported")
	}

	// Now t3 has an alias, so *.ws can never come back. The reconciler leaves
	// it out on purpose and reloads.
	for _, h := range e.srv.HostOverrides() {
		if h.Hostname == "t3" {
			e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "other.home.arpa"})
		}
	}
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)
	if n := reloads(e.srv); n != 2 {
		t.Fatalf("expected a reload, got %d reloads", n)
	}
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestRecordOfOtherTypeAtDomainDoesNotHideWildcard(t *testing.T) {
	e := setup(t, Config{})
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "ws", Domain: "home.arpa", RR: "TXT", Server: "v=hand", Description: "manual"})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10", "ws.home.arpa=v=hand"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestAnswersFromClosestZone(t *testing.T) {
	n := newDNSNames([]opnsense.HostOverride{
		{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "A", Server: "192.0.2.1"},
		{Enabled: "1", Hostname: "*", Domain: "sub.ws.home.arpa", RR: "AAAA", Server: "2001:db8::1"},
	})
	for k, want := range map[string]bool{
		"t3.ws.home.arpa A":       true,
		"x.sub.ws.home.arpa A":    false, // the inner zone answers AAAA only
		"x.sub.ws.home.arpa AAAA": true,
		"t3.ws.home.arpa AAAA":    false,
	} {
		if got := n.answers(k); got != want {
			t.Errorf("answers(%q) = %v, want %v", k, got, want)
		}
	}
}

// unmanagedRow returns an enabled row this instance does not own.
func unmanagedRow(hostname, domain, rr, server string) opnsensetest.HostOverride {
	return opnsensetest.HostOverride{Enabled: "1", Hostname: hostname, Domain: domain, RR: rr, Server: server, Description: "manual"}
}

func TestRecordAtTopOfNestedUnmanagedZoneBesideOwnedWildcard(t *testing.T) {
	// The switch to the wildcard comes first, the hand-made zone after.
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "sub.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10"})

	// Unbound answers sub.ws from the hand-made AAAA zone, which has no A
	// record, so sub.ws needs its own at the top of that zone.
	e.srv.SeedHostOverride(unmanagedRow("*", "sub.ws.home.arpa", "AAAA", "fd00::99"))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=fd00::99", "*.ws.home.arpa=192.168.1.10", "app.other.home.arpa=192.168.1.10", "sub.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "sub.ws.home.arpa", "t3.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestWildcardAddedBesideRecordAtTopOfNestedUnmanagedZone(t *testing.T) {
	// From records main made, with the hand-made zone already there.
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "sub.ws.home.arpa"}))
	e.reconcile(t)
	e.srv.SeedHostOverride(unmanagedRow("*", "sub.ws.home.arpa", "AAAA", "fd00::99"))
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "sub.ws.home.arpa", "caddy_2": "*.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=fd00::99", "*.ws.home.arpa=192.168.1.10", "sub.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "sub.ws.home.arpa", "t3.ws.home.arpa", "probe.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestHeldReloadThenNestedUnmanagedZoneDoesNotHoldForGood(t *testing.T) {
	e := setup(t, Config{})
	ctx := context.Background()
	e.local.set(ctr("ws", map[string]string{"caddy": "*.sub.ws.home.arpa"}))
	e.reconcile(t)
	// The wildcard gives way to a record whose add fails: the reload is held.
	e.local.set(ctr("ws", map[string]string{"caddy": "api.sub.ws.home.arpa"}))
	e.srv.FailNext("/api/unbound/settings/add_host_override", 1)
	if err := e.r.Reconcile(ctx); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	// A hand-made AAAA zone at sub.ws does not answer A, so the outer
	// wildcard does not answer for *.sub.ws, which is added again.
	e.srv.SeedHostOverride(unmanagedRow("*", "sub.ws.home.arpa", "AAAA", "fd00::99"))
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "*.sub.ws.home.arpa"}))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	lastReloadAnswers(t, e.srv, "api.sub.ws.home.arpa", "t3.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestRecordAtTopOfInnerUnmanagedZoneIsKept(t *testing.T) {
	e := setup(t, Config{})
	for _, domain := range []string{"ws.home.arpa", "sub.ws.home.arpa"} {
		e.srv.SeedHostOverride(unmanagedRow("*", domain, "AAAA", "fd00::99"))
	}
	// main made this record; Unbound accepts it at the top of the inner zone.
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: "sub", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.10", Description: e.r.Tag()})
	if err := e.r.gw.ReconfigureUnbound(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.local.set(ctr("ws", map[string]string{"caddy_0": "sub.ws.home.arpa", "caddy_1": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=fd00::99", "*.ws.home.arpa=fd00::99", "app.other.home.arpa=192.168.1.10", "sub.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "sub.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestOwnedWildcardNestedUnderUnmanagedWildcardIsKept(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.sub.ws.home.arpa"}))
	e.reconcile(t)
	// Unbound loads these, because the TXT sits at the top of the owned
	// zone. Deleting the owned wildcard would put it inside *.ws.
	e.srv.SeedHostOverride(unmanagedRow("*", "ws.home.arpa", "AAAA", "fd00::99"))
	e.srv.SeedHostOverride(unmanagedRow("sub", "ws.home.arpa", "TXT", "v=manual"))
	if err := e.r.gw.ReconfigureUnbound(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=192.168.1.10", "*.ws.home.arpa=fd00::99", "app.other.home.arpa=192.168.1.10", "sub.ws.home.arpa=v=manual"})
	lastReloadAnswers(t, e.srv, "probe.sub.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestOwnedWildcardKeptForNameBlockedByDisabledRecord(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)
	// t3 cannot get a record of its own while the disabled one is there, so
	// the wildcard that answers it now stays.
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "0", Hostname: "t3", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"})
	e.local.set(ctr("ws", map[string]string{"caddy": "t3.ws.home.arpa"}))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=192.168.1.10", "app.other.home.arpa=192.168.1.10", "t3.ws.home.arpa=192.168.1.99"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestTwoWildcardsThatCannotBeAddedAreBothLeftOut(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy_0": "t3.ws.home.arpa", "caddy_1": "x.lab.home.arpa"}))
	e.reconcile(t)
	for _, h := range e.srv.HostOverrides() {
		e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: h.Hostname + "-alt", Domain: "other.home.arpa"})
	}
	// Neither record can be deleted, so neither wildcard can be added: each
	// is left out, one repair at a time, and the new names get records.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "*.lab.home.arpa", "caddy_2": "workflows.ws.home.arpa", "caddy_3": "y.lab.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"t3.ws.home.arpa=192.168.1.10", "workflows.ws.home.arpa=192.168.1.10", "x.lab.home.arpa=192.168.1.10", "y.lab.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "workflows.ws.home.arpa", "y.lab.home.arpa")
	unboundLoads(t, e.srv)
}

func TestUnmanagedWildcardOfSameTypeBelowDoesNotHideOwnedWildcard(t *testing.T) {
	e := setup(t, Config{})
	e.srv.SeedHostOverride(unmanagedRow("*", "sub.lab.home.arpa", "A", "192.168.1.98"))
	e.local.set(ctr("ws", map[string]string{"caddy": "*.lab.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.lab.home.arpa=192.168.1.10", "*.sub.lab.home.arpa=192.168.1.98"})
	lastReloadAnswers(t, e.srv, "x.lab.home.arpa", "x.sub.lab.home.arpa")
	unboundLoads(t, e.srv)
}

func TestNoRecordOfTheTypeAtUnmanagedWildcardDomain(t *testing.T) {
	e := setup(t, Config{})
	e.srv.SeedHostOverride(unmanagedRow("*", "lab.home.arpa", "A", "192.168.1.98"))
	e.local.set(ctr("ws", map[string]string{"caddy_0": "lab.home.arpa", "caddy_1": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.lab.home.arpa=192.168.1.98", "app.other.home.arpa=192.168.1.10"})
	unboundLoads(t, e.srv)
}

func TestRecordAtZoneTopAnswersNamesUnderIt(t *testing.T) {
	n := newDNSNames([]opnsense.HostOverride{
		{Enabled: "1", Hostname: "*", Domain: "lab.home.arpa", RR: "AAAA", Server: "2001:db8::1"},
		{Enabled: "1", Hostname: "lab", Domain: "home.arpa", RR: "A", Server: "192.0.2.1"},
	})
	for k, want := range map[string]bool{
		"x.lab.home.arpa A":    true,
		"lab.home.arpa A":      true,
		"*.lab.home.arpa A":    true,
		"x.lab.home.arpa AAAA": true,
		"other.home.arpa A":    false,
	} {
		if got := n.answers(k); got != want {
			t.Errorf("answers(%q) = %v, want %v", k, got, want)
		}
	}
	if record, _ := n.conflict(); record != "" {
		t.Errorf("conflict() = %q, want none", record)
	}
}

func TestOwnedRecordGivesWayToUnmanagedWildcardOfOtherType(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "t3.ws.home.arpa"}))
	e.reconcile(t)
	// Unbound would refuse t3 inside the hand-made zone, so it is deleted on
	// purpose rather than kept for its answer.
	e.srv.SeedHostOverride(unmanagedRow("*", "ws.home.arpa", "AAAA", "fd00::99"))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.ws.home.arpa=fd00::99", "app.other.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "app.other.home.arpa")
	unboundLoads(t, e.srv)
}

func TestNestedOwnedWildcardKeepsRecordAtItsTop(t *testing.T) {
	for _, alias := range []bool{false, true} {
		t.Run(fmt.Sprintf("alias %v", alias), func(t *testing.T) {
			e := setup(t, Config{})
			e.local.set(ctr("ws", map[string]string{"caddy": "*.sub.ws.home.arpa"}))
			e.reconcile(t)
			if alias {
				// The wildcard cannot be deleted now.
				for _, h := range e.srv.HostOverrides() {
					e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "other.home.arpa"})
				}
			}
			e.srv.SeedHostOverride(unmanagedRow("sub", "ws.home.arpa", "TXT", "v=manual"))
			// The TXT is at the top of the owned zone, so *.ws can be
			// added around it, and *.sub.ws stays to keep it there.
			e.local.set(ctr("ws", map[string]string{"caddy_0": "*.sub.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
			e.reconcile(t)
			equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=192.168.1.10", "*.ws.home.arpa=192.168.1.10", "sub.ws.home.arpa=v=manual"})
			lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "api.sub.ws.home.arpa")
			unboundLoads(t, e.srv)
		})
	}
}

// settle runs passes until one returns no error, at most three, and returns
// the last error.
func settle(e *env) error {
	var err error
	for range 3 {
		if err = e.r.Reconcile(context.Background()); err == nil {
			break
		}
	}
	return err
}

func TestNestedOwnedWildcardLeftOutDoesNotProtectOuterOne(t *testing.T) {
	for _, hand := range []opnsensetest.HostOverride{
		unmanagedRow("files", "sub.ws.home.arpa", "A", "192.168.1.95"),
		unmanagedRow("sub", "ws.home.arpa", "A", "192.168.1.95"),
	} {
		t.Run(fqdn(hand.Hostname, hand.Domain), func(t *testing.T) {
			e := setup(t, Config{})
			e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
			e.reconcile(t)
			e.srv.SeedHostOverride(hand)
			// *.sub.ws is left out for the record by hand, so it is no
			// zone to keep the record from *.ws.
			e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "*.sub.ws.home.arpa"}))
			e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
			if err := settle(e); err != nil {
				t.Fatal(err)
			}
			equal(t, e.fqdns(), []string{"app.other.home.arpa=192.168.1.10", fqdn(hand.Hostname, hand.Domain) + "=192.168.1.95"})
			lastReloadAnswers(t, e.srv, "app.other.home.arpa", fqdn(hand.Hostname, hand.Domain))
			unboundLoads(t, e.srv)
		})
	}
}

func TestDisabledUnmanagedWildcardDoesNotProtectRecordUnderIt(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "0", Hostname: "*", Domain: "sub.ws.home.arpa", RR: "A", Server: "192.168.1.98", Description: "manual"})
	e.srv.SeedHostOverride(unmanagedRow("files", "sub.ws.home.arpa", "A", "192.168.1.95"))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	if err := settle(e); err != nil {
		t.Fatal(err)
	}
	lastReloadAnswers(t, e.srv, "app.other.home.arpa", "files.sub.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestOwnedNestedWildcardKeptWhileItHoldsARecordAtItsTop(t *testing.T) {
	for _, outer := range []string{"by hand", "owned with an alias"} {
		t.Run(outer, func(t *testing.T) {
			e := setup(t, Config{})
			e.local.set(ctr("ws", map[string]string{"caddy": "*.sub.ws.home.arpa"}))
			e.reconcile(t)
			e.srv.SeedHostOverride(unmanagedRow("sub", "ws.home.arpa", "TXT", "v=manual"))
			if outer == "by hand" {
				e.srv.SeedHostOverride(unmanagedRow("*", "ws.home.arpa", "A", "192.168.1.99"))
				if err := e.r.gw.ReconfigureUnbound(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				e.local.set(ctr("ws", map[string]string{"caddy_0": "*.ws.home.arpa", "caddy_1": "*.sub.ws.home.arpa"}))
				e.reconcile(t)
				for _, h := range e.srv.HostOverrides() {
					if h.Hostname == "*" && h.Domain == "ws.home.arpa" {
						e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "other.home.arpa"})
					}
				}
			}
			checkLoads(t, e.srv.Reloads(), false)
			// Deleting *.sub.ws would put the TXT inside *.ws, which the
			// pass cannot remove, so *.sub.ws stays.
			e.local.set(ctr("ws", map[string]string{"caddy": "app.other.home.arpa"}))
			if err := settle(e); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(e.fqdns(), "*.sub.ws.home.arpa=192.168.1.10") {
				t.Errorf("*.sub.ws.home.arpa was deleted: %v", e.fqdns())
			}
			lastReloadAnswers(t, e.srv, "app.other.home.arpa")
			unboundLoads(t, e.srv)
		})
	}
}

func TestKeptWildcardGivesWayToRecordInItsZone(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)
	e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "0", Hostname: "t3", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.94", Description: "manual"})
	e.srv.SeedHostOverride(unmanagedRow("nas", "ws.home.arpa", "A", "192.168.1.99"))
	e.local.set(ctr("ws", map[string]string{"caddy": "t3.ws.home.arpa"}))
	e.remote.set(ctr("app", map[string]string{"caddy": "app.other.home.arpa"}))
	// Keeping *.ws for t3.ws would leave nas.ws inside it, so *.ws goes and
	// the hold names the disabled record, as the known limit says.
	err := settle(e)
	if err == nil || !strings.Contains(err.Error(), "t3.ws.home.arpa A") {
		t.Fatalf("want a hold naming t3.ws.home.arpa, got %v", err)
	}
	if slices.Contains(e.fqdns(), "*.ws.home.arpa=192.168.1.10") {
		t.Errorf("*.ws.home.arpa was kept around nas.ws.home.arpa: %v", e.fqdns())
	}
	unboundLoads(t, e.srv)
}

func TestWildcardNestsAroundAliasedOwnedWildcard(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "*.sub.ws.home.arpa"}))
	e.reconcile(t)
	for _, h := range e.srv.HostOverrides() {
		e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "other.home.arpa"})
	}
	e.srv.SeedHostOverride(unmanagedRow("sub", "ws.home.arpa", "TXT", "v=manual"))
	// The label for *.sub.ws goes, but its alias keeps it, and with it the
	// TXT at the top of its zone, so *.ws can be added around it.
	e.local.set(ctr("ws", map[string]string{"caddy": "*.ws.home.arpa"}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=192.168.1.10", "*.ws.home.arpa=192.168.1.10", "sub.ws.home.arpa=v=manual"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "api.sub.ws.home.arpa")
	unboundLoads(t, e.srv)
}

func TestNestedOwnedWildcardKeptForAliasedOwnedRecordAtItsTop(t *testing.T) {
	e := setup(t, Config{})
	e.local.set(ctr("ws", map[string]string{"caddy": "sub.ws.home.arpa"}))
	e.reconcile(t)
	for _, h := range e.srv.HostOverrides() {
		e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "files", Domain: "other.home.arpa"})
	}
	// sub.ws cannot be deleted, so *.sub.ws stays to keep it at the top of
	// a zone, and *.ws nests around it.
	e.local.set(ctr("ws", map[string]string{"caddy_0": "*.sub.ws.home.arpa", "caddy_1": "*.ws.home.arpa"}))
	if err := settle(e); err != nil {
		t.Fatal(err)
	}
	equal(t, e.fqdns(), []string{"*.sub.ws.home.arpa=192.168.1.10", "*.ws.home.arpa=192.168.1.10", "sub.ws.home.arpa=192.168.1.10"})
	lastReloadAnswers(t, e.srv, "t3.ws.home.arpa", "api.sub.ws.home.arpa")
	unboundLoads(t, e.srv)
}

// planWildcards decides nested wildcards first, so one it leaves out does not
// keep a record under it from the wildcard above. The pass's check that the
// rows load would also catch this; this pins the rule itself.
func TestPlanWildcardsCountsOnlyKeptNestedZones(t *testing.T) {
	// x.ws sorts after ws, so sorted order alone would decide *.ws first.
	for _, f := range []dnsFacts{
		{unmanagedRecords: map[string]bool{"files.x.ws.home.arpa A": true}},
		{unmanagedRecords: map[string]bool{"*.x.ws.home.arpa A": true, "files.x.ws.home.arpa A": true}},
	} {
		desired := map[string]opnsense.HostOverride{}
		for _, d := range []string{"ws.home.arpa", "x.ws.home.arpa"} {
			h := opnsense.HostOverride{Enabled: "1", Hostname: "*", Domain: d, RR: "A", Server: "192.168.1.10"}
			desired[hostOverrideKey(h)] = h
		}
		// The second row set has the wildcard by hand, but disabled: it is
		// in unmanagedRecords and not in unmanagedWildcards.
		dropped := planWildcards(zap.NewNop(), desired, f)
		if len(desired) != 0 || !dropped["*.ws.home.arpa A"] || !dropped["*.x.ws.home.arpa A"] {
			t.Errorf("%v: kept %v, dropped %v; want both wildcards dropped", f.unmanagedRecords, sortedKeys(desired), sortedKeys(dropped))
		}
	}
}

func TestPlanWildcardsCountsOwnedWildcardWithAliasAsZone(t *testing.T) {
	h := opnsense.HostOverride{Enabled: "1", Hostname: "t3", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.10"}
	desired := map[string]opnsense.HostOverride{hostOverrideKey(h): h}
	dropped := planWildcards(zap.NewNop(), desired, dnsFacts{unmanagedRecords: map[string]bool{}, fixedZones: []string{"ws.home.arpa A"}})
	if len(desired) != 0 || len(dropped) != 0 {
		t.Errorf("kept %v, dropped %v; want t3.ws answered by the owned wildcard with an alias", sortedKeys(desired), sortedKeys(dropped))
	}
}

func TestResolveLeavesOutOwnedRecordInZoneThePassCannotRemove(t *testing.T) {
	e := setup(t, Config{})
	existing := []opnsense.HostOverride{{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99", Description: "manual"}}
	h := opnsense.HostOverride{Enabled: "1", Hostname: "t3", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.10", Description: e.r.describe("ws", "")}
	desired := map[string]opnsense.HostOverride{hostOverrideKey(h): h}
	end := newDNSNames(existing)
	end.add(h.FQDN(), h.RR, true)
	p := &plan{exclude: map[string]string{}, keep: map[string]opnsense.HostOverride{}, refused: map[string]bool{}}
	if !e.r.resolve(existing, desired, desired, end, e.r.dnsFacts(existing), p) || p.exclude[hostOverrideKey(h)] != "*.ws.home.arpa" {
		t.Errorf("exclude = %v; want t3.ws.home.arpa left out for *.ws.home.arpa", p.exclude)
	}
}

// Deciding *.x.ws first lets it keep a record at its top, so *.ws nests
// around it. x.ws sorts after ws, so sorted order alone would decide *.ws
// first and leave it out.
func TestPlanWildcardsLetsKeptNestedZoneProtectItsTop(t *testing.T) {
	desired := map[string]opnsense.HostOverride{}
	for _, d := range []string{"ws.home.arpa", "x.ws.home.arpa"} {
		h := opnsense.HostOverride{Enabled: "1", Hostname: "*", Domain: d, RR: "A", Server: "192.168.1.10"}
		desired[hostOverrideKey(h)] = h
	}
	dropped := planWildcards(zap.NewNop(), desired, dnsFacts{unmanagedRecords: map[string]bool{"x.ws.home.arpa TXT": true}})
	if len(desired) != 2 || len(dropped) != 0 {
		t.Errorf("kept %v, dropped %v; want both wildcards kept", sortedKeys(desired), sortedKeys(dropped))
	}
}

func TestResolveIPFailureSkipsReconcileAndLogsTransitions(t *testing.T) {
	srv := opnsensetest.New(t)
	gw := opnsense.New(opnsense.Config{URL: srv.URL, APIKey: opnsensetest.APIKey, APISecret: opnsensetest.APISecret})
	local, remote := newFakeDocker(), newFakeDocker()

	var (
		mu         sync.Mutex
		resolvedIP = "192.168.1.20"
		resolveErr error
	)
	resolve := func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return resolvedIP, resolveErr
	}

	core, logs := observer.New(zapcore.InfoLevel)
	r := New(Config{DNSTarget: "192.168.1.10"}, gw, []DockerHost{
		{Name: "local", IP: "192.168.1.10", API: local},
		{Name: "tcp://socket-proxy-rp4:2375", ResolveIP: resolve, API: remote},
	}, zap.New(core))
	e := &env{srv: srv, local: local, remote: remote, r: r}

	e.local.set(ctr("web", map[string]string{"caddy": "web.home.arpa"}))
	e.remote.set(ctr("nas", map[string]string{
		"caddy":                          "nas.home.arpa",
		"gateway.portforward.0.protocol": "tcp",
		"gateway.portforward.0.src_port": "2222",
		"gateway.portforward.0.dst_port": "22",
	}))
	e.reconcile(t)
	equal(t, e.fqdns(), []string{"nas.home.arpa=192.168.1.10", "web.home.arpa=192.168.1.10"})
	equal(t, e.forwards(), []string{"tcp:2222->192.168.1.20:22"})

	// Remote host stops resolving: reconcile fails closed and logs once across repeated passes.
	mu.Lock()
	resolveErr = errors.New("lookup socket-proxy-rp4: no such host")
	mu.Unlock()
	e.local.set()
	r.reconcileAndLog(context.Background())
	r.reconcileAndLog(context.Background())

	equal(t, e.fqdns(), []string{"nas.home.arpa=192.168.1.10", "web.home.arpa=192.168.1.10"})
	equal(t, e.forwards(), []string{"tcp:2222->192.168.1.20:22"})
	if got := logs.FilterMessage("docker host unreachable; skipping reconcile until it recovers").Len(); got != 1 {
		t.Fatalf("unreachable warning count = %d, want 1", got)
	}
	if got := logs.FilterMessage("reconcile failed").Len(); got != 0 {
		t.Fatalf("unexpected generic reconcile failed logs: %d", got)
	}

	// Remote host recovers with a new IP: recovery logs once and NAT target updates.
	mu.Lock()
	resolveErr = nil
	resolvedIP = "192.168.1.25"
	mu.Unlock()
	e.local.set(ctr("web", map[string]string{"caddy": "web.home.arpa"}))
	r.reconcileAndLog(context.Background())
	r.reconcileAndLog(context.Background())

	equal(t, e.forwards(), []string{"tcp:2222->192.168.1.25:22"})
	if got := logs.FilterMessage("docker host recovered").Len(); got != 1 {
		t.Fatalf("recovery info count = %d, want 1", got)
	}
}

func TestMultipleUnreachableHostsTrackedIndependently(t *testing.T) {
	srv := opnsensetest.New(t)
	gw := opnsense.New(opnsense.Config{URL: srv.URL, APIKey: opnsensetest.APIKey, APISecret: opnsensetest.APISecret})
	a, b := newFakeDocker(), newFakeDocker()
	a.listErr = errors.New("host a down")
	b.listErr = errors.New("host b down")

	core, logs := observer.New(zapcore.InfoLevel)
	r := New(Config{DNSTarget: "192.168.1.10"}, gw, []DockerHost{
		{Name: "tcp://socket-proxy-a:2375", IP: "192.168.1.20", API: a},
		{Name: "tcp://socket-proxy-b:2375", IP: "192.168.1.21", API: b},
	}, zap.New(core))

	err := r.Reconcile(context.Background())
	if err == nil || !strings.Contains(err.Error(), "socket-proxy-a") || !strings.Contains(err.Error(), "socket-proxy-b") {
		t.Fatalf("expected error naming both hosts, got %v", err)
	}
	if got := logs.FilterMessage("docker host unreachable; skipping reconcile until it recovers").Len(); got != 2 {
		t.Fatalf("unreachable warning count = %d, want 2", got)
	}

	// Host A recovers while Host B is still down: A logs recovery, pass still fails closed.
	a.listErr = nil
	a.set(ctr("app", map[string]string{"caddy": "app.home.arpa"}))
	if err := r.Reconcile(context.Background()); err == nil {
		t.Fatal("expected error while host b is still down")
	}
	if got := logs.FilterMessage("docker host recovered").Len(); got != 1 {
		t.Fatalf("recovery info count = %d, want 1", got)
	}
	if len(srv.HostOverrides()) != 0 {
		t.Fatalf("expected no OPNsense writes while host b is down, got %v", srv.HostOverrides())
	}

	// Host B recovers: reconcile succeeds.
	b.listErr = nil
	if err := r.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile after both recovered: %v", err)
	}
	if got := logs.FilterMessage("docker host recovered").Len(); got != 2 {
		t.Fatalf("recovery info count = %d, want 2", got)
	}
	if len(srv.HostOverrides()) != 1 {
		t.Fatalf("expected 1 override after recovery, got %d", len(srv.HostOverrides()))
	}
}

func TestRunLogsSingleWarningWhenWatcherAndReconcileFailTogether(t *testing.T) {
	srv := opnsensetest.New(t)
	gw := opnsense.New(opnsense.Config{URL: srv.URL, APIKey: opnsensetest.APIKey, APISecret: opnsensetest.APISecret})
	remote := newFakeDocker()
	remote.listErr = errors.New("lookup socket-proxy-rp4: no such host")

	core, logs := observer.New(zapcore.InfoLevel)
	r := New(Config{
		DNSTarget:      "192.168.1.10",
		Debounce:       10 * time.Millisecond,
		ResyncInterval: time.Hour,
	}, gw, []DockerHost{
		{Name: "tcp://socket-proxy-rp4:2375", IP: "192.168.1.20", API: remote},
	}, zap.New(core))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	// Send an event stream error at the same time as the failing reconcile pass.
	remote.errs <- errors.New("lookup socket-proxy-rp4: no such host")
	waitFor(t, func() bool {
		return logs.FilterLevelExact(zapcore.WarnLevel).Len() >= 1
	})
	time.Sleep(50 * time.Millisecond)

	if got := logs.FilterLevelExact(zapcore.WarnLevel).Len(); got != 1 {
		t.Fatalf("warn count = %d, want 1; logs=%v", got, logs.All())
	}

	// Recover the host and trigger an event: exactly one recovery info log appears.
	remote.mu.Lock()
	remote.listErr = nil
	remote.mu.Unlock()
	remote.set(ctr("app", map[string]string{"caddy": "app.home.arpa"}))
	remote.events <- events.Message{Type: events.ContainerEventType, Action: events.ActionStart}

	waitFor(t, func() bool {
		return logs.FilterMessage("docker host recovered").Len() == 1 && len(srv.HostOverrides()) == 1
	})
	if got := logs.FilterLevelExact(zapcore.WarnLevel).Len(); got != 1 {
		t.Fatalf("warn count after recovery = %d, want 1", got)
	}
}
