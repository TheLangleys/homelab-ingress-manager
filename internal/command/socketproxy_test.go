package command

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dockerapi "github.com/docker/docker/api"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestDockerHostsAcceptsUnresolvableRemoteHost(t *testing.T) {
	hosts, err := dockerHosts(Settings{
		HostIP: "192.168.1.10",
		DockerSocket: []string{
			"unix:///var/run/docker.sock",
			"tcp://socket-proxy-missing.invalid:2375",
		},
	})
	if err != nil {
		t.Fatalf("dockerHosts failed for unresolvable remote host: %v", err)
	}
	if len(hosts) != 2 {
		t.Fatalf("got %d hosts, want 2", len(hosts))
	}
	if hosts[0].IP != "192.168.1.10" || hosts[0].ResolveIP != nil {
		t.Errorf("local host = (%q, resolve=%v), want static 192.168.1.10", hosts[0].IP, hosts[0].ResolveIP != nil)
	}
	if hosts[1].IP != "" || hosts[1].ResolveIP == nil {
		t.Errorf("remote host = (%q, resolve=%v), want lazy resolver", hosts[1].IP, hosts[1].ResolveIP != nil)
	}
}

func TestDockerHostsFailsFastOnInvalidConfig(t *testing.T) {
	if _, err := dockerHosts(Settings{DockerSocket: []string{"not-a-valid-socket"}}); err == nil {
		t.Fatal("expected error for invalid socket URL")
	}
	if _, err := dockerHosts(Settings{
		DockerSocket: []string{"tcp://worker.internal:2375"},
		DockerCerts:  []string{"/nonexistent/certs/dir"},
	}); err == nil {
		t.Fatal("expected error for missing TLS certs directory")
	}
}

func TestWrapRemoteSocketsDegradesWhenUnreachable(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	sockets, certs, wrapped, stop, err := wrapRemoteSockets(
		[]string{"unix:///var/run/docker.sock", "tcp://socket-proxy-missing.invalid:2375"},
		nil,
		zap.New(core),
	)
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()

	if !wrapped {
		t.Fatal("expected remote socket to be wrapped")
	}
	if sockets[0] != "unix:///var/run/docker.sock" {
		t.Errorf("local socket modified: %q", sockets[0])
	}
	if !strings.HasPrefix(sockets[1], "tcp://127.0.0.1:") {
		t.Fatalf("expected loopback proxy address, got %q", sockets[1])
	}
	if len(certs) != 0 {
		t.Errorf("unexpected certs %v", certs)
	}

	baseURL := "http://" + strings.TrimPrefix(sockets[1], "tcp://")

	// /_ping succeeds synthetically so caddy-docker-proxy starts.
	resp, err := http.Get(baseURL + "/_ping")
	if err != nil {
		t.Fatalf("GET /_ping: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "OK" || resp.Header.Get("Api-Version") != dockerapi.DefaultVersion {
		t.Fatalf("/_ping = %d %q Api-Version=%q", resp.StatusCode, body, resp.Header.Get("Api-Version"))
	}

	// NetworkList returns an empty JSON array so ingress network discovery keeps working.
	resp, err = http.Get(baseURL + "/v1.51/networks")
	if err != nil {
		t.Fatalf("GET /v1.51/networks: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("/v1.51/networks = %d %q", resp.StatusCode, body)
	}

	// ContainerList and single-network inspect still fail with 502.
	for _, p := range []string{"/v1.51/containers/json", "/v1.51/networks/abc123"} {
		resp, err := http.Get(baseURL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Errorf("GET %s = %d, want 502", p, resp.StatusCode)
		}
	}

	// Only one transition warning was logged across all four failed calls.
	if got := logs.FilterMessage("remote docker socket unreachable; continuing with reachable hosts").Len(); got != 1 {
		t.Errorf("unreachable warning count = %d, want 1", got)
	}
}

func TestWrapRemoteSocketsForwardsAndRecovers(t *testing.T) {
	// Reserve a loopback port, close it so the upstream starts down, then
	// start a real HTTP server on that same port to verify recovery.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	core, logs := observer.New(zapcore.InfoLevel)
	sockets, _, wrapped, stop, err := wrapRemoteSockets([]string{"tcp://" + addr}, nil, zap.New(core))
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()
	if !wrapped {
		t.Fatal("expected wrapped")
	}

	proxyURL := "http://" + strings.TrimPrefix(sockets[0], "tcp://")

	// While upstream is down, /_ping returns synthetic 200 and /containers/json returns 502.
	resp, err := http.Get(proxyURL + "/_ping")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("down /_ping status = %d, want 200", resp.StatusCode)
	}
	resp, err = http.Get(proxyURL + "/v1.51/containers/json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("down /containers/json status = %d, want 502", resp.StatusCode)
	}

	// Bring upstream up on the same address.
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("re-listen %s: %v", addr, err)
	}
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("Api-Version", "1.56")
			_, _ = w.Write([]byte("OK"))
		case "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"abc"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	upstream.Listener = ln2
	upstream.Start()
	defer upstream.Close()

	resp, err = http.Get(proxyURL + "/v1.51/containers/json")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `[{"Id":"abc"}]` {
		t.Fatalf("recovered /containers/json = %d %q", resp.StatusCode, body)
	}
	if got := logs.FilterMessage("remote docker socket recovered").Len(); got != 1 {
		t.Errorf("recovery info count = %d, want 1", got)
	}
}

func TestWrapRemoteSocketsFailsFastOnInvalidConfig(t *testing.T) {
	if _, _, _, _, err := wrapRemoteSockets([]string{"bad-socket"}, nil, zap.NewNop()); err == nil {
		t.Fatal("expected error for invalid socket URL")
	}
	if _, _, _, _, err := wrapRemoteSockets(
		[]string{"tcp://worker.internal:2375"},
		[]string{"/nonexistent/certs/dir"},
		zap.NewNop(),
	); err == nil {
		t.Fatal("expected error for missing certs dir")
	}
}

func TestWrapRemoteSocketsSkipsLocalOnly(t *testing.T) {
	sockets, certs, wrapped, stop, err := wrapRemoteSockets([]string{"unix:///var/run/docker.sock"}, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()
	if wrapped || len(sockets) != 1 || sockets[0] != "unix:///var/run/docker.sock" || len(certs) != 0 {
		t.Fatalf("unexpected result: sockets=%v certs=%v wrapped=%v", sockets, certs, wrapped)
	}
}
