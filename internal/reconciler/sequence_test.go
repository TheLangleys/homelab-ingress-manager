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

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
	"github.com/boblangley/homelab-ingress-manager/internal/unboundtest"
)

// answersA reports whether the rows in snap give an A answer for name, the
// way Unbound does. An A or AAAA row with host "*" is a record at its domain
// and makes a redirect zone there. A name under the domain of its closest
// zone is answered by the A records at the top of that zone; any other name
// by an A record of its own.
func answersA(snap opnsensetest.Snapshot, name string) bool {
	records := map[string]bool{}
	zones := map[string]bool{}
	for _, r := range servedRecords(snap) {
		n := r.name
		if z, ok := strings.CutPrefix(n, "*."); ok && isAddressRR(r.rr) {
			zones[z], n = true, z
		}
		records[n+" "+r.rr] = true
	}
	closest := ""
	for z := range zones {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(closest) {
			closest = z
		}
	}
	if closest != "" && closest != name {
		return records[closest+" A"]
	}
	return records[name+" A"]
}

// sitePool holds the site labels a random sequence picks from.
var sitePool = []string{
	"t3.ws.home.arpa", "workflows.ws.home.arpa", "ws.home.arpa", "*.ws.home.arpa",
	"sub.ws.home.arpa", "api.sub.ws.home.arpa", "*.sub.ws.home.arpa", "app.other.home.arpa",
	"lab.home.arpa", "*.lab.home.arpa", "x.lab.home.arpa",
}

// handRows holds the rows someone might add by hand in OPNsense.
var handRows = []opnsensetest.HostOverride{
	{Enabled: "1", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "0", Hostname: "nas", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "0", Hostname: "t3", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.94"},
	{Enabled: "1", Hostname: "", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.97"},
	{Enabled: "1", Hostname: "*", Domain: "lab.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "1", Hostname: "*", Domain: "lab.home.arpa", RR: "AAAA", Server: "fd00::96"},
	{Enabled: "1", Hostname: "lab", Domain: "home.arpa", RR: "A", Server: "192.168.1.96"},
	{Enabled: "0", Hostname: "*", Domain: "ws.home.arpa", RR: "A", Server: "192.168.1.99"},
	{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "AAAA", Server: "fd00::99"},
	{Enabled: "1", Hostname: "*", Domain: "ws.home.arpa", RR: "TXT", Server: "v=star"},
	{Enabled: "1", Hostname: "*", Domain: "sub.ws.home.arpa", RR: "AAAA", Server: "fd00::98"},
	{Enabled: "1", Hostname: "files", Domain: "sub.ws.home.arpa", RR: "A", Server: "192.168.1.95"},
	{Enabled: "1", Hostname: "ws", Domain: "home.arpa", RR: "TXT", Server: "v=hand"},
	{Enabled: "1", Hostname: "sub", Domain: "ws.home.arpa", RR: "TXT", Server: "v=hand"},
	{Enabled: "1", Hostname: "*", Domain: "sub.lab.home.arpa", RR: "A", Server: "192.168.1.98"},
	{Enabled: "1", Hostname: "mail", Domain: "other.home.arpa", RR: "MX", Server: ""},
}

// randomAlias returns an alias of one of the shapes OPNsense allows.
func randomAlias(rng *rand.Rand, pass int) opnsensetest.HostAlias {
	n := "alias" + strconv.Itoa(pass)
	switch rng.IntN(8) {
	case 0:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: n, Domain: "elsewhere.home.arpa"}
	case 1:
		return opnsensetest.HostAlias{Enabled: "0", Hostname: n, Domain: "elsewhere.home.arpa"}
	case 2:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: "", Domain: "elsewhere.home.arpa"}
	case 3:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: n, Domain: ""}
	case 4:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: "*", Domain: "elsewhere.home.arpa"}
	case 5:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: "0", Domain: "other.home.arpa"}
	case 6:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: n, Domain: "ws.home.arpa"}
	default:
		return opnsensetest.HostAlias{Enabled: "1", Hostname: n, Domain: "0"}
	}
}

// TestRandomSequences runs the reconciler through random label changes on
// three containers, write and reconfigure failures, rows and aliases added
// by hand, and half the time a start from records main made. It checks
// every reload: Unbound loads it, and it still answers each name a
// container wants that the reload before it answered, unless a documented
// rule leaves the name out. Answers come from the real Unbound when it is on
// PATH. Once failures stop, the reconciler must settle and the last reload
// must answer every wanted name. HLIM_SEQUENCES sets how many sequences run.
func TestRandomSequences(t *testing.T) {
	n := 150
	if v, err := strconv.Atoi(os.Getenv("HLIM_SEQUENCES")); err == nil {
		n = v
	}
	if testing.Short() {
		n = 20
	}
	u := unboundtest.Available(t)
	for seed := range n {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			runSequence(t, rand.New(rand.NewPCG(uint64(seed), 7)), u)
		})
	}
}

// oracle answers A queries for snapshots, from the real Unbound when u is
// set, or from answersA. It caches answers by rendered configuration.
type oracle struct {
	u     *unboundtest.Unbound
	cache map[string]map[string]bool
}

func (o *oracle) answers(t *testing.T, snap opnsensetest.Snapshot, name string) bool {
	if o.u == nil {
		return answersA(snap, name)
	}
	conf := unboundtest.Render(snap, unboundtest.Options{})
	if m, ok := o.cache[conf]; ok {
		if v, ok := m[name]; ok {
			return v
		}
	}
	if o.cache[conf] == nil {
		o.cache[conf] = map[string]bool{}
	}
	s := o.u.Start(t, conf)
	for _, site := range sitePool {
		q := queryName(site)
		ips, err := s.A(q)
		if err != nil {
			t.Fatalf("query %s: %v", q, err)
		}
		o.cache[conf][q] = len(ips) > 0
	}
	return o.cache[conf][name]
}

// loads reports whether Unbound would load snap.
func (o *oracle) loads(t *testing.T, snap opnsensetest.Snapshot) bool {
	if n, _ := redirectConflict(snap); n != "" {
		return false
	}
	return o.u == nil || o.u.Check(t, unboundtest.Render(snap, unboundtest.Options{})) == nil
}

// queryName returns the name to query for site: a name under a wildcard's
// domain, or the site itself.
func queryName(site string) string {
	if d, ok := strings.CutPrefix(site, "*."); ok {
		return "probe." + d
	}
	return site
}

func runSequence(t *testing.T, rng *rand.Rand, u *unboundtest.Unbound) {
	e := setup(t, Config{})
	o := &oracle{u: u, cache: map[string]map[string]bool{}}
	var log []string
	defer func() {
		if t.Failed() {
			for _, h := range e.srv.HostOverrides() {
				log = append(log, fmt.Sprintf("row %s %q.%s %s %s enabled=%s %q", h.UUID[len(h.UUID)-2:], h.Hostname, h.Domain, h.RR, h.Server, h.Enabled, h.Description))
			}
			for _, a := range e.srv.HostAliases() {
				log = append(log, fmt.Sprintf("alias on %s %q.%q enabled=%s", a.Host[len(a.Host)-2:], a.Hostname, a.Domain, a.Enabled))
			}
			t.Logf("sequence:\n  %s", strings.Join(log, "\n  "))
		}
	}()
	names := []string{"a", "b", "c"}
	pick := func() (map[string]map[string]string, []string) {
		all := map[string]map[string]string{}
		seen := map[string]bool{}
		for _, c := range names {
			l := map[string]string{}
			for i, site := range sitePool {
				if rng.IntN(5) == 0 {
					l["caddy_"+strconv.Itoa(i)] = site
					seen[site] = true
				}
			}
			all[c] = l
		}
		return all, sortedKeys(seen)
	}
	set := func(all map[string]map[string]string) {
		e.local.set(ctr("a", all["a"]), ctr("b", all["b"]))
		e.remote.set(ctr("c", all["c"]))
	}
	seed := func(what string) {
		h := handRows[rng.IntN(len(handRows))]
		h.Description = "by hand"
		e.srv.SeedHostOverride(h)
		log = append(log, fmt.Sprintf("%s by hand %q.%s %s enabled=%s", what, h.Hostname, h.Domain, h.RR, h.Enabled))
	}

	all, wanted := pick()
	if rng.IntN(2) == 0 {
		// Start from the records main made, with rows by hand, loaded.
		for range rng.IntN(3) {
			seed("start:")
		}
		for _, c := range names {
			for _, site := range sortedValues(all[c]) {
				host, domain, _ := strings.Cut(site, ".")
				if host == "*" || hasRow(e.srv, site) {
					continue
				}
				e.srv.SeedHostOverride(opnsensetest.HostOverride{Enabled: "1", Hostname: host, Domain: domain, RR: "A", Server: "192.168.1.10", Description: e.r.Tag() + " " + c})
				log = append(log, "start: main's record "+site)
			}
		}
		snap := opnsensetest.Snapshot{Hosts: e.srv.HostOverrides(), Aliases: e.srv.HostAliases()}
		if n, _ := redirectConflict(snap); n != "" {
			return // Unbound would not load main's records with these rows
		}
		if err := e.r.gw.ReconfigureUnbound(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	for pass := range 7 {
		if pass > 0 {
			all, wanted = pick()
		}
		set(all)
		log = append(log, fmt.Sprintf("pass %d: sites %v", pass+1, wanted))
		switch rng.IntN(5) {
		case 0:
			seed("")
		case 1, 2:
			if hosts := e.srv.HostOverrides(); len(hosts) > 0 {
				h := hosts[rng.IntN(len(hosts))]
				a := randomAlias(rng, pass)
				e.srv.SeedHostAlias(h.UUID, a)
				log = append(log, fmt.Sprintf("alias %q.%q enabled=%s on %q.%s %s", a.Hostname, a.Domain, a.Enabled, h.Hostname, h.Domain, h.RR))
			}
		}
		if pass < 5 {
			for _, path := range []string{"/api/unbound/settings/add_host_override", "/api/unbound/settings/del_host_override"} {
				if k := rng.IntN(4); k > 1 {
					e.srv.FailNext(path, k-1)
					log = append(log, fmt.Sprintf("fail %d %s", k-1, path[strings.LastIndex(path, "/")+1:]))
				}
			}
			switch rng.IntN(8) {
			case 0:
				e.srv.FailNext("/api/unbound/service/reconfigure", 1)
				log = append(log, "fail the reconfigure request")
			case 1:
				e.srv.FailReloadStatus(1)
				log = append(log, "fail the reconfigure status")
			}
		}

		before := e.srv.Reloads()
		err := e.r.Reconcile(context.Background())
		after := e.srv.Reloads()
		if err != nil {
			log = append(log, "  error: "+err.Error())
		}
		if len(after) > len(before) {
			log = append(log, "  reloaded")
		}
		if len(after) > len(before) && len(before) > 0 {
			prev, cur := before[len(before)-1], after[len(after)-1]
			prevAnswers := func(name string) bool { return o.answers(t, prev, name) }
			if p := withHandChanges(e, prev); o.loads(t, p) {
				prevAnswers = func(name string) bool { return o.answers(t, p, name) }
			} else if len(p.Hosts) > len(prev.Hosts) || len(p.Aliases) > len(prev.Aliases) {
				// The reconciler counts rows Unbound would refuse as
				// served; only the model can say what they answer.
				prevAnswers = func(name string) bool { return answersA(p, name) }
			}
			for _, site := range wanted {
				name := queryName(site)
				if prevAnswers(name) && !o.answers(t, cur, name) && !deliberate(e, site, wanted) {
					t.Errorf("pass %d reloaded without an A answer for %s, which the reload before it answered", pass+1, name)
				}
			}
		}
	}

	for _, path := range []string{"/api/unbound/settings/add_host_override", "/api/unbound/settings/del_host_override", "/api/unbound/service/reconfigure"} {
		e.srv.FailNext(path, 0)
	}
	e.srv.FailReloadStatus(0)
	// With no more failures, the next passes must complete the change and
	// reload, unless the rows the reconciler cannot remove conflict among
	// themselves, or a disabled row by hand holds the reload (both known
	// limits).
	var err error
	for range 3 {
		if err = e.r.Reconcile(context.Background()); err == nil {
			break
		}
	}
	if err != nil {
		log = append(log, "settle error: "+err.Error())
		if !fixedRowsConflict(e) && !disabledHandRowHolds(e, err.Error()) {
			t.Errorf("the reconciler did not settle: %v", err)
		}
	} else if reloads := e.srv.Reloads(); len(reloads) > 0 {
		last := reloads[len(reloads)-1]
		for _, site := range wanted {
			if name := queryName(site); !o.answers(t, last, name) && !deliberate(e, site, wanted) {
				t.Errorf("after settling, the last reload has no A answer for %s", name)
			}
		}
	} else if len(wanted) > 0 {
		t.Errorf("after settling, Unbound was never reconfigured")
	}
	checkLoads(t, e.srv.Reloads(), false)
}

// withHandChanges returns prev with the rows and aliases added by hand since:
// the reconciler cannot tell whether those were applied, and counts them as
// served (the "Saved but never loaded" limit). The caller uses it only when
// Unbound would load it.
func withHandChanges(e *env, prev opnsensetest.Snapshot) opnsensetest.Snapshot {
	seen := map[string]bool{}
	for _, h := range prev.Hosts {
		seen[h.UUID] = true
	}
	for _, a := range prev.Aliases {
		seen[a.UUID] = true
	}
	out := opnsensetest.Snapshot{Hosts: append([]opnsensetest.HostOverride(nil), prev.Hosts...), Aliases: append([]opnsensetest.HostAlias(nil), prev.Aliases...)}
	for _, h := range e.srv.HostOverrides() {
		if !seen[h.UUID] && !strings.HasPrefix(h.Description, e.r.Tag()) {
			out.Hosts = append(out.Hosts, h)
		}
	}
	for _, a := range e.srv.HostAliases() {
		if !seen[a.UUID] {
			out.Aliases = append(out.Aliases, a)
		}
	}
	return out
}

func sortedValues(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func hasRow(srv *opnsensetest.Server, name string) bool {
	for _, h := range srv.HostOverrides() {
		if fqdn(h.Hostname, h.Domain) == name {
			return true
		}
	}
	return false
}

// row is a host override or an alias as OPNsense renders it.
type row struct {
	name, rr       string
	enabled, owned bool
	// fixed is set for rows the reconciler cannot remove: rows and aliases
	// it does not own, and owned hosts with aliases.
	fixed bool
}

func rows(e *env) []row {
	aliased := map[string]bool{}
	for _, a := range e.srv.HostAliases() {
		aliased[a.Host] = true
	}
	var out []row
	hosts := map[string]opnsensetest.HostOverride{}
	for _, h := range e.srv.HostOverrides() {
		hosts[h.UUID] = h
		owned := strings.HasPrefix(h.Description, e.r.Tag())
		out = append(out, row{fqdn(h.Hostname, h.Domain), h.RR, h.Enabled == "1", owned, !owned || aliased[h.UUID]})
	}
	for _, a := range e.srv.HostAliases() {
		h := hosts[a.Host]
		host, domain := a.Hostname, a.Domain
		if host == "" || host == "0" {
			host = h.Hostname
		}
		if domain == "" || domain == "0" {
			domain = h.Domain
		}
		out = append(out, row{fqdn(host, domain), h.RR, h.Enabled == "1" && a.Enabled == "1", false, true})
	}
	return out
}

// zoneOf returns the domain of an A or AAAA wildcard row, or "".
func zoneOf(r row) string {
	if d, ok := strings.CutPrefix(r.name, "*."); ok && isAddressRR(r.rr) {
		return d
	}
	return ""
}

// rendered returns the name Unbound holds r at.
func rendered(r row) string {
	if d := zoneOf(r); d != "" {
		return d
	}
	return r.name
}

func closest(zones map[string]bool, name string) string {
	best := ""
	for z := range zones {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

// deliberate reports whether the documented rules let the reconciler leave
// site unanswered, given the wanted sites. The rules are restated here from
// docs/configuration.md rather than taken from the reconciler.
func deliberate(e *env, site string, wanted []string) bool {
	rs := rows(e)
	if d, ok := strings.CutPrefix(site, "*."); ok {
		return wildcardLeftOut(rs, d)
	}
	// A disabled row by hand at the name keeps the name from a record.
	for _, r := range rs {
		if !r.owned && !r.enabled && r.name == site && r.rr == "A" {
			return true
		}
	}
	// No record is added inside the redirect zone of an enabled wildcard
	// this instance does not own, or at its domain with its type, unless an
	// owned wildcard of that type is the name's closest zone.
	hand := map[string]map[string]bool{}
	zones := map[string]bool{}
	for _, r := range rs {
		if z := zoneOf(r); z != "" && !r.owned && r.enabled {
			if hand[z] == nil {
				hand[z] = map[string]bool{}
			}
			hand[z][r.rr], zones[z] = true, true
		}
	}
	owned := map[string]bool{}
	for _, w := range wanted {
		if d, ok := strings.CutPrefix(w, "*."); ok && !wildcardLeftOut(rs, d) {
			owned[d], zones[d] = true, true
		}
	}
	for _, r := range rs {
		if z := zoneOf(r); z != "" && r.owned && r.fixed {
			owned[z], zones[z] = true, true
		}
	}
	z := closest(zones, site)
	return z != "" && !owned[z] && (z != site || hand[z]["A"])
}

// wildcardLeftOut reports whether the documented rules leave out a wildcard
// at domain d: a row or alias this instance does not own would get d as its
// closest zone, under d or at d with the wildcard's type; or an owned row
// with aliases, which cannot be deleted, would sit under d inside it.
func wildcardLeftOut(rs []row, d string) bool {
	zones := map[string]bool{d: true}
	for _, r := range rs {
		if z := zoneOf(r); z != "" && r.fixed {
			zones[z] = true
		}
	}
	for _, r := range rs {
		n := rendered(r)
		if !r.fixed || closest(zones, n) != d {
			continue
		}
		if r.owned && r.enabled && n != d || !r.owned && (n != d || r.rr == "A") {
			return true
		}
	}
	return false
}

// fixedRowsConflict reports whether the rows the reconciler cannot remove
// would make Unbound refuse its configuration on their own.
func fixedRowsConflict(e *env) bool {
	aliased := map[string]bool{}
	for _, a := range e.srv.HostAliases() {
		aliased[a.Host] = true
	}
	var hosts []opnsensetest.HostOverride
	for _, h := range e.srv.HostOverrides() {
		if !strings.HasPrefix(h.Description, e.r.Tag()) || aliased[h.UUID] {
			hosts = append(hosts, h)
		}
	}
	n, _ := redirectConflict(opnsensetest.Snapshot{Hosts: hosts, Aliases: e.srv.HostAliases()})
	return n != ""
}

// disabledHandRowHolds reports the known limit of a disabled row or alias by
// hand at a name the held reload would stop answering.
func disabledHandRowHolds(e *env, msg string) bool {
	for _, r := range rows(e) {
		if !r.owned && !r.enabled && strings.Contains(msg, r.name+" "+r.rr) {
			return true
		}
	}
	return false
}
