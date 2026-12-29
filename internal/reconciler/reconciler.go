// Package reconciler keeps OPNsense host overrides and port forwards in sync
// with the labels of running Docker containers.
//
// Every pass computes the desired set of records from the running containers,
// lists the records this instance owns in OPNsense (identified by a tag at the
// start of their description), then adds what is missing and deletes what is
// no longer wanted. Records without the tag are never modified. The only state
// kept between passes is whether Unbound has yet to load this instance's host
// override changes, and while it has, a snapshot of the records Unbound last
// loaded (see reconcileDNS).
package reconciler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"go.uber.org/zap"

	"github.com/boblangley/homelab-ingress-manager/internal/labels"
	"github.com/boblangley/homelab-ingress-manager/internal/opnsense"
)

// DockerAPI is the subset of the Docker client the reconciler needs.
type DockerAPI interface {
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	Events(ctx context.Context, options events.ListOptions) (<-chan events.Message, <-chan error)
}

// DockerHost is a Docker engine whose containers are reconciled.
type DockerHost struct {
	// Name identifies the host in logs, typically its socket URL.
	Name string
	// IP is the LAN address of the host, used as the port forward target.
	IP string
	// ResolveIP resolves the host's IPv4 target address during each reconcile
	// pass. When set, it takes precedence over IP so remote hostnames resolve
	// lazily and follow address changes without blocking startup.
	ResolveIP func(ctx context.Context) (string, error)
	API       DockerAPI
}

// Gateway is the subset of the OPNsense client the reconciler needs.
type Gateway interface {
	SearchHostOverrides(ctx context.Context) ([]opnsense.HostOverride, error)
	AddHostOverride(ctx context.Context, h opnsense.HostOverride) (string, error)
	DelHostOverride(ctx context.Context, uuid string) error
	ReconfigureUnbound(ctx context.Context) error
	SearchNATRules(ctx context.Context) ([]opnsense.NATRule, error)
	AddNATRule(ctx context.Context, r opnsense.NATRule) (string, error)
	DelNATRule(ctx context.Context, uuid string) error
	ApplyFirewall(ctx context.Context) error
}

// Config controls what the reconciler creates.
type Config struct {
	// LabelPrefix is the caddy-docker-proxy label prefix, usually "caddy".
	LabelPrefix string
	// DNSTarget is the IP that host overrides resolve to: the address Caddy
	// listens on. DNS reconciliation is disabled when empty.
	DNSTarget string
	// WANInterface is the OPNsense interface port forwards are created on.
	WANInterface string
	// Instance distinguishes records of several deployments sharing one
	// OPNsense. Each instance only manages records carrying its own tag.
	Instance string
	// ResyncInterval is how often a full reconcile runs without Docker events.
	ResyncInterval time.Duration
	// Debounce delays a reconcile after a Docker event to batch bursts.
	Debounce time.Duration
}

// Reconciler syncs container labels to OPNsense.
type Reconciler struct {
	cfg   Config
	gw    Gateway
	hosts []DockerHost
	log   *zap.Logger
	tag   string

	// mu serializes passes. The fields below carry Unbound's state between
	// passes when a pass changes host overrides but does not reload Unbound.
	mu sync.Mutex
	// unloaded is set while OPNsense holds host override changes Unbound has
	// not loaded.
	unloaded bool
	// active holds the records Unbound serves while unloaded is set: what
	// OPNsense held at the start of the first pass whose changes it has not
	// loaded.
	active *dnsNames
	// hostMu guards hostDown so each host logs once when it becomes unreachable
	// and once when it recovers.
	hostMu   sync.Mutex
	hostDown map[string]bool
}

// New creates a Reconciler.
func New(cfg Config, gw Gateway, hosts []DockerHost, log *zap.Logger) *Reconciler {
	if cfg.LabelPrefix == "" {
		cfg.LabelPrefix = "caddy"
	}
	if cfg.WANInterface == "" {
		cfg.WANInterface = "wan"
	}
	if cfg.ResyncInterval == 0 {
		cfg.ResyncInterval = 5 * time.Minute
	}
	if cfg.Debounce == 0 {
		cfg.Debounce = 2 * time.Second
	}
	tag := "[homelab-ingress-manager]"
	if cfg.Instance != "" {
		tag = "[homelab-ingress-manager:" + cfg.Instance + "]"
	}
	return &Reconciler{cfg: cfg, gw: gw, hosts: hosts, log: log, tag: tag, hostDown: map[string]bool{}}
}

// Tag returns the description prefix marking records owned by this instance.
func (r *Reconciler) Tag() string { return r.tag }

func (r *Reconciler) owns(description string) bool {
	return strings.HasPrefix(description, r.tag)
}

func (r *Reconciler) describe(containerName, extra string) string {
	d := r.tag + " " + containerName
	if extra != "" {
		d += " - " + extra
	}
	return d
}

type runningContainer struct {
	name   string
	labels map[string]string
	hostIP string
}

type hostUnreachableError struct {
	err error
}

func (e *hostUnreachableError) Error() string { return e.err.Error() }
func (e *hostUnreachableError) Unwrap() error { return e.err }

func (r *Reconciler) markHostDown(name string, err error) {
	r.hostMu.Lock()
	alreadyDown := r.hostDown[name]
	r.hostDown[name] = true
	r.hostMu.Unlock()
	if !alreadyDown {
		r.log.Warn("docker host unreachable; skipping reconcile until it recovers",
			zap.String("host", name), zap.Error(err))
	}
}

func (r *Reconciler) markHostUp(name string) {
	r.hostMu.Lock()
	wasDown := r.hostDown[name]
	delete(r.hostDown, name)
	r.hostMu.Unlock()
	if wasDown {
		r.log.Info("docker host recovered", zap.String("host", name))
	}
}

const hostListTimeout = 15 * time.Second

// listContainers returns all running containers on all hosts. It fails if any
// host cannot be resolved or listed, so a temporarily unreachable host never
// causes its records to be deleted.
func (r *Reconciler) listContainers(ctx context.Context) ([]runningContainer, error) {
	var result []runningContainer
	var errs []error
	for _, h := range r.hosts {
		hostCtx, cancel := context.WithTimeout(ctx, hostListTimeout)
		ip := h.IP
		if h.ResolveIP != nil {
			var err error
			ip, err = h.ResolveIP(hostCtx)
			if err != nil {
				cancel()
				err = fmt.Errorf("resolve host %s: %w", h.Name, err)
				r.markHostDown(h.Name, err)
				errs = append(errs, err)
				continue
			}
		}
		list, err := h.API.ContainerList(hostCtx, container.ListOptions{})
		cancel()
		if err != nil {
			err = fmt.Errorf("list containers on %s: %w", h.Name, err)
			r.markHostDown(h.Name, err)
			errs = append(errs, err)
			continue
		}
		r.markHostUp(h.Name)
		for _, c := range list {
			name := c.ID
			if len(name) > 12 {
				name = name[:12]
			}
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}
			result = append(result, runningContainer{name: name, labels: c.Labels, hostIP: ip})
		}
	}
	if len(errs) > 0 {
		return nil, &hostUnreachableError{err: errors.Join(errs...)}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].name < result[j].name })
	return result, nil
}

// Reconcile runs a single reconciliation pass.
func (r *Reconciler) Reconcile(ctx context.Context) error {
	containers, err := r.listContainers(ctx)
	if err != nil {
		return err
	}
	return errors.Join(r.reconcileDNS(ctx, containers), r.reconcileNAT(ctx, containers))
}

func hostOverrideKey(h opnsense.HostOverride) string {
	return strings.ToLower(h.FQDN()) + "|" + h.RR + "|" + h.Server
}

func (r *Reconciler) desiredHostOverrides(containers []runningContainer) map[string]opnsense.HostOverride {
	desired := map[string]opnsense.HostOverride{}
	if r.cfg.DNSTarget == "" {
		return desired
	}
	rr := "A"
	if ip := net.ParseIP(r.cfg.DNSTarget); ip != nil && ip.To4() == nil {
		rr = "AAAA"
	}
	for _, c := range containers {
		for _, fqdn := range labels.Hostnames(c.labels, r.cfg.LabelPrefix) {
			hostname, domain, ok := labels.SplitFQDN(fqdn)
			if !ok {
				continue
			}
			h := opnsense.HostOverride{
				Enabled:     "1",
				Hostname:    hostname,
				Domain:      domain,
				RR:          rr,
				Server:      r.cfg.DNSTarget,
				Description: r.describe(c.name, ""),
			}
			if _, dup := desired[hostOverrideKey(h)]; !dup {
				desired[hostOverrideKey(h)] = h
			}
		}
	}
	return desired
}

// reconcileDNS makes OPNsense's host overrides match desired.
//
// OPNsense serves a wildcard override (host "*") as an Unbound redirect zone
// for its whole domain. Unbound answers a name from its closest redirect zone,
// the most specific one at or above it, and refuses to load a configuration
// with a record under the domain of its closest zone. A record at the domain,
// the top of the zone, is accepted, and so is a nested zone. So:
//
//   - A wildcard is left out while a record this instance does not own
//     would be in its zone: under its domain, or at it with the wildcard's
//     type (see hiddenBy). That includes every alias: this instance never
//     creates aliases.
//   - Owned records whose closest zone is an owned wildcard of their type
//     are dropped; the wildcard answers for them with the same address.
//   - Nothing is added in the zone of a wildcard this instance does not own,
//     whether it is a host override or an alias, when that zone is the
//     record's closest: under the domain, or at it with the wildcard's type.
//   - No wildcard is made under in-addr.arpa or ip6.arpa, where OPNsense
//     adds a PTR record for every A and AAAA override.
//   - An add waits while it would put a record inside a zone, or a record
//     inside the zone it makes, for example after a failed delete.
//
// Before writing, the pass runs its writes as if each succeeded (planDNS).
// When Unbound would refuse the result, it leaves out an owned wildcard or
// record, or keeps an owned nested wildcard whose deletion would put a record
// at its top inside a zone the pass cannot remove: OPNsense rebuilds
// Unbound's configuration from its rows by itself, so they must load. When
// the result would leave a wanted name unanswered, for example because an
// owned record with an alias can never be deleted to make way for a
// wildcard, it leaves the wildcard out or keeps the record.
//
// Writes go to OPNsense's configuration; Unbound serves them only after a
// reconfigure. The pass reconfigures Unbound when it or an earlier pass
// changed host overrides, unless the records would then break Unbound or
// stop it answering a wanted name it answers now. A conversion between a
// wildcard and exact records whose add fails is one such case. Then the pass
// reports an error and Unbound keeps its current configuration until a later
// pass completes the change. That memory is lost on restart: the first change
// after one loads whatever OPNsense holds, as long as Unbound would load it.
func (r *Reconciler) reconcileDNS(ctx context.Context, containers []runningContainer) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	desired := r.desiredHostOverrides(containers)
	existing, err := r.gw.SearchHostOverrides(ctx)
	if err != nil {
		return err
	}

	wanted := map[string]bool{}
	for _, h := range desired {
		wanted[recordKey(h.FQDN(), h.RR)] = true
	}

	f := r.dnsFacts(existing)
	// active is what Unbound serves: OPNsense's records, unless an earlier
	// pass left changes unloaded.
	if !r.unloaded || r.active == nil {
		r.active = newDNSNames(existing)
	}
	target, dropped := r.planDNS(existing, desired, wanted, f)
	for k := range dropped {
		delete(wanted, k)
	}

	state, changed, errs := r.writeDNS(ctx, existing, target, f, false)
	if !changed && !r.unloaded {
		return errors.Join(errs...)
	}
	r.unloaded = true
	if record, wildcard := state.conflict(); record != "" {
		errs = append(errs, fmt.Errorf("not reloading Unbound: %s is inside the redirect zone of %s, so Unbound would refuse the configuration", record, wildcard))
	} else if lost := r.lost(wanted, state); len(lost) > 0 {
		errs = append(errs, fmt.Errorf("not reloading Unbound until a later pass completes the change: it would stop answering %s", strings.Join(lost, ", ")))
	} else if err := r.gw.ReconfigureUnbound(ctx); err != nil {
		errs = append(errs, err)
	} else {
		r.unloaded = false
	}
	return errors.Join(errs...)
}

// dnsFacts describes the rows in OPNsense this instance does not own.
type dnsFacts struct {
	// unmanagedRecords holds the recordKeys of rows and aliases this
	// instance does not own.
	unmanagedRecords map[string]bool
	// unmanagedWildcards holds the domains of the A and AAAA wildcards among
	// them that Unbound serves, with their types, as recordKeys.
	unmanagedWildcards []string
	// fixedZones holds the domains of the enabled owned A and AAAA
	// wildcards with aliases, which are never deleted, with their types, as
	// recordKeys.
	fixedZones []string
	// fixed holds the recordKeys of the enabled owned rows with aliases.
	fixed map[string]bool
}

func (r *Reconciler) dnsFacts(existing []opnsense.HostOverride) dnsFacts {
	f := dnsFacts{unmanagedRecords: map[string]bool{}, fixed: map[string]bool{}}
	for _, h := range existing {
		if r.owns(h.Description) && len(h.Aliases) > 0 && h.Enabled == "1" {
			f.fixed[recordKey(h.FQDN(), h.RR)] = true
			if h.Hostname == "*" && isAddress(h.RR) {
				f.fixedZones = append(f.fixedZones, recordKey(h.Domain, h.RR))
			}
		}
		if !r.owns(h.Description) {
			f.unmanagedRecords[recordKey(h.FQDN(), h.RR)] = true
			if h.Hostname == "*" && isAddress(h.RR) && h.Enabled == "1" {
				f.unmanagedWildcards = append(f.unmanagedWildcards, recordKey(h.Domain, h.RR))
			}
		}
		for _, a := range h.Aliases {
			f.unmanagedRecords[recordKey(a.FQDN(), h.RR)] = true
			if a.Hostname == "*" && isAddress(h.RR) && h.Enabled == "1" && a.Enabled == "1" {
				f.unmanagedWildcards = append(f.unmanagedWildcards, recordKey(a.Domain, h.RR))
			}
		}
	}
	return f
}

// lost returns, sorted, the wanted records Unbound answers now that state
// would not answer.
func (r *Reconciler) lost(wanted map[string]bool, state *dnsNames) []string {
	var lost []string
	for _, k := range sortedKeys(wanted) {
		if r.active.answers(k) && !state.answers(k) {
			lost = append(lost, k)
		}
	}
	return lost
}

// planDNS returns the host overrides the pass aims for, and the recordKeys
// of wanted records it leaves out on purpose: those planWildcards drops, and
// those it leaves out so that Unbound loads the result.
//
// It starts from the wildcard rules of planWildcards, then runs the pass's
// writes without making them, as if each succeeded. While Unbound would
// refuse the result (see resolve), or it would leave a wanted record
// unanswered (see repair), it changes the plan and runs it again, so a pass whose writes all succeed is not held back for a lost
// answer, and a wildcard that can never be added does not keep the names
// under it from their own records. It stops when no change helps. The
// reload's own check still runs on what the writes did.
func (r *Reconciler) planDNS(existing []opnsense.HostOverride, desired map[string]opnsense.HostOverride, wanted map[string]bool, f dnsFacts) (map[string]opnsense.HostOverride, map[string]bool) {
	p := &plan{exclude: map[string]string{}, keep: map[string]opnsense.HostOverride{}, refused: map[string]bool{}}
	build := func(log *zap.Logger) (map[string]opnsense.HostOverride, map[string]bool) {
		target := map[string]opnsense.HostOverride{}
		for k, h := range desired {
			if _, ok := p.exclude[k]; !ok {
				target[k] = h
			}
		}
		dropped := planWildcards(log, target, f)
		for _, k := range sortedKeys(p.exclude) {
			h := desired[k]
			if h.Hostname == "*" {
				log.Warn("wildcard would put a record the pass cannot remove inside its zone; leaving the wildcard out",
					zap.String("fqdn", h.FQDN()), zap.String("record", p.exclude[k]))
			} else {
				log.Warn("name is in the redirect zone of a wildcard the pass cannot remove; leaving it out",
					zap.String("fqdn", h.FQDN()), zap.String("wildcard", p.exclude[k]))
			}
			dropped[recordKey(h.FQDN(), h.RR)] = true
		}
		for k, h := range p.keep {
			target[k] = h
		}
		return target, dropped
	}
	for range 2*(len(desired)+len(existing)) + 1 {
		target, dropped := build(zap.NewNop())
		end, _, _ := r.writeDNS(context.Background(), existing, target, f, true)
		if r.resolve(existing, desired, target, end, f, p) {
			continue
		}
		check := map[string]bool{}
		for k := range wanted {
			if !dropped[k] {
				check[k] = true
			}
		}
		if !r.repair(existing, desired, target, end, check, p) {
			break
		}
	}
	return build(r.log)
}

// plan holds the changes planDNS makes to the rows it aims for: the desired
// rows it leaves out, each with the record or wildcard that keeps it out,
// the existing owned rows it keeps, and the rows it may not keep.
type plan struct {
	exclude map[string]string
	keep    map[string]opnsense.HostOverride
	refused map[string]bool
}

// resolve makes one change to p for the first record, in sorted order, that
// Unbound would refuse in the planned result end, and reports whether it
// made one. Unbound must load the rows the pass leaves, because OPNsense
// rebuilds Unbound's configuration from them by itself. In turn, it:
//
//   - leaves out or stops keeping the owned wildcards that make the zone,
//     when the pass can remove all of them;
//   - otherwise leaves out or stops keeping the owned record, when the pass
//     can remove every row that makes it;
//   - otherwise keeps the deepest owned wildcard the pass would delete
//     between the record and the zone, whose zone held the record.
//
// A conflict among rows the pass cannot remove is left for the reload's
// check to report.
func (r *Reconciler) resolve(existing []opnsense.HostOverride, desired, target map[string]opnsense.HostOverride, end *dnsNames, f dnsFacts, p *plan) bool {
	conflicts := end.conflicts()
	for _, k := range sortedKeys(conflicts) {
		zone := strings.TrimPrefix(conflicts[k], "*.")
		name, _ := splitRecordKey(k)
		isZone := func(rk string) bool {
			n, rr := splitRecordKey(rk)
			return isAddress(rr) && n == "*."+zone
		}
		isRecord := func(rk string) bool { return renderedKey(rk) == k && !isZone(rk) }
		if r.drop(end, target, desired, f, p, isZone, k) || r.drop(end, target, desired, f, p, isRecord, "*."+zone) {
			return true
		}
		best, bestKey := opnsense.HostOverride{}, ""
		for _, h := range existing {
			hk := hostOverrideKey(h)
			d := strings.ToLower(h.Domain)
			if !r.owns(h.Description) || h.Hostname != "*" || !isAddress(h.RR) || h.Enabled != "1" || p.refused[hk] {
				continue
			}
			if _, ok := target[hk]; ok {
				continue
			}
			if within(name, d) && d != zone && within(d, zone) && len(d) > len(best.Domain) {
				best, bestKey = h, hk
			}
		}
		if bestKey != "" {
			p.keep[bestKey] = best
			return true
		}
	}
	return false
}

// drop leaves out, or stops keeping, every planned row whose recordKey match
// selects, and reports whether it changed p. It does nothing when one is a
// row the pass cannot remove: one this instance does not own, or an owned
// row with aliases. why names the record or wildcard that keeps the rows
// out.
func (r *Reconciler) drop(end *dnsNames, target, desired map[string]opnsense.HostOverride, f dnsFacts, p *plan, match func(string) bool, why string) bool {
	var keys []string
	for rk := range end.served {
		if !match(rk) {
			continue
		}
		if f.unmanagedRecords[rk] || f.fixed[rk] {
			return false
		}
		keys = append(keys, rk)
	}
	changed := false
	for _, rk := range keys {
		for tk, h := range target {
			if recordKey(h.FQDN(), h.RR) != rk {
				continue
			}
			if _, ok := p.keep[tk]; ok {
				delete(p.keep, tk)
				p.refused[tk], changed = true, true
			} else if _, ok := desired[tk]; ok {
				p.exclude[tk], changed = why, true
			}
		}
	}
	return changed
}

// repair makes one change to p for the first wanted record
// the planned result end does not answer, and reports whether it made one.
// It leaves out a wanted wildcard over the record that the pass could not
// add, so the record is planned without it. Otherwise, when Unbound answers
// the record now, it keeps the owned row that answers it: the record itself,
// or one at the top of its closest zone, unless resolve refused it.
func (r *Reconciler) repair(existing []opnsense.HostOverride, desired, target map[string]opnsense.HostOverride, end *dnsNames, check map[string]bool, p *plan) bool {
	for _, k := range sortedKeys(check) {
		if end.answers(k) {
			continue
		}
		name, rr := splitRecordKey(k)
		for _, tk := range sortedKeys(target) {
			h := target[tk]
			if h.Hostname != "*" || end.served[recordKey(h.FQDN(), h.RR)] > 0 {
				continue
			}
			if _, ok := desired[tk]; ok && within(name, strings.ToLower(h.Domain)) {
				record, _ := newConflict(end, h)
				if record == "" {
					record = k
				}
				p.exclude[tk] = record
				return true
			}
		}
		if !r.active.answers(k) {
			continue
		}
		_, zones := r.active.view()
		zone := closestZone(zones, name)
		for _, h := range existing {
			if !r.owns(h.Description) {
				continue
			}
			hk := hostOverrideKey(h)
			if _, ok := target[hk]; ok {
				continue
			}
			if _, ok := p.keep[hk]; ok || p.refused[hk] {
				continue
			}
			// The row answers k when it is k, or a record of k's type at
			// the top of k's closest zone, such as the zone's wildcard.
			rk := recordKey(h.FQDN(), h.RR)
			atTop := zone != "" && zone != name && renderedKey(rk) == recordKey(zone, rr)
			if rk == k || atTop {
				p.keep[hk] = h
				return true
			}
		}
	}
	return false
}

// writeDNS deletes the owned rows not in target and adds the rows of target
// that are missing, and returns the rows OPNsense then holds. With dry set it
// makes no writes and logs nothing, and treats every write as successful.
//
// An owned row with aliases is never deleted: OPNsense deletes a host's
// aliases with it, and the aliases are not ours. An add waits while it would
// put a record inside a redirect zone, or a record inside the zone it makes,
// for example while a row the pass failed to delete remains.
func (r *Reconciler) writeDNS(ctx context.Context, existing []opnsense.HostOverride, target map[string]opnsense.HostOverride, f dnsFacts, dry bool) (*dnsNames, bool, []error) {
	log := r.log
	if dry {
		log = zap.NewNop()
	}
	var errs []error
	changed := false
	state := newDNSNames(existing)
	missing := map[string]opnsense.HostOverride{}
	for k, h := range target {
		missing[k] = h
	}
	for _, h := range existing {
		if !r.owns(h.Description) {
			continue
		}
		key := hostOverrideKey(h)
		if _, want := missing[key]; want {
			delete(missing, key) // present; any duplicate row is deleted on a later iteration
			continue
		}
		if len(h.Aliases) > 0 {
			log.Warn("host override has aliases not managed by this instance; leaving it alone",
				zap.String("fqdn", h.FQDN()), zap.String("uuid", h.UUID))
			continue
		}
		if !dry {
			if err := r.gw.DelHostOverride(ctx, h.UUID); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		changed = true
		state.remove(h.FQDN(), h.RR, h.Enabled == "1")
		log.Info("removed host override", zap.String("fqdn", h.FQDN()), zap.String("uuid", h.UUID))
	}

	for _, key := range sortedKeys(missing) {
		h := missing[key]
		if f.unmanagedRecords[recordKey(h.FQDN(), h.RR)] {
			log.Warn("host override exists but is not managed by this instance; leaving it alone",
				zap.String("fqdn", h.FQDN()))
			continue
		}
		if record, wildcard := newConflict(state, h); record != "" {
			log.Warn("adding this host override now would put a record inside a redirect zone; adding it on a later pass",
				zap.String("fqdn", h.FQDN()), zap.String("record", record), zap.String("wildcard", wildcard))
			continue
		}
		uuid := ""
		if !dry {
			var err error
			if uuid, err = r.gw.AddHostOverride(ctx, h); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		changed = true
		state.add(h.FQDN(), h.RR, true)
		log.Info("added host override", zap.String("fqdn", h.FQDN()), zap.String("server", h.Server), zap.String("uuid", uuid))
	}
	return state, changed, errs
}

// newConflict returns the first record, in sorted order, that Unbound would
// refuse once h is added to state and does not refuse now, with its zone's
// wildcard, or two empty strings when there is none.
func newConflict(state *dnsNames, h opnsense.HostOverride) (record, wildcard string) {
	before := state.conflicts()
	state.add(h.FQDN(), h.RR, true)
	after := state.conflicts()
	state.remove(h.FQDN(), h.RR, true)
	for _, k := range sortedKeys(after) {
		if _, ok := before[k]; !ok {
			return k, after[k]
		}
	}
	return "", ""
}

// recordKey identifies a rendered record by its lowercased name and type,
// such as "t3.ws.home.arpa A".
func recordKey(fqdn, rr string) string {
	return strings.ToLower(fqdn) + " " + strings.ToUpper(rr)
}

func splitRecordKey(k string) (name, rr string) {
	name, rr, _ = strings.Cut(k, " ")
	return name, rr
}

func isAddress(rr string) bool { return strings.EqualFold(rr, "A") || strings.EqualFold(rr, "AAAA") }

// dnsNames counts the records Unbound serves from host overrides and their
// aliases, by recordKey: enabled rows, and for an alias, ones on an enabled
// host. An alias has its host's record type. OPNsense renders an A or AAAA
// row with host "*" as a redirect zone for its domain; every other row,
// including a TXT or MX row with host "*", is a record at its literal name.
type dnsNames struct {
	served map[string]int
}

func newDNSNames(existing []opnsense.HostOverride) *dnsNames {
	n := &dnsNames{served: map[string]int{}}
	for _, h := range existing {
		n.add(h.FQDN(), h.RR, h.Enabled == "1")
		for _, a := range h.Aliases {
			n.add(a.FQDN(), h.RR, h.Enabled == "1" && a.Enabled == "1")
		}
	}
	return n
}

func (n *dnsNames) add(fqdn, rr string, served bool) {
	if served {
		n.served[recordKey(fqdn, rr)]++
	}
}

func (n *dnsNames) remove(fqdn, rr string, served bool) {
	k := recordKey(fqdn, rr)
	if served {
		if n.served[k]--; n.served[k] <= 0 {
			delete(n.served, k)
		}
	}
}

// view returns the served rows as Unbound loads them: each record by
// recordKey, with an A or AAAA row with host "*" as a record at its domain,
// and the domains of the redirect zones those rows make.
func (n *dnsNames) view() (records, zones map[string]bool) {
	records, zones = map[string]bool{}, map[string]bool{}
	for k := range n.served {
		records[renderedKey(k)] = true
		if name, rr := splitRecordKey(k); isAddress(rr) && strings.HasPrefix(name, "*.") {
			zones[name[2:]] = true
		}
	}
	return records, zones
}

// renderedKey returns the recordKey Unbound holds for the row k: an A or
// AAAA wildcard is a record at its domain, and every other row is a record
// at its literal name.
func renderedKey(k string) string {
	name, rr := splitRecordKey(k)
	if domain, ok := strings.CutPrefix(name, "*."); ok && isAddress(rr) {
		return recordKey(domain, rr)
	}
	return k
}

// closestZone returns the domain of the most specific redirect zone at or
// above name, which is the zone Unbound answers name from, or "".
func closestZone(zones map[string]bool, name string) string {
	best := ""
	for domain := range zones {
		if within(name, domain) && len(domain) > len(best) {
			best = domain
		}
	}
	return best
}

// answers reports whether Unbound would answer the record k. A name at or
// above every redirect zone over it is answered by a record of its own. A
// name under the domain of its closest redirect zone is answered by every
// record at the top of that zone, of any type, the zone's wildcards among
// them.
func (n *dnsNames) answers(k string) bool {
	records, zones := n.view()
	name, rr := splitRecordKey(k)
	if z := closestZone(zones, name); z != "" && z != name {
		return records[recordKey(z, rr)]
	}
	return records[k]
}

// conflicts returns the served records Unbound would refuse, by recordKey,
// each with the wildcard name of the zone it is in. Unbound refuses a record
// under the domain of its closest redirect zone. It accepts one at the
// domain itself, the top of the zone, and so a nested redirect zone too.
func (n *dnsNames) conflicts() map[string]string {
	records, zones := n.view()
	out := map[string]string{}
	for k := range records {
		name, _ := splitRecordKey(k)
		if z := closestZone(zones, name); z != "" && z != name {
			out[k] = "*." + z
		}
	}
	return out
}

// conflict returns the first record conflicts returns, in sorted order, and
// its zone's wildcard, or two empty strings when Unbound would load the
// served rows.
func (n *dnsNames) conflict() (record, wildcard string) {
	c := n.conflicts()
	for _, k := range sortedKeys(c) {
		return k, c[k]
	}
	return "", ""
}

// planWildcards applies the wildcard rules of reconcileDNS to desired. An owned
// record removed from desired here is deleted by the caller. It returns the
// recordKeys of the records it leaves out because of rows this instance does
// not own: a wildcard that would hide one, and a name Unbound would answer
// from a wildcard it does not own. Unbound may stop answering those, on
// purpose.
//
// Each name is judged by its closest redirect zone, the one Unbound answers
// it from, counting the owned wildcards kept, the enabled owned ones with
// aliases, and the enabled A and AAAA wildcards this instance does not own.
func planWildcards(log *zap.Logger, desired map[string]opnsense.HostOverride, f dnsFacts) map[string]bool {
	dropped := map[string]bool{}
	// zones maps the domain of each redirect zone to the record types of
	// its wildcards, and whether this instance owns one of that type.
	zones := map[string]map[string]bool{}
	zone := func(domain string) map[string]bool {
		if zones[domain] == nil {
			zones[domain] = map[string]bool{}
		}
		return zones[domain]
	}
	// served holds the domains of the zones Unbound will have: those of the
	// enabled wildcards the pass cannot remove, and of the owned wildcards
	// it keeps. Each is a zone of its own for the records under it.
	served := map[string]bool{}
	for _, k := range f.unmanagedWildcards {
		domain, rr := splitRecordKey(k)
		zone(domain)[rr] = false
		served[domain] = true
	}
	for _, k := range f.fixedZones {
		domain, rr := splitRecordKey(k)
		zone(domain)[rr] = true
		served[domain] = true
	}
	// Wildcards are decided deepest first: whether one would hide a record
	// depends only on the zones below it.
	var wildcards []string
	for _, key := range sortedKeys(desired) {
		if desired[key].Hostname == "*" {
			wildcards = append(wildcards, key)
		}
	}
	sort.SliceStable(wildcards, func(i, j int) bool {
		return strings.Count(desired[wildcards[i]].Domain, ".") > strings.Count(desired[wildcards[j]].Domain, ".")
	})
	for _, key := range wildcards {
		h := desired[key]
		domain := strings.ToLower(h.Domain)
		if within(domain, "in-addr.arpa") || within(domain, "ip6.arpa") {
			// OPNsense adds a PTR record under these for every A and AAAA
			// override, and Unbound refuses one inside a redirect zone.
			log.Warn("wildcard is in a reverse DNS zone; leaving it out",
				zap.String("fqdn", h.FQDN()))
			delete(desired, key)
			continue
		}
		if hidden := hiddenBy(f.unmanagedRecords, served, domain, h.RR); hidden != "" {
			log.Warn("wildcard would hide a name not managed by this instance; leaving the wildcard out",
				zap.String("fqdn", h.FQDN()), zap.String("hidden", hidden))
			dropped[recordKey(h.FQDN(), h.RR)] = true
			delete(desired, key)
			continue
		}
		zone(domain)[strings.ToUpper(h.RR)] = true
		served[domain] = true
	}
	// held holds the records the pass cannot remove, which an owned
	// wildcard at their domain keeps at the top of its zone.
	held := map[string]bool{}
	for k := range f.unmanagedRecords {
		held[k] = true
	}
	for k := range f.fixed {
		held[k] = true
	}
	domains := map[string]bool{}
	for d := range zones {
		domains[d] = true
	}
	for _, key := range sortedKeys(desired) {
		h := desired[key]
		name, rr := strings.ToLower(h.FQDN()), strings.ToUpper(h.RR)
		z := closestZone(domains, name)
		if h.Hostname == "*" {
			// A wildcard is at the top of its own zone, which nests inside
			// the closest zone above it. Alone at its domain and under an
			// owned wildcard of its type, it adds nothing.
			name = strings.ToLower(h.Domain)
			delete(domains, name)
			z = closestZone(domains, name)
			if owned := zones[z][rr]; z != "" && owned && len(zones[name]) == 1 && !heldAt(held, name) {
				delete(zones, name)
				delete(desired, key) // answered by the owned wildcard
				continue
			}
			domains[name] = true
			continue
		}
		if z == "" {
			continue
		}
		owned, ok := zones[z][rr]
		switch {
		case ok && owned:
			delete(desired, key) // answered by the owned wildcard
		case z != name:
			// Unbound refuses a record under its closest zone's domain.
			fallthrough
		case ok:
			// One at the domain itself is accepted, but one of the
			// zone's type would change the wildcard's answer there.
			log.Warn("name is in the redirect zone of a wildcard the pass cannot remove; leaving it out",
				zap.String("fqdn", h.FQDN()), zap.String("wildcard", "*."+z))
			dropped[recordKey(h.FQDN(), h.RR)] = true
			delete(desired, key)
		}
	}
	return dropped
}

// hiddenBy returns the first record in records, recordKeys in sorted order,
// whose answer a wildcard of type rr at domain would break or change, or "".
// That is a record whose closest redirect zone the wildcard would become,
// under domain, or at domain with type rr, where Unbound would add the
// wildcard's address to it. An A or AAAA wildcard in records is a record at
// its own domain, and served holds the domains of the other zones Unbound
// will have, so a record inside one below domain, or one of the other type
// at domain, is left alone.
func hiddenBy(records, served map[string]bool, domain, rr string) string {
	zones := map[string]bool{domain: true}
	for d := range served {
		zones[d] = true
	}
	for _, k := range sortedKeys(records) {
		name, krr := splitRecordKey(renderedKey(k))
		if closestZone(zones, name) != domain {
			continue
		}
		if name != domain || strings.EqualFold(krr, rr) {
			return splitName(k)
		}
	}
	return ""
}

// heldAt reports whether a record in records is held at domain, where an
// owned wildcard there keeps it at the top of a zone.
func heldAt(records map[string]bool, domain string) bool {
	for k := range records {
		if splitName(renderedKey(k)) == domain {
			return true
		}
	}
	return false
}

func splitName(k string) string {
	name, _ := splitRecordKey(k)
	return name
}

// within reports whether fqdn is domain or a name under it.
func within(fqdn, domain string) bool {
	return fqdn == domain || strings.HasSuffix(fqdn, "."+domain)
}

func natKey(n opnsense.NATRule) string {
	return strings.Join([]string{n.Interface, n.Protocol, n.Destination.Port, n.Target, n.LocalPort}, "|")
}

// natListenKey identifies the WAN side of a rule, which must be unique.
func natListenKey(n opnsense.NATRule) string {
	return strings.Join([]string{n.Interface, n.Protocol, n.Destination.Port}, "|")
}

func (r *Reconciler) desiredNATRules(containers []runningContainer) map[string]opnsense.NATRule {
	desired := map[string]opnsense.NATRule{}
	for _, c := range containers {
		forwards, errs := labels.PortForwards(c.labels)
		for _, err := range errs {
			r.log.Warn("ignoring invalid port forward label", zap.String("container", c.name), zap.Error(err))
		}
		if len(forwards) == 0 {
			continue
		}
		if c.hostIP == "" {
			r.log.Warn("no host IP known for container's Docker host; skipping port forwards",
				zap.String("container", c.name))
			continue
		}
		for _, pf := range forwards {
			n := opnsense.NATRule{
				Disabled:    "0",
				Interface:   r.cfg.WANInterface,
				IPProtocol:  "inet",
				Protocol:    pf.Protocol,
				Source:      opnsense.Endpoint{Network: "any"},
				Destination: opnsense.Endpoint{Network: r.cfg.WANInterface + "ip", Port: pf.SrcPort},
				Target:      c.hostIP,
				LocalPort:   pf.DstPort,
				Pass:        "pass",
				Description: r.describe(c.name, pf.Description),
			}
			if _, dup := desired[natKey(n)]; !dup {
				desired[natKey(n)] = n
			}
		}
	}
	return desired
}

func (r *Reconciler) reconcileNAT(ctx context.Context, containers []runningContainer) error {
	desired := r.desiredNATRules(containers)
	existing, err := r.gw.SearchNATRules(ctx)
	if err != nil {
		return err
	}

	var errs []error
	changed := false
	listening := map[string]bool{}
	for _, n := range existing {
		if !r.owns(n.Description) {
			listening[natListenKey(n)] = true
			continue
		}
		key := natKey(n)
		if _, want := desired[key]; want {
			delete(desired, key)
			listening[natListenKey(n)] = true
			continue
		}
		if err := r.gw.DelNATRule(ctx, n.UUID); err != nil {
			errs = append(errs, err)
			continue
		}
		changed = true
		r.log.Info("removed port forward", zap.String("description", n.Description), zap.String("uuid", n.UUID))
	}

	for _, key := range sortedKeys(desired) {
		n := desired[key]
		if listening[natListenKey(n)] {
			r.log.Warn("another rule already forwards this WAN port; skipping",
				zap.String("protocol", n.Protocol), zap.String("port", n.Destination.Port),
				zap.String("description", n.Description))
			continue
		}
		uuid, err := r.gw.AddNATRule(ctx, n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		listening[natListenKey(n)] = true
		changed = true
		r.log.Info("added port forward", zap.String("protocol", n.Protocol),
			zap.String("wanPort", n.Destination.Port), zap.String("target", n.Target),
			zap.String("localPort", n.LocalPort), zap.String("uuid", uuid))
	}

	if changed {
		if err := r.gw.ApplyFirewall(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Run reconciles once, then again after container start/stop events and on
// every resync interval, until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) {
	trigger := make(chan struct{}, 1)
	poke := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
	for _, h := range r.hosts {
		go r.watch(ctx, h, poke)
	}

	r.reconcileAndLog(ctx)

	ticker := time.NewTicker(r.cfg.ResyncInterval)
	defer ticker.Stop()
	var debounce <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			if debounce == nil {
				debounce = time.After(r.cfg.Debounce)
			}
		case <-debounce:
			debounce = nil
			r.reconcileAndLog(ctx)
		case <-ticker.C:
			r.reconcileAndLog(ctx)
		}
	}
}

func (r *Reconciler) reconcileAndLog(ctx context.Context) {
	if err := r.Reconcile(ctx); err != nil && ctx.Err() == nil {
		var unreachable *hostUnreachableError
		if errors.As(err, &unreachable) {
			return
		}
		r.log.Error("reconcile failed", zap.Error(err))
	}
}

// watch forwards container start/die events from one host to poke, and
// resubscribes with backoff when the event stream fails. Host availability
// transitions are logged by listContainers so an outage warns only once.
func (r *Reconciler) watch(ctx context.Context, h DockerHost, poke func()) {
	opts := events.ListOptions{Filters: filters.NewArgs(
		filters.Arg("type", string(events.ContainerEventType)),
		filters.Arg("event", string(events.ActionStart)),
		filters.Arg("event", string(events.ActionDie)),
	)}
	backoff := time.Second
	for ctx.Err() == nil {
		msgs, errs := h.API.Events(ctx, opts)
		healthy := true
		for healthy {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-msgs:
				if !ok {
					healthy = false
					continue
				}
				backoff = time.Second
				poke()
			case err := <-errs:
				if ctx.Err() != nil {
					return
				}
				r.log.Debug("docker event stream failed; resubscribing",
					zap.String("host", h.Name), zap.Duration("backoff", backoff), zap.Error(err))
				healthy = false
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
		poke() // events may have been missed while disconnected
	}
}
