//go:build e2e

// Package e2e runs the built image against the local Docker engine and a fake
// OPNsense API. It needs Docker and an image tag in HLIM_IMAGE:
//
//	docker build -t homelab-ingress-manager:dev .
//	HLIM_IMAGE=homelab-ingress-manager:dev go test -tags e2e ./e2e/
package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boblangley/homelab-ingress-manager/internal/opnsense/opnsensetest"
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestEndToEnd(t *testing.T) {
	image := os.Getenv("HLIM_IMAGE")
	if image == "" {
		t.Skip("HLIM_IMAGE not set")
	}
	fake := opnsensetest.New(t)
	var rotated atomic.Bool
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/secret/data/caddy" {
			http.NotFound(w, r)
			return
		}
		token := "initial"
		if rotated.Load() {
			token = "rotated"
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"data":{"token":%q},"metadata":{}}}`, token)
	}))
	t.Cleanup(vault.Close)

	// Host networking lets the container reach the fake API on 127.0.0.1.
	manager := docker(t, "run", "-d", "--network", "host",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "OPNSENSE_URL="+fake.URL,
		"-e", "OPNSENSE_API_KEY="+opnsensetest.APIKey,
		"-e", "OPNSENSE_API_SECRET="+opnsensetest.APISecret,
		"-e", "INGRESS_HOST_IP=192.168.1.10",
		"-e", "INGRESS_INSTANCE=e2e",
		"-e", "VAULT_ADDR="+vault.URL,
		"-e", "E2E_CADDY_TOKEN=vault:secret/data/caddy#token",
		"-e", "INGRESS_VAULT_REFRESH_INTERVAL=1s",
		image)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", manager).CombinedOutput()
			t.Logf("manager logs:\n%s", logs)
		}
		exec.Command("docker", "rm", "-f", manager).Run()
	})

	app := docker(t, "run", "-d",
		"-l", "caddy=whoami.home.arpa",
		"-l", "caddy.respond={env.E2E_CADDY_TOKEN}",
		"-l", "gateway.portforward.0.protocol=tcp",
		"-l", "gateway.portforward.0.src_port=2222",
		"-l", "gateway.portforward.0.dst_port=22",
		"-l", "gateway.portforward.0.description=e2e ssh",
		"alpine:3.22", "sleep", "300")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", app).Run() })

	waitFor(t, "host override", 30*time.Second, func() bool {
		h := fake.HostOverrides()
		return len(h) == 1 && h[0].Hostname == "whoami" && h[0].Domain == "home.arpa" && h[0].Server == "192.168.1.10"
	})
	waitFor(t, "port forward", 30*time.Second, func() bool {
		r := fake.NATRules()
		return len(r) == 1 && r[0].DestinationPort == "2222" && r[0].Target == "192.168.1.10" && r[0].LocalPort == "22" &&
			r[0].Description == "[homelab-ingress-manager:e2e] "+strings.TrimPrefix(docker(t, "inspect", "-f", "{{.Name}}", app), "/")+" - e2e ssh"
	})

	// caddy-docker-proxy picked up the same labels.
	waitFor(t, "caddy config", 30*time.Second, func() bool {
		resp, err := http.Get("http://localhost:2019/config/")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(body), "whoami.home.arpa")
	})

	// Rotate only after a config is loaded so the refresh must reload it
	// through the default admin address.
	rotated.Store(true)
	waitFor(t, "Caddy reload after Vault rotation", 15*time.Second, func() bool {
		return strings.Contains(docker(t, "logs", manager), "Caddy reloaded with updated secrets")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "rm", "-f", app).CombinedOutput(); err != nil {
		t.Fatalf("remove app: %v %s", err, out)
	}
	waitFor(t, "records removed", 30*time.Second, func() bool {
		return len(fake.HostOverrides()) == 0 && len(fake.NATRules()) == 0
	})
}

func TestEndToEndWithUnresolvableRemoteSocket(t *testing.T) {
	image := os.Getenv("HLIM_IMAGE")
	if image == "" {
		t.Skip("HLIM_IMAGE not set")
	}
	fake := opnsensetest.New(t)
	fake.SeedHostOverride(opnsensetest.HostOverride{
		Enabled:     "1",
		Hostname:    "existing",
		Domain:      "home.arpa",
		RR:          "A",
		Server:      "192.168.1.10",
		Description: "[homelab-ingress-manager:e2e-missing] old",
	})

	app := docker(t, "run", "-d",
		"-l", "caddy=http://local.home.arpa:8088",
		"-l", "caddy.reverse_proxy={{upstreams 8080}}",
		image, "respond", "--listen", ":8080", "--body", "hello-reachable-backend")
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", app).CombinedOutput()
			t.Logf("app logs:\n%s", logs)
		}
		exec.Command("docker", "rm", "-f", app).Run()
	})

	manager := docker(t, "run", "-d", "--network", "host",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "CADDY_DOCKER_SOCKETS=unix:///var/run/docker.sock,tcp://missing-worker.invalid:2375",
		"-e", "CADDY_INGRESS_NETWORKS=bridge",
		"-e", "OPNSENSE_URL="+fake.URL,
		"-e", "OPNSENSE_API_KEY="+opnsensetest.APIKey,
		"-e", "OPNSENSE_API_SECRET="+opnsensetest.APISecret,
		"-e", "INGRESS_HOST_IP=192.168.1.10",
		"-e", "INGRESS_INSTANCE=e2e-missing",
		"-e", "INGRESS_RESYNC_INTERVAL=1s",
		"-e", "CADDY_ADMIN=127.0.0.1:2019",
		image)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", manager).CombinedOutput()
			t.Logf("manager logs:\n%s", logs)
		}
		exec.Command("docker", "rm", "-f", manager).Run()
	})

	// Caddy starts cleanly, populates ingress networks from the reachable local
	// host, and proxies real HTTP traffic to the reachable backend container.
	client := &http.Client{Timeout: 2 * time.Second}
	waitFor(t, "HTTP response through Caddy for local backend", 30*time.Second, func() bool {
		req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8088/", nil)
		if err != nil {
			return false
		}
		req.Host = "local.home.arpa"
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == http.StatusOK && string(body) == "hello-reachable-backend"
	})

	if state := docker(t, "inspect", "-f", "{{.State.Running}}", manager); state != "true" {
		t.Fatalf("manager container running = %q, want true", state)
	}

	// Give the reconciler time for at least two passes and verify existing
	// owned records are never pruned while a remote host is unreachable.
	time.Sleep(2 * time.Second)
	overrides := fake.HostOverrides()
	if len(overrides) != 1 || overrides[0].Hostname != "existing" || overrides[0].Domain != "home.arpa" {
		t.Fatalf("unexpected host overrides while remote host unreachable: %+v", overrides)
	}
}
