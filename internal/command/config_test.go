package command

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
)

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

var defaultFlags = flagValues{mode: "standalone", labelPrefix: "caddy"}

func TestLoadSettingsDisabled(t *testing.T) {
	s, err := loadSettings(env(nil), defaultFlags)
	if err != nil || s.Enabled() {
		t.Fatalf("expected disabled without error, got %v %v", s.Enabled(), err)
	}
}

func TestLoadSettings(t *testing.T) {
	s, err := loadSettings(env(map[string]string{
		"OPNSENSE_URL":                  "https://192.168.1.1",
		"OPNSENSE_API_KEY":              "k",
		"OPNSENSE_API_SECRET":           "s",
		"OPNSENSE_INSECURE_SKIP_VERIFY": "true",
		"INGRESS_HOST_IP":               "192.168.1.10",
		"INGRESS_INSTANCE":              "edge",
		"INGRESS_RESYNC_INTERVAL":       "1m",
		"CADDY_DOCKER_LABEL_PREFIX":     "proxy",
		"CADDY_DOCKER_SOCKETS":          "unix:///var/run/docker.sock,tcp://10.0.0.2:2375",
	}), flagValues{mode: "controller", labelPrefix: "caddy", dockerSockets: "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Enabled() || !s.OPNsense.InsecureSkipVerify || s.Mode != "controller" {
		t.Errorf("unexpected settings %+v", s)
	}
	if s.Reconciler.LabelPrefix != "proxy" || s.Reconciler.DNSTarget != "192.168.1.10" ||
		s.Reconciler.Instance != "edge" || s.Reconciler.WANInterface != "wan" || s.Reconciler.ResyncInterval != time.Minute {
		t.Errorf("unexpected reconciler config %+v", s.Reconciler)
	}
	if !reflect.DeepEqual(s.DockerSocket, []string{"unix:///var/run/docker.sock", "tcp://10.0.0.2:2375"}) {
		t.Errorf("unexpected sockets %v", s.DockerSocket)
	}
}

func TestLoadSettingsDNSTargetOverride(t *testing.T) {
	s, err := loadSettings(env(map[string]string{
		"OPNSENSE_URL": "https://fw", "OPNSENSE_API_KEY": "k", "OPNSENSE_API_SECRET": "s",
		"INGRESS_HOST_IP": "192.168.1.10", "INGRESS_DNS_TARGET": "192.168.1.11",
	}), defaultFlags)
	if err != nil || s.Reconciler.DNSTarget != "192.168.1.11" || s.HostIP != "192.168.1.10" {
		t.Fatalf("got %+v, %v", s, err)
	}
}

func TestLoadSettingsErrors(t *testing.T) {
	base := map[string]string{"OPNSENSE_URL": "https://fw", "OPNSENSE_API_KEY": "k", "OPNSENSE_API_SECRET": "s"}
	tests := map[string]map[string]string{
		"OPNSENSE_API_SECRET":           {"OPNSENSE_API_SECRET": ""},
		"OPNSENSE_URL":                  {"OPNSENSE_URL": "fw"},
		"INGRESS_HOST_IP":               {"INGRESS_HOST_IP": "nas.lan"},
		"OPNSENSE_INSECURE_SKIP_VERIFY": {"OPNSENSE_INSECURE_SKIP_VERIFY": "maybe"},
		"INGRESS_RESYNC_INTERVAL":       {"INGRESS_RESYNC_INTERVAL": "-1s"},
	}
	for want, override := range tests {
		vars := map[string]string{}
		for k, v := range base {
			vars[k] = v
		}
		for k, v := range override {
			vars[k] = v
		}
		_, err := loadSettings(env(vars), defaultFlags)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: expected error mentioning it, got %v", want, err)
		}
	}
}

func TestSocketHostResolver(t *testing.T) {
	calls := 0
	ipsByHost := map[string][]net.IP{
		"nas.lan":  {net.ParseIP("fd00::20"), net.ParseIP("192.168.1.20")},
		"v6.lan":   {net.ParseIP("fd00::30")},
		"swap.lan": {net.ParseIP("192.168.1.40")},
	}
	lookup := func(_ context.Context, host string) ([]net.IP, error) {
		calls++
		if ips, ok := ipsByHost[host]; ok {
			return ips, nil
		}
		return nil, errors.New("no such host")
	}

	staticTests := []struct {
		socket, want string
	}{
		{"", "192.168.1.10"},
		{"unix:///var/run/docker.sock", "192.168.1.10"},
		{"tcp://127.0.0.1:2375", "192.168.1.10"},
		{"tcp://192.168.1.30:2375", "192.168.1.30"},
	}
	for _, tt := range staticTests {
		got, resolve := socketHostResolver(tt.socket, "192.168.1.10", lookup)
		if got != tt.want || resolve != nil {
			t.Errorf("socketHostResolver(%q) = (%q, %v), want (%q, nil)", tt.socket, got, resolve != nil, tt.want)
		}
	}
	if calls != 0 {
		t.Fatalf("static sockets should not trigger DNS lookups, got %d", calls)
	}

	// Remote hostnames are not resolved until the returned resolver is called.
	staticIP, resolve := socketHostResolver("https://nas.lan:2376", "192.168.1.10", lookup)
	if staticIP != "" || resolve == nil {
		t.Fatalf("expected lazy resolver for nas.lan, got (%q, %v)", staticIP, resolve != nil)
	}
	if calls != 0 {
		t.Fatalf("remote hostname should not resolve eagerly, got %d calls", calls)
	}
	got, err := resolve(context.Background())
	if err != nil || got != "192.168.1.20" {
		t.Fatalf("resolve(nas.lan) = (%q, %v), want (192.168.1.20, nil)", got, err)
	}

	// Missing and IPv6-only hosts fail lazily when resolved.
	_, resolveMissing := socketHostResolver("tcp://missing.lan:2375", "192.168.1.10", lookup)
	if _, err := resolveMissing(context.Background()); err == nil || !strings.Contains(err.Error(), "missing.lan") {
		t.Fatalf("expected error naming missing.lan, got %v", err)
	}
	_, resolveV6 := socketHostResolver("tcp://v6.lan:2375", "192.168.1.10", lookup)
	if _, err := resolveV6(context.Background()); err == nil || !strings.Contains(err.Error(), "no IPv4") {
		t.Fatalf("expected no IPv4 error, got %v", err)
	}

	// Subsequent calls observe updated DNS answers.
	_, resolveSwap := socketHostResolver("tcp://swap.lan:2375", "192.168.1.10", lookup)
	if got, err := resolveSwap(context.Background()); err != nil || got != "192.168.1.40" {
		t.Fatalf("first resolve(swap.lan) = (%q, %v)", got, err)
	}
	ipsByHost["swap.lan"] = []net.IP{net.ParseIP("192.168.1.41")}
	if got, err := resolveSwap(context.Background()); err != nil || got != "192.168.1.41" {
		t.Fatalf("second resolve(swap.lan) = (%q, %v)", got, err)
	}
}
