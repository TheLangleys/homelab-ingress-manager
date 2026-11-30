// Package unboundtest checks host overrides against a real Unbound. It renders
// rows the way OPNsense does, then runs unbound-checkconf on them, or starts
// Unbound on loopback and queries it.
//
// The binaries are found on PATH. scripts/fetch-unbound.sh puts them in a
// directory without root. Tests skip the checks when they are missing,
// unless UNBOUND_REQUIRED is set, as it is in CI.
package unboundtest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
)

// Options are the OPNsense settings that change the rendered rows.
type Options struct {
	// SystemDomain is the router's domain (System > Settings > General).
	// Empty means "localdomain", OPNsense's default.
	SystemDomain string
	// TXTSupport renders each description as a TXT record, as the
	// "TXT Support" setting does.
	TXTSupport bool
}

// Render returns host_entries.conf for snap, ported from
// unbound_add_host_entries in OPNsense's plugins.inc.d/unbound.inc, with
// router records off. Rows keep their order. Every host override has
// "Add PTR" set, the default for the rows this repository creates. A TXT
// row's data is its server field, and an MX row points at mail.invalid.
func Render(snap opnsensetest.Snapshot, o Options) string {
	domain := o.SystemDomain
	if domain == "" {
		domain = "localdomain"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "local-zone: %q transparent\n", domain)
	b.WriteString("local-data-ptr: \"127.0.0.1 localhost\"\n")
	b.WriteString("local-data: \"localhost A 127.0.0.1\"\n")
	fmt.Fprintf(&b, "local-data: \"localhost.%s A 127.0.0.1\"\n", domain)
	b.WriteString("local-data-ptr: \"::1 localhost\"\n")
	b.WriteString("local-data: \"localhost AAAA ::1\"\n")
	fmt.Fprintf(&b, "local-data: \"localhost.%s AAAA ::1\"\n", domain)

	ptrs := map[string]bool{"127.0.0.1": true, "::1": true}
	for _, h := range snap.Hosts {
		if h.Enabled != "1" {
			continue
		}
		type name struct {
			hostname, domain, description string
			addptr                        bool
		}
		names := []name{{h.Hostname, h.Domain, h.Description, true}}
		for _, a := range snap.Aliases {
			if a.Enabled != "1" || a.Host != h.UUID {
				continue
			}
			// PHP's empty() treats "" and "0" as blank.
			n := name{h.Hostname, h.Domain, h.Description, false}
			if a.Hostname != "" && a.Hostname != "0" {
				n.hostname = a.Hostname
			}
			if a.Domain != "" && a.Domain != "0" {
				n.domain = a.Domain
			}
			if a.Description != "" && a.Description != "0" {
				n.description = a.Description
			}
			names = append(names, n)
		}
		for _, n := range names {
			prefix := ""
			if n.hostname != "" {
				prefix = n.hostname + "."
			}
			switch h.RR {
			case "A", "AAAA":
				if prefix == "*." {
					fmt.Fprintf(&b, "local-zone: \"%s\" redirect\n", n.domain)
					fmt.Fprintf(&b, "local-data: \"%s  IN %s %s\"\n", n.domain, h.RR, h.Server)
					break
				}
				if n.addptr && !ptrs[h.Server] {
					fmt.Fprintf(&b, "local-data-ptr: \"%s %s%s\"\n", h.Server, prefix, n.domain)
					ptrs[h.Server] = true
				}
				fmt.Fprintf(&b, "local-data: \"%s%s  IN %s %s\"\n", prefix, n.domain, h.RR, h.Server)
			case "MX":
				fmt.Fprintf(&b, "local-data: \"%s%s  IN MX 10 mail.invalid\"\n", prefix, n.domain)
			case "TXT":
				fmt.Fprintf(&b, "local-data: '%s%s  IN TXT \"%s\"'\n", prefix, n.domain, addslashes(h.Server))
			}
			if n.description != "" && n.description != "0" && o.TXTSupport && prefix != "*." {
				fmt.Fprintf(&b, "local-data: '%s%s TXT \"%s\"'\n", prefix, n.domain, addslashes(n.description))
			}
		}
	}
	return b.String()
}

func addslashes(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`, `"`, `\"`).Replace(s)
}

// Unbound runs the Unbound binaries.
type Unbound struct {
	unbound, checkconf string
}

// Find returns the Unbound binaries on PATH. It skips t when they are
// missing, or fails it when UNBOUND_REQUIRED is set.
func Find(t testing.TB) *Unbound {
	t.Helper()
	u, err := lookup()
	if err != nil {
		if os.Getenv("UNBOUND_REQUIRED") != "" {
			t.Fatalf("UNBOUND_REQUIRED is set: %v", err)
		}
		t.Skipf("skipping the real Unbound check: %v (see scripts/fetch-unbound.sh)", err)
	}
	return u
}

// Available returns the binaries, or nil when they are missing and
// UNBOUND_REQUIRED is not set. It fails t when they are required.
func Available(t testing.TB) *Unbound {
	t.Helper()
	u, err := lookup()
	if err != nil {
		if os.Getenv("UNBOUND_REQUIRED") != "" {
			t.Fatalf("UNBOUND_REQUIRED is set: %v", err)
		}
		return nil
	}
	return u
}

func lookup() (*Unbound, error) {
	unbound, err := exec.LookPath("unbound")
	if err != nil {
		return nil, err
	}
	checkconf, err := exec.LookPath("unbound-checkconf")
	if err != nil {
		return nil, err
	}
	return &Unbound{unbound: unbound, checkconf: checkconf}, nil
}

// config writes an Unbound configuration for entries into a new directory
// and returns its path. Names outside the rows get NXDOMAIN, so nothing is
// sent off the machine.
func config(t testing.TB, entries string, port int) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "host_entries.conf"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	conf := fmt.Sprintf(`server:
	interface: 127.0.0.1
	port: %d
	so-reuseport: no
	do-daemonize: no
	chroot: ""
	username: ""
	directory: %q
	pidfile: %q
	use-syslog: no
	logfile: ""
	do-not-query-localhost: yes
	local-zone: "." static
	include: %q
remote-control:
	control-enable: no
`, port, dir, filepath.Join(dir, "unbound.pid"), filepath.Join(dir, "host_entries.conf"))
	path := filepath.Join(dir, "unbound.conf")
	if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Check reports an error when Unbound would refuse entries.
func (u *Unbound) Check(t testing.TB, entries string) error {
	t.Helper()
	out, err := exec.Command(u.checkconf, config(t, entries, 53)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("unbound-checkconf: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Server is a running Unbound on loopback.
type Server struct {
	addr string
}

// Start runs Unbound with entries until t ends. It fails t when Unbound does
// not start. Another process can take the port Start picks before Unbound
// binds it, so when Unbound exits at startup Start tries again on another
// port, a few times, before it fails.
func (u *Unbound) Start(t testing.TB, entries string) *Server {
	t.Helper()
	var err error
	for range 3 {
		var s *Server
		if s, err = u.start(t, entries); err == nil {
			return s
		}
	}
	t.Fatal(err)
	return nil
}

// start runs Unbound once on a free port and waits for it to answer. It
// returns an error when Unbound exits first or does not answer in time.
func (u *Unbound) start(t testing.TB, entries string) (*Server, error) {
	t.Helper()
	port := freePort(t)
	cmd := exec.Command(u.unbound, "-d", "-c", config(t, entries, port))
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// exited is closed once Unbound has exited, so the cleanup never waits
	// for an exit it already saw.
	exited := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	s := &Server{addr: fmt.Sprintf("127.0.0.1:%d", port)}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-exited:
			return nil, fmt.Errorf("Unbound exited: %v: %s", waitErr, out.String())
		default:
		}
		if _, err := s.lookup("localhost", "ip4"); err == nil {
			return s, nil
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-exited
			return nil, fmt.Errorf("Unbound did not answer within 10s: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// syncBuffer is a strings.Builder that Unbound's output and Start can use at
// once.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// A returns the IPv4 addresses Unbound answers for name, or none when it
// answers NXDOMAIN or no data.
func (s *Server) A(name string) ([]string, error) {
	ips, err := s.lookup(name, "ip4")
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return nil, nil
	}
	return ips, err
}

func (s *Server) lookup(name, network string) ([]string, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "udp", s.addr)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ips, err := r.LookupIP(ctx, network, strings.TrimSuffix(name, ".")+".")
	var out []string
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out, err
}

func freePort(t testing.TB) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}
