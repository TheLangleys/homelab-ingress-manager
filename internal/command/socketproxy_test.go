package command

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dockerapi "github.com/docker/docker/api"
	cdpconfig "github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	cdpdocker "github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	cdpgenerator "github.com/lucaslorentz/caddy-docker-proxy/v2/generator"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"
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
	invalidSockets := []string{
		"not-a-valid-socket",
		"https://worker.invalid:badport",
		"http://worker.invalid:badport",
		"http://:2375",
	}
	for _, s := range invalidSockets {
		if _, err := dockerHosts(Settings{DockerSocket: []string{s}}); err == nil {
			t.Errorf("dockerHosts(%q): expected error for invalid socket URL", s)
		}
		if _, _, _, _, err := wrapRemoteSockets([]string{s}, nil, zap.NewNop()); err == nil {
			t.Errorf("wrapRemoteSockets(%q): expected error for invalid socket URL", s)
		}
		t.Setenv("DOCKER_HOST", s)
		if _, err := setupSocketProxies(Settings{}, zap.NewNop()); err == nil {
			t.Errorf("setupSocketProxies(DOCKER_HOST=%q): expected error", s)
		}
		t.Setenv("DOCKER_HOST", "")
		if _, err := setupSocketProxies(Settings{DockerSocket: []string{s}}, zap.NewNop()); err == nil {
			t.Errorf("setupSocketProxies(CADDY_DOCKER_SOCKETS=%q): expected error", s)
		}
	}
	if _, err := dockerHosts(Settings{
		DockerSocket: []string{"tcp://worker.internal:2375"},
		DockerCerts:  []string{"/nonexistent/certs/dir"},
	}); err == nil {
		t.Fatal("expected error for missing TLS certs directory")
	}
	if _, _, _, _, err := wrapRemoteSockets(
		[]string{"tcp://worker.internal:2375"},
		[]string{"/nonexistent/certs/dir"},
		zap.NewNop(),
	); err == nil {
		t.Fatal("expected wrapRemoteSockets error for missing certs dir")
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

	// ContainerInspect returns empty networks for default network discovery.
	resp, err = http.Get(baseURL + "/v1.51/containers/caddy123/json")
	if err != nil {
		t.Fatalf("GET /v1.51/containers/caddy123/json: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"Networks":{}`) {
		t.Fatalf("/v1.51/containers/caddy123/json = %d %q", resp.StatusCode, body)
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

	// Only one transition warning was logged across all failed calls.
	if got := logs.FilterMessage("remote docker socket unreachable; continuing with reachable hosts").Len(); got != 1 {
		t.Errorf("unreachable warning count = %d, want 1", got)
	}
}

func TestWrapRemoteSocketsRecoversOlderDaemonAPIVersion(t *testing.T) {
	// Reserve a port, close it so the worker starts down, then bring up a fake
	// Docker daemon advertising API 1.47 that rejects >1.47 with HTTP 400.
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

	// Use the same Docker client lifecycle as caddy-docker-proxy: negotiate
	// once at startup while the worker is down (synthetic 1.51).
	cli, err := dockerclient.New(dockerclient.WithHost(sockets[0]))
	if err != nil {
		t.Fatalf("create Docker client: %v", err)
	}
	defer cli.Close()

	if _, err := cli.Ping(context.Background(), dockerclient.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Fatalf("startup Ping while worker down: %v", err)
	}

	// Bring up the recovered worker advertising API 1.47.
	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("re-listen %s: %v", addr, err)
	}
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		if r.URL.Path == "/_ping" {
			_, _ = w.Write([]byte("OK"))
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1.47/") {
			http.Error(w, fmt.Sprintf("client version too new: %s", r.URL.Path), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1.47/networks":
			_, _ = w.Write([]byte(`[{"Id":"net-homelab","Name":"homelab"}]`))
		case "/v1.47/info":
			_, _ = w.Write([]byte(`{"Swarm":{"LocalNodeState":"inactive"}}`))
		case "/v1.47/containers/json":
			_, _ = w.Write([]byte(`[{"Id":"c1","Names":["/app"],"Labels":{"caddy":"recovered.home.arpa","caddy.reverse_proxy":"{{upstreams 80}}"},"NetworkSettings":{"Networks":{"homelab":{"NetworkID":"net-homelab","IPAddress":"10.0.1.50"}}}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	upstream.Listener = ln2
	upstream.Start()
	defer upstream.Close()

	// The exact same client negotiated at startup now discovers the route
	// through caddy-docker-proxy's generator without restarting.
	gen := cdpgenerator.CreateGenerator(
		[]cdpdocker.Client{cdpdocker.WrapClient(cli)},
		cdpdocker.CreateUtils(),
		&cdpconfig.Options{
			LabelPrefix:     cdpgenerator.DefaultLabelPrefix,
			IngressNetworks: []string{"homelab"},
		},
	)
	caddyfileBytes, _ := gen.GenerateCaddyfile(zap.NewNop())
	got := string(caddyfileBytes)
	if !strings.Contains(got, "recovered.home.arpa") || !strings.Contains(got, "reverse_proxy 10.0.1.50:80") {
		t.Fatalf("recovered worker route missing from Caddyfile:\n%s", got)
	}
	if got := logs.FilterMessage("remote docker socket recovered").Len(); got != 1 {
		t.Errorf("recovery info count = %d, want 1", got)
	}
}

type staticDockerUtils struct{ id string }

func (u staticDockerUtils) GetCurrentContainerID() (string, error) { return u.id, nil }

func TestDefaultNetworkDiscoverySurvivesUnreachableWorker(t *testing.T) {
	// Reachable remote worker that does not host Caddy returns 404 for Caddy's
	// container ID during default network discovery, while serving its own containers.
	reachableWorker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.51")
		switch r.URL.Path {
		case "/_ping":
			_, _ = w.Write([]byte("OK"))
		case "/v1.51/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Swarm":{"LocalNodeState":"inactive"}}`))
		case "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"r1","Names":["/worker-app"],"Labels":{"caddy":"worker.home.arpa","caddy.reverse_proxy":"{{upstreams 80}}"},"NetworkSettings":{"Networks":{"homelab":{"NetworkID":"net-1","IPAddress":"192.0.2.22"}}}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer reachableWorker.Close()

	sockets, _, _, stop, err := wrapRemoteSockets(
		[]string{
			"tcp://" + strings.TrimPrefix(reachableWorker.URL, "http://"),
			"tcp://socket-proxy-missing.invalid:2375",
		},
		nil,
		zap.NewNop(),
	)
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()

	newNegotiated := func(sock string) cdpdocker.Client {
		cli, err := dockerclient.New(dockerclient.WithHost(sock))
		if err != nil {
			t.Fatalf("create Docker client for %s: %v", sock, err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		if _, err := cli.Ping(context.Background(), dockerclient.PingOptions{NegotiateAPIVersion: true}); err != nil {
			t.Fatalf("startup Ping(%s): %v", sock, err)
		}
		return cdpdocker.WrapClient(cli)
	}

	localMock := &cdpdocker.ClientMock{
		ContainersData: []container.Summary{
			{
				ID:    "app1",
				Names: []string{"/app"},
				Labels: map[string]string{
					"caddy":               "healthy.home.arpa",
					"caddy.reverse_proxy": "{{upstreams 80}}",
				},
				NetworkSettings: &container.NetworkSettingsSummary{
					Networks: map[string]*network.EndpointSettings{
						"homelab": {NetworkID: "net-1", IPAddress: netip.MustParseAddr("192.0.2.11")},
					},
				},
			},
		},
		ContainerInspectData: map[string]container.InspectResponse{
			"caddy-self": {
				NetworkSettings: &container.NetworkSettings{
					Networks: map[string]*network.EndpointSettings{
						"homelab": {NetworkID: "net-1"},
					},
				},
			},
		},
		NetworkInspectData: map[string]network.Inspect{
			"net-1": {Network: network.Network{ID: "net-1", Name: "homelab"}},
		},
	}

	// CADDY_INGRESS_NETWORKS is unset (nil), so generator uses ContainerInspect
	// across all three hosts: local (owns caddy-self), reachable remote (404),
	// and unreachable remote (dial error).
	gen := cdpgenerator.CreateGenerator(
		[]cdpdocker.Client{localMock, newNegotiated(sockets[0]), newNegotiated(sockets[1])},
		staticDockerUtils{id: "caddy-self"},
		&cdpconfig.Options{LabelPrefix: cdpgenerator.DefaultLabelPrefix},
	)
	caddyfileBytes, _ := gen.GenerateCaddyfile(zap.NewNop())
	got := string(caddyfileBytes)
	if !strings.Contains(got, "reverse_proxy 192.0.2.11:80") {
		t.Fatalf("expected healthy local upstream IP under default network discovery, got:\n%s", got)
	}
	if !strings.Contains(got, "reverse_proxy 192.0.2.22:80") {
		t.Fatalf("expected reachable remote worker upstream IP under default network discovery, got:\n%s", got)
	}
}

func TestWrapRemoteSocketsHandlesGateway503AndPreserves403(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte("backend error"))
	}))
	defer upstream.Close()

	rawSocket := "tcp://" + strings.TrimPrefix(upstream.URL, "http://")
	sockets, _, _, stop, err := wrapRemoteSockets([]string{rawSocket}, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()

	cli, err := dockerclient.New(dockerclient.WithHost(sockets[0]))
	if err != nil {
		t.Fatalf("create Docker client: %v", err)
	}
	defer cli.Close()

	// 503 from a worker's socket proxy triggers the outage fallback on ping and networks.
	if _, err := cli.Ping(context.Background(), dockerclient.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Fatalf("Ping with upstream 503 should succeed synthetically, got %v", err)
	}
	nets, err := cli.NetworkList(context.Background(), dockerclient.NetworkListOptions{})
	if err != nil || len(nets.Items) != 0 {
		t.Fatalf("NetworkList with upstream 503 = (%v, %v), want empty list without error", nets.Items, err)
	}
	if _, err := cli.ContainerList(context.Background(), dockerclient.ContainerListOptions{}); err == nil {
		t.Fatal("ContainerList with upstream 503 should still return an error")
	}

	// 403 permission error is passed through rather than masked as an outage.
	status.Store(http.StatusForbidden)
	resp, err := http.Get("http://" + strings.TrimPrefix(sockets[0], "tcp://") + "/_ping")
	if err != nil {
		t.Fatalf("GET /_ping with 403: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestWrapRemoteSocketsBoundsStalledDiscoveryButKeepsEventsOpen(t *testing.T) {
	origReqTimeout := socketProxyRequestTimeout
	origPingTimeout := socketProxyPingTimeout
	socketProxyRequestTimeout = 120 * time.Millisecond
	socketProxyPingTimeout = 120 * time.Millisecond
	t.Cleanup(func() {
		socketProxyRequestTimeout = origReqTimeout
		socketProxyPingTimeout = origPingTimeout
	})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("Api-Version", "1.51")
			_, _ = w.Write([]byte("OK"))
		case "/v1.51/events":
			w.Header().Set("Api-Version", "1.51")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			flusher.Flush()
			// Wait longer than socketProxyRequestTimeout before sending an event.
			select {
			case <-time.After(250 * time.Millisecond):
				_, _ = w.Write([]byte("{\"status\":\"start\"}\n"))
				flusher.Flush()
			case <-r.Context().Done():
			}
		default:
			// Stall until caller cancels.
			<-r.Context().Done()
		}
	}))
	defer upstream.Close()

	rawSocket := "tcp://" + strings.TrimPrefix(upstream.URL, "http://")
	sockets, _, _, stop, err := wrapRemoteSockets([]string{rawSocket}, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()

	baseURL := "http://" + strings.TrimPrefix(sockets[0], "tcp://")

	// Stalled /networks returns synthetic [] within the bounded timeout.
	start := time.Now()
	resp, err := http.Get(baseURL + "/v1.51/networks")
	if err != nil {
		t.Fatalf("GET stalled /networks: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if time.Since(start) > time.Second {
		t.Fatalf("stalled /networks blocked for %v", time.Since(start))
	}
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("stalled /networks = %d %q", resp.StatusCode, body)
	}

	// Stalled /containers/json returns 502 within the bounded timeout.
	start = time.Now()
	resp, err = http.Get(baseURL + "/v1.51/containers/json")
	if err != nil {
		t.Fatalf("GET stalled /containers/json: %v", err)
	}
	resp.Body.Close()
	if time.Since(start) > time.Second {
		t.Fatalf("stalled /containers/json blocked for %v", time.Since(start))
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("stalled /containers/json status = %d, want 502", resp.StatusCode)
	}

	// Streaming /events stays open past socketProxyRequestTimeout and delivers the event.
	resp, err = http.Get(baseURL + "/v1.51/events")
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"status":"start"`) {
		t.Fatalf("/events = %d %q, want streamed start event", resp.StatusCode, body)
	}
}

func TestWrapRemoteSocketsDoesNotFlapOnSwarmWorker503(t *testing.T) {
	var pings atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.56")
		switch r.URL.Path {
		case "/_ping":
			pings.Add(1)
			_, _ = w.Write([]byte("OK"))
		case "/v1.51/configs", "/v1.51/services":
			http.Error(w, `{"message":"This node is not a swarm manager."}`, http.StatusServiceUnavailable)
		case "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	core, logs := observer.New(zapcore.InfoLevel)
	rawSocket := "tcp://" + strings.TrimPrefix(upstream.URL, "http://")
	sockets, _, _, stop, err := wrapRemoteSockets([]string{rawSocket}, nil, zap.New(core))
	if err != nil {
		t.Fatalf("wrapRemoteSockets: %v", err)
	}
	defer stop()

	baseURL := "http://" + strings.TrimPrefix(sockets[0], "tcp://")

	// Initial startup ping caches upstream API version.
	resp, err := http.Get(baseURL + "/_ping")
	if err != nil {
		t.Fatalf("GET /_ping: %v", err)
	}
	resp.Body.Close()

	// Repeated Swarm worker 503s on /configs and /services pass through without
	// logging outage warnings or clearing the cached API version.
	for range 2 {
		for _, p := range []string{"/v1.51/configs", "/v1.51/services"} {
			resp, err := http.Get(baseURL + p)
			if err != nil {
				t.Fatalf("GET %s: %v", p, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "not a swarm manager") {
				t.Fatalf("GET %s = %d %q, want 503 swarm manager message", p, resp.StatusCode, body)
			}
		}
		resp, err := http.Get(baseURL + "/v1.51/containers/json")
		if err != nil {
			t.Fatalf("GET /v1.51/containers/json: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1.51/containers/json status = %d, want 200", resp.StatusCode)
		}
	}

	if got := logs.FilterMessage("remote docker socket unreachable; continuing with reachable hosts").Len(); got != 0 {
		t.Errorf("unreachable warning count = %d, want 0", got)
	}
	if got := logs.FilterMessage("remote docker socket recovered").Len(); got != 0 {
		t.Errorf("recovery info count = %d, want 0", got)
	}
	if got := pings.Load(); got != 1 {
		t.Errorf("upstream /_ping count = %d, want 1 (cached API version should not reset)", got)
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
