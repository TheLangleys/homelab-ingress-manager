package unboundtest

import (
	"reflect"
	"strings"
	"testing"

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
)

func host(uuid, hostname, domain, rr, server string) opnsensetest.HostOverride {
	return opnsensetest.HostOverride{UUID: uuid, Enabled: "1", Hostname: hostname, Domain: domain, RR: rr, Server: server, Description: "test"}
}

// TestUnboundRules pins the Unbound behavior the reconciler relies on.
func TestUnboundRules(t *testing.T) {
	u := Find(t)
	for _, tc := range []struct {
		name  string
		hosts []opnsensetest.HostOverride
		ok    bool
	}{
		{"wildcard alone", []opnsensetest.HostOverride{host("1", "*", "ws.home.arpa", "A", "192.0.2.1")}, true},
		{"record under a wildcard", []opnsensetest.HostOverride{host("1", "*", "ws.home.arpa", "A", "192.0.2.1"), host("2", "t3", "ws.home.arpa", "A", "192.0.2.1")}, false},
		{"TXT under a wildcard", []opnsensetest.HostOverride{host("1", "*", "ws.home.arpa", "A", "192.0.2.1"), host("2", "t3", "ws.home.arpa", "TXT", "x")}, false},
		{"record at a wildcard's domain", []opnsensetest.HostOverride{host("1", "*", "ws.home.arpa", "A", "192.0.2.1"), host("2", "ws", "home.arpa", "TXT", "x")}, true},
		{"nested wildcards", []opnsensetest.HostOverride{host("1", "*", "ws.home.arpa", "A", "192.0.2.1"), host("2", "*", "sub.ws.home.arpa", "A", "192.0.2.2")}, true},
		{"A and AAAA wildcards on one domain", []opnsensetest.HostOverride{host("1", "*", "ws.home.arpa", "A", "192.0.2.1"), host("2", "*", "ws.home.arpa", "AAAA", "2001:db8::1")}, true},
		{"PTR under a reverse wildcard", []opnsensetest.HostOverride{host("1", "*", "2.0.192.in-addr.arpa", "A", "192.0.2.1"), host("2", "plain", "other.home.arpa", "A", "192.0.2.42")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := u.Check(t, Render(opnsensetest.Snapshot{Hosts: tc.hosts}, Options{}))
			if (err == nil) != tc.ok {
				t.Fatalf("Check() = %v, want ok %v\n%s", err, tc.ok, Render(opnsensetest.Snapshot{Hosts: tc.hosts}, Options{}))
			}
		})
	}
}

func TestStartAnswers(t *testing.T) {
	u := Find(t)
	s := u.Start(t, Render(opnsensetest.Snapshot{
		Hosts: []opnsensetest.HostOverride{
			host("1", "*", "ws.home.arpa", "A", "192.0.2.1"),
			host("2", "*", "sub.ws.home.arpa", "AAAA", "2001:db8::1"),
			host("3", "nas", "home.arpa", "A", "192.0.2.9"),
			host("4", "*", "lab.home.arpa", "AAAA", "2001:db8::2"),
			host("5", "lab", "home.arpa", "A", "192.0.2.5"),
		},
		Aliases: []opnsensetest.HostAlias{{Host: "3", Enabled: "1", Hostname: "files", Domain: "0"}},
	}, Options{}))
	for name, want := range map[string][]string{
		"t3.ws.home.arpa":    {"192.0.2.1"},
		"ws.home.arpa":       {"192.0.2.1"},
		"x.sub.ws.home.arpa": nil, // the closest zone answers AAAA only
		"files.home.arpa":    {"192.0.2.9"},
		"x.lab.home.arpa":    {"192.0.2.5"}, // a record at the top of the zone answers under it
		"missing.home.arpa":  nil,
		"example.com":        nil,
	} {
		got, err := s.A(name)
		if err != nil {
			t.Fatalf("A(%s): %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("A(%s) = %v, want %v", name, got, want)
		}
	}
}

// TestStartFailsWhenUnboundRefusesTheConfiguration checks that a failed start
// is reported with Unbound's own error instead of hanging.
func TestStartFailsWhenUnboundRefusesTheConfiguration(t *testing.T) {
	u := Find(t)
	_, err := u.start(t, Render(opnsensetest.Snapshot{Hosts: []opnsensetest.HostOverride{
		host("1", "*", "ws.home.arpa", "A", "192.0.2.1"),
		host("2", "t3", "ws.home.arpa", "A", "192.0.2.1"),
	}}, Options{}))
	if err == nil || !strings.Contains(err.Error(), "Unbound exited") {
		t.Fatalf("start() = %v, want Unbound's exit reported", err)
	}
}
