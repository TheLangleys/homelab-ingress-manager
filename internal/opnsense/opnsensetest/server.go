// Package opnsensetest provides an in-memory fake of the OPNsense API endpoints
// used by homelab-ingress-manager. It mirrors the request and response shapes
// of OPNsense 26.x (see the Unbound and Firewall DNat models in opnsense/core),
// including HTTP 200 responses with result "failed" on validation errors and
// flattened dotted keys in NAT search rows.
package opnsensetest

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	// APIKey and APISecret are the credentials the fake server accepts.
	APIKey    = "test-key"
	APISecret = "test-secret"
)

// HostOverride is a stored Unbound host override.
type HostOverride struct {
	UUID        string `json:"uuid"`
	Enabled     string `json:"enabled"`
	Hostname    string `json:"hostname"`
	Domain      string `json:"domain"`
	RR          string `json:"rr"`
	Server      string `json:"server"`
	Description string `json:"description"`
}

// HostAlias is a stored alias of a host override. Blank Hostname or Domain
// fall back to the host's, as in OPNsense.
type HostAlias struct {
	UUID        string `json:"uuid"`
	Host        string `json:"-"`
	Enabled     string `json:"enabled"`
	Hostname    string `json:"hostname"`
	Domain      string `json:"domain"`
	Description string `json:"description"`
}

// NATRule is a stored destination NAT rule.
type NATRule struct {
	UUID               string
	Disabled           string
	Interface          string
	IPProtocol         string
	Protocol           string
	SourceNetwork      string
	SourcePort         string
	DestinationNetwork string
	DestinationPort    string
	Target             string
	LocalPort          string
	Pass               string
	Description        string
}

// Snapshot is the host overrides and aliases Unbound was reconfigured with.
type Snapshot struct {
	Hosts   []HostOverride
	Aliases []HostAlias
}

// Server is a fake OPNsense instance.
type Server struct {
	*httptest.Server

	mu      sync.Mutex
	seq     int
	hosts   []HostOverride
	aliases []HostAlias
	rules   []NATRule
	reloads []Snapshot
	// failedReloads is how many Unbound reconfigures still answer HTTP 200
	// with status "failed".
	failedReloads int
	calls         map[string]int
	fail          map[string]int
}

// New starts a fake server that is closed when the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{calls: map[string]int{}, fail: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/unbound/settings/search_host_override", s.searchHosts)
	mux.HandleFunc("/api/unbound/settings/add_host_override", s.addHost)
	mux.HandleFunc("/api/unbound/settings/del_host_override/{uuid}", s.delHost)
	mux.HandleFunc("/api/unbound/service/reconfigure", s.reconfigureUnbound)
	mux.HandleFunc("/api/firewall/d_nat/search_rule", s.searchRules)
	mux.HandleFunc("/api/firewall/d_nat/add_rule", s.addRule)
	mux.HandleFunc("/api/firewall/d_nat/del_rule/{uuid}", s.delRule)
	mux.HandleFunc("/api/firewall/d_nat/apply", s.status)
	s.Server = httptest.NewServer(s.middleware(mux))
	t.Cleanup(s.Close)
	return s
}

// SeedHostOverride stores h as if it had been created through the UI and returns its UUID.
func (s *Server) SeedHostOverride(h HostOverride) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	h.UUID = s.nextUUID()
	s.hosts = append(s.hosts, h)
	return h.UUID
}

// SeedHostAlias stores a as an alias of the host with UUID host, as if it had
// been created through the UI, and returns its UUID.
func (s *Server) SeedHostAlias(host string, a HostAlias) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	a.UUID = s.nextUUID()
	a.Host = host
	s.aliases = append(s.aliases, a)
	return a.UUID
}

// FailReloadStatus makes the next n Unbound reconfigures answer HTTP 200 with
// status "failed", as OPNsense does when the service action fails.
func (s *Server) FailReloadStatus(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failedReloads = n
}

// Reloads returns what each successful Unbound reconfigure applied, oldest first.
func (s *Server) Reloads() []Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Snapshot(nil), s.reloads...)
}

// HostAliases returns a copy of the stored host aliases.
func (s *Server) HostAliases() []HostAlias {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HostAlias(nil), s.aliases...)
}

// SeedNATRule stores r as if it had been created through the UI and returns its UUID.
func (s *Server) SeedNATRule(r NATRule) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.UUID = s.nextUUID()
	s.rules = append(s.rules, r)
	return r.UUID
}

// HostOverrides returns a copy of the stored host overrides.
func (s *Server) HostOverrides() []HostOverride {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]HostOverride(nil), s.hosts...)
}

// NATRules returns a copy of the stored NAT rules.
func (s *Server) NATRules() []NATRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]NATRule(nil), s.rules...)
}

// Calls returns how many authenticated requests were made to path.
func (s *Server) Calls(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[path]
}

// FailNext makes the next n requests to path return HTTP 500.
func (s *Server) FailNext(path string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail[path] = n
}

func (s *Server) nextUUID() string {
	s.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", s.seq)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, secret, ok := r.BasicAuth()
		if !ok || key != APIKey || secret != APISecret {
			w.WriteHeader(http.StatusUnauthorized)
			writeJSON(w, map[string]any{"status": 401, "message": "Authentication Failed"})
			return
		}
		if r.Method != http.MethodPost && !strings.Contains(r.URL.Path, "/search_") {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		path := r.URL.Path
		if i := strings.Index(path, "/del_"); i >= 0 {
			path = path[:strings.LastIndex(path, "/")]
		}
		s.mu.Lock()
		s.calls[path]++
		failing := s.fail[path] > 0
		if failing {
			s.fail[path]--
		}
		s.mu.Unlock()
		if failing {
			http.Error(w, "injected failure", http.StatusInternalServerError)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func search[T any](w http.ResponseWriter, rows []T) {
	writeJSON(w, map[string]any{"rows": rows, "rowCount": len(rows), "total": len(rows), "current": 1})
}

func failed(w http.ResponseWriter, validations map[string]string) {
	writeJSON(w, map[string]any{"result": "failed", "validations": validations})
}

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]string{"status": "ok"})
}

func (s *Server) reconfigureUnbound(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.failedReloads > 0 {
		s.failedReloads--
		s.mu.Unlock()
		writeJSON(w, map[string]string{"status": "failed", "status_msg": "Unbound failed to start"})
		return
	}
	s.reloads = append(s.reloads, Snapshot{
		Hosts:   append([]HostOverride(nil), s.hosts...),
		Aliases: append([]HostAlias(nil), s.aliases...),
	})
	s.mu.Unlock()
	s.status(w, r)
}

// searchHosts mirrors OPNsense's searchHostOverrideAction: each alias is a
// "_children" row that copies its host and overrides enabled, hostname,
// domain and description with the alias's own, possibly blank, values.
func (s *Server) searchHosts(w http.ResponseWriter, _ *http.Request) {
	hosts, aliases := s.HostOverrides(), s.HostAliases()
	rows := make([]map[string]any, 0, len(hosts))
	for _, h := range hosts {
		row := map[string]any{
			"uuid": h.UUID, "enabled": h.Enabled, "hostname": h.Hostname, "domain": h.Domain,
			"rr": h.RR, "server": h.Server, "description": h.Description, "isAlias": false,
		}
		var children []map[string]any
		for _, a := range aliases {
			if a.Host != h.UUID {
				continue
			}
			child := map[string]any{}
			for k, v := range row {
				child[k] = v
			}
			child["uuid"], child["isAlias"] = a.UUID, true
			child["enabled"], child["hostname"], child["domain"], child["description"] = a.Enabled, a.Hostname, a.Domain, a.Description
			children = append(children, child)
		}
		if children != nil {
			row["_children"] = children
		}
		rows = append(rows, row)
	}
	search(w, rows)
}

var (
	hostnameRe = regexp.MustCompile(`^(\*|[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?)$`)
	domainRe   = regexp.MustCompile(`(?i)^(?:(?:[a-z0-9]|[a-z0-9][a-z0-9\-]*[a-z0-9])\.)*(?:[a-z0-9]|[a-z0-9][a-z0-9\-]*[a-z0-9])$`)
)

func (s *Server) addHost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host HostOverride `json:"host"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h := body.Host
	v := map[string]string{}
	if h.Hostname != "" && !hostnameRe.MatchString(strings.ToLower(h.Hostname)) {
		v["host.hostname"] = "A valid hostname must be specified."
	}
	if !domainRe.MatchString(h.Domain) {
		v["host.domain"] = "A valid domain must be specified."
	}
	switch h.RR {
	case "A", "AAAA":
		ip := net.ParseIP(h.Server)
		if ip == nil || (h.RR == "A") != (ip.To4() != nil) {
			v["host.server"] = "The field IP address is required."
		}
	default:
		v["host.rr"] = "Option not in list."
	}
	if len(v) > 0 {
		failed(w, v)
		return
	}
	writeJSON(w, map[string]string{"result": "saved", "uuid": s.SeedHostOverride(h)})
}

func (s *Server) delHost(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, h := range s.hosts {
		if h.UUID == uuid {
			s.hosts = append(s.hosts[:i], s.hosts[i+1:]...)
			// Like OPNsense, deleting a host deletes its aliases.
			kept := s.aliases[:0]
			for _, a := range s.aliases {
				if a.Host != uuid {
					kept = append(kept, a)
				}
			}
			s.aliases = kept
			writeJSON(w, map[string]string{"result": "deleted"})
			return
		}
	}
	writeJSON(w, map[string]string{"result": "not found"})
}

func (s *Server) searchRules(w http.ResponseWriter, _ *http.Request) {
	rows := []map[string]any{}
	for _, r := range s.NATRules() {
		rows = append(rows, map[string]any{
			"uuid":                r.UUID,
			"disabled":            r.Disabled,
			"interface":           r.Interface,
			"ipprotocol":          r.IPProtocol,
			"protocol":            r.Protocol,
			"source.network":      r.SourceNetwork,
			"source.port":         r.SourcePort,
			"destination.network": r.DestinationNetwork,
			"destination.port":    r.DestinationPort,
			"target":              r.Target,
			"local-port":          r.LocalPort,
			"pass":                r.Pass,
			"descr":               r.Description,
			"sort_order":          "400000.0000001",
		})
	}
	// OPNsense appends automatic rules (e.g. anti-lockout) to the result.
	rows = append(rows, map[string]any{
		"uuid":         "automatic_lockout_1",
		"interface":    "lan",
		"protocol":     "tcp",
		"descr":        "Anti-Lockout Rule",
		"is_automatic": true,
	})
	search(w, rows)
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func validPortOrRange(p string) bool {
	lo, hi, isRange := strings.Cut(p, "-")
	if !isRange {
		return validPort(p)
	}
	return validPort(lo) && validPort(hi)
}

func (s *Server) addRule(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Rule struct {
			Disabled    string `json:"disabled"`
			Interface   string `json:"interface"`
			IPProtocol  string `json:"ipprotocol"`
			Protocol    string `json:"protocol"`
			Source      struct{ Network, Port string }
			Destination struct{ Network, Port string }
			Target      string `json:"target"`
			LocalPort   string `json:"local-port"`
			Pass        string `json:"pass"`
			Descr       string `json:"descr"`
		} `json:"rule"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rule := body.Rule
	v := map[string]string{}
	if rule.Interface == "" {
		v["rule.interface"] = "Interface is required."
	}
	switch rule.IPProtocol {
	case "", "inet", "inet6", "inet46":
	default:
		v["rule.ipprotocol"] = "Option not in list."
	}
	switch rule.Protocol {
	case "", "tcp", "udp", "tcp/udp":
	default:
		v["rule.protocol"] = "Option not in list."
	}
	if rule.Destination.Port != "" && !validPortOrRange(rule.Destination.Port) {
		v["rule.destination.port"] = "Please specify a valid port number, well-known name, alias or range."
	}
	if net.ParseIP(rule.Target) == nil {
		v["rule.target"] = "Please specify a valid address or alias."
	}
	if rule.LocalPort != "" && !validPort(rule.LocalPort) {
		v["rule.local-port"] = "Please specify a valid port number or alias."
	}
	switch rule.Pass {
	case "", "pass", "rule":
	default:
		v["rule.pass"] = "Option not in list."
	}
	if len(v) > 0 {
		failed(w, v)
		return
	}
	uuid := s.SeedNATRule(NATRule{
		Disabled:           rule.Disabled,
		Interface:          rule.Interface,
		IPProtocol:         rule.IPProtocol,
		Protocol:           rule.Protocol,
		SourceNetwork:      rule.Source.Network,
		SourcePort:         rule.Source.Port,
		DestinationNetwork: rule.Destination.Network,
		DestinationPort:    rule.Destination.Port,
		Target:             rule.Target,
		LocalPort:          rule.LocalPort,
		Pass:               rule.Pass,
		Description:        rule.Descr,
	})
	writeJSON(w, map[string]string{"result": "saved", "uuid": uuid})
}

func (s *Server) delRule(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, rule := range s.rules {
		if rule.UUID == uuid {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			writeJSON(w, map[string]string{"result": "deleted"})
			return
		}
	}
	writeJSON(w, map[string]string{"result": "not found"})
}
