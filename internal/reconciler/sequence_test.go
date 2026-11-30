package reconciler

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
)

// answersA reports whether the rows in snap give an A answer for name, the
// way Unbound does: an exact record, or the closest redirect zone over name
// answering A.
func answersA(snap opnsensetest.Snapshot, name string) bool {
	zones := map[string]map[string]bool{}
	for _, r := range servedRecords(snap) {
		if r.name == name && r.rr == "A" {
			return true
		}
		if z, ok := strings.CutPrefix(r.name, "*."); ok && isAddressRR(r.rr) {
			if zones[z] == nil {
				zones[z] = map[string]bool{}
			}
			zones[z][r.rr] = true
		}
	}
	closest := ""
	for z := range zones {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(closest) {
			closest = z
		}
	}
	return zones[closest]["A"]
}

// sitePool holds the site labels a random sequence picks from.
var sitePool = []string{
	"t3.ws.home.arpa", "workflows.ws.home.arpa", "ws.home.arpa", "*.ws.home.arpa",
	"api.sub.ws.home.arpa", "*.sub.ws.home.arpa", "app.other.home.arpa", "*.lab.home.arpa",
	"x.lab.home.arpa",
}

// handRows holds the rows someone might add by hand in OPNsense.
var handRows = []opnsensetest.HostOverride{
	{Enabled: "1", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "0", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "1", Hostname: "*", Domain: "lab.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "0", Hostname: "*", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "AAAA", Server: "fd00::99"},
	{Enabled: "1", Hostname: "ws", Domain: "home.arpa", RR: "TXT", Server: "v=hand"},
	{Enabled: "1", Hostname: "*", Domain: "sub.lab.home.arpa", RR: "A", Server: "192.168.1.98"},
	{Enabled: "1", Hostname: "mail", Domain: "other.home.arpa", RR: "MX", Server: ""},
}

// TestRandomSequences runs the reconciler through random label changes,
// write failures and rows added by hand, and checks every reload: Unbound
// loads it (checkLoads, with the real Unbound when it is on PATH), and it
// still answers each name a container wants that the reload before it
// answered. HLIM_SEQUENCES sets how many sequences run.
func TestRandomSequences(t *testing.T) {
	n := 150
	if v, err := strconv.Atoi(os.Getenv("HLIM_SEQUENCES")); err == nil {
		n = v
	}
	if testing.Short() {
		n = 20
	}
	for seed := range n {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			runSequence(t, rand.New(rand.NewPCG(uint64(seed), 7)))
		})
	}
}

func runSequence(t *testing.T, rng *rand.Rand) {
	e := setup(t, Config{})
	var log []string
	pick := func() map[string]string {
		labels := map[string]string{}
		for i, site := range sitePool {
			if rng.IntN(3) == 0 {
				labels["caddy_"+strconv.Itoa(i)] = site
			}
		}
		return labels
	}
	defer func() {
		if t.Failed() {
			t.Logf("sequence:\n  %s", strings.Join(log, "\n  "))
		}
	}()

	for pass := range 7 {
		labels := pick()
		e.local.set(ctr("ws", labels))
		var wanted []string
		for _, site := range labels {
			wanted = append(wanted, site)
		}
		sort.Strings(wanted)
		step := fmt.Sprintf("pass %d: sites %v", pass+1, wanted)

		switch rng.IntN(6) {
		case 0:
			h := handRows[rng.IntN(len(handRows))]
			h.Description = "by hand"
			e.srv.SeedHostOverride(h)
			step += fmt.Sprintf("; by hand %s.%s %s enabled=%s", h.Hostname, h.Domain, h.RR, h.Enabled)
		case 1:
			if hosts := e.srv.HostOverrides(); len(hosts) > 0 {
				h := hosts[rng.IntN(len(hosts))]
				e.srv.SeedHostAlias(h.UUID, opnsensetest.HostAlias{Enabled: "1", Hostname: "alias" + strconv.Itoa(pass), Domain: "elsewhere.home.arpa"})
				step += fmt.Sprintf("; alias on %s.%s", h.Hostname, h.Domain)
			}
		}
		if pass < 5 {
			for _, path := range []string{"/api/unbound/settings/add_host_override", "/api/unbound/settings/del_host_override"} {
				if k := rng.IntN(4); k > 1 {
					e.srv.FailNext(path, k-1)
					step += fmt.Sprintf("; fail %d %s", k-1, path[strings.LastIndex(path, "/")+1:])
				}
			}
		}
		log = append(log, step)

		before := e.srv.Reloads()
		err := e.r.Reconcile(context.Background())
		after := e.srv.Reloads()
		if err != nil {
			log = append(log, "  error: "+err.Error())
		}
		if len(after) > len(before) && len(before) > 0 {
			prev, cur := before[len(before)-1], after[len(after)-1]
			for _, site := range wanted {
				name, deliberate := probe(e.srv, site)
				if deliberate {
					continue
				}
				if answersA(prev, name) && !answersA(cur, name) {
					t.Errorf("pass %d reloaded without an A answer for %s, which the reload before it answered", pass+1, name)
				}
			}
		}
	}
	// With no more failures, the next passes must complete the change and
	// reload, unless rows added by hand conflict with each other, which the
	// reconciler cannot fix.
	var err error
	for range 3 {
		if err = e.r.Reconcile(context.Background()); err == nil {
			break
		}
	}
	if err != nil && !strings.Contains(err.Error(), "so Unbound would refuse the configuration") {
		t.Errorf("the reconciler did not settle: %v", err)
	}
	if err == nil {
		// Nothing is left unloaded, so Unbound serves what OPNsense holds
		// once the rows added by hand are applied.
		last := opnsensetest.Snapshot{Hosts: e.srv.HostOverrides(), Aliases: e.srv.HostAliases()}
		for _, site := range sitesOf(e) {
			name, deliberate := probe(e.srv, site)
			if deliberate {
				continue
			}
			if !answersA(last, name) {
				t.Errorf("after settling, OPNsense holds no A answer for %s", name)
			}
		}
	}

	// Rows added by hand can conflict with each other, so only reloads are
	// checked, not the records left at the end.
	checkLoads(t, e.srv.Reloads(), false)
}

// sitesOf returns the sites the ws container asks for now.
func sitesOf(e *env) []string {
	cs, _ := e.local.ContainerList(context.Background(), container.ListOptions{})
	var sites []string
	for _, c := range cs {
		for _, v := range c.Labels {
			sites = append(sites, v)
		}
	}
	sort.Strings(sites)
	return sites
}

// handRowWithin reports whether a row or alias this instance does not own,
// enabled or not, or a host with an alias, sits at or under domain. The sequences mark rows they add
// by hand with the description "by hand", and every alias is added by hand.
func handRowWithin(srv *opnsensetest.Server, domain string) bool {
	hosts := map[string]opnsensetest.HostOverride{}
	var names []string
	for _, h := range srv.HostOverrides() {
		hosts[h.UUID] = h
		if h.Description == "by hand" {
			names = append(names, h.Hostname+"."+h.Domain)
		}
	}
	for _, a := range srv.HostAliases() {
		h := hosts[a.Host]
		// The host cannot be deleted while it has the alias.
		names = append(names, h.Hostname+"."+h.Domain)
		hostname, d := a.Hostname, a.Domain
		if hostname == "" || hostname == "0" {
			hostname = h.Hostname
		}
		if d == "" || d == "0" {
			d = h.Domain
		}
		names = append(names, hostname+"."+d)
	}
	for _, n := range names {
		n = strings.TrimPrefix(strings.ToLower(n), "*.")
		if n == domain || strings.HasSuffix(n, "."+domain) {
			return true
		}
	}
	return false
}

// handWildcardOver reports whether an A or AAAA wildcard row added by hand
// has name under its domain.
func handWildcardOver(srv *opnsensetest.Server, name string) bool {
	for _, h := range srv.HostOverrides() {
		if h.Description == "by hand" && h.Hostname == "*" && isAddressRR(h.RR) && h.Enabled == "1" {
			if d := strings.ToLower(h.Domain); strings.HasSuffix(name, "."+d) {
				return true
			}
		}
	}
	return false
}

// probe returns a name to query for site, and whether the reconciler may
// leave it unanswered on purpose: a wildcard is left out while a row this
// instance does not own sits at or under its domain, and a wildcard added
// by hand takes over the names under it.
func probe(srv *opnsensetest.Server, site string) (string, bool) {
	if domain, ok := strings.CutPrefix(site, "*."); ok {
		name := "probe." + domain
		return name, handRowWithin(srv, domain) || handWildcardOver(srv, name)
	}
	return site, handWildcardOver(srv, site)
}
