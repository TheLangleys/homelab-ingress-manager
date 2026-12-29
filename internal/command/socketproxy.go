package command

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	dockerapi "github.com/docker/docker/api"
	dockerclient "github.com/docker/docker/client"
	"go.uber.org/zap"
)

const (
	socketProxyDialTimeout = 3 * time.Second
	socketProxyPingTimeout = 3 * time.Second
)

// setupSocketProxies puts a local loopback proxy in front of each remote Docker
// socket passed to caddy-docker-proxy, rewriting CADDY_DOCKER_SOCKETS (and
// CADDY_DOCKER_CERTS_PATH when TLS certs are configured) so an unreachable
// remote worker does not fail caddy-docker-proxy's startup ping or break
// ingress network discovery for reachable hosts.
func setupSocketProxies(settings Settings, log *zap.Logger) (func(), error) {
	if settings.Mode == "server" {
		return func() {}, nil
	}
	sockets, certs, fromDockerHost := configuredSockets(settings)
	if len(sockets) == 0 {
		return func() {}, nil
	}

	rewrittenSockets, rewrittenCerts, wrapped, closer, err := wrapRemoteSockets(sockets, certs, log)
	if err != nil {
		return nil, err
	}
	if !wrapped {
		return closer, nil
	}
	os.Setenv("CADDY_DOCKER_SOCKETS", strings.Join(rewrittenSockets, ","))
	if fromDockerHost {
		os.Unsetenv("DOCKER_CERT_PATH")
	}
	if len(certs) > 0 {
		joinedCerts := strings.Join(rewrittenCerts, ",")
		if joinedCerts == "" {
			// Non-empty string splitting to ["", ""] keeps caddy-docker-proxy
			// from falling back to a --docker-certs-path CLI flag.
			joinedCerts = ","
		}
		os.Setenv("CADDY_DOCKER_CERTS_PATH", joinedCerts)
	}
	return closer, nil
}

func wrapRemoteSockets(sockets, certs []string, log *zap.Logger) ([]string, []string, bool, func(), error) {
	rewrittenSockets := append([]string(nil), sockets...)
	rewrittenCerts := append([]string(nil), certs...)
	var closers []func()
	closeAll := func() {
		for _, fn := range closers {
			fn()
		}
	}
	wrapped := false

	for i, socket := range sockets {
		if socket == "" {
			continue
		}
		parsed, err := dockerclient.ParseHostURL(socket)
		if err != nil {
			closeAll()
			return nil, nil, false, nil, fmt.Errorf("docker socket %q: %w", socket, err)
		}
		certDir := ""
		if i < len(certs) {
			certDir = certs[i]
		}
		if !isRemoteScheme(parsed.Scheme) {
			continue
		}
		tr, err := buildProxyTransport(certDir)
		if err != nil {
			closeAll()
			return nil, nil, false, nil, fmt.Errorf("docker transport for %q: %w", socket, err)
		}

		scheme := "http"
		if parsed.Scheme == "https" || certDir != "" {
			scheme = "https"
		}
		target := &url.URL{
			Scheme: scheme,
			Host:   parsed.Host,
			Path:   parsed.Path,
		}

		addr, stop, err := startRemoteSocketProxy(socket, target, tr, log)
		if err != nil {
			closeAll()
			return nil, nil, false, nil, err
		}
		closers = append(closers, stop)
		rewrittenSockets[i] = "tcp://" + addr
		if i < len(rewrittenCerts) {
			rewrittenCerts[i] = ""
		}
		wrapped = true
	}

	return rewrittenSockets, rewrittenCerts, wrapped, closeAll, nil
}

func isRemoteScheme(scheme string) bool {
	return scheme == "tcp" || scheme == "http" || scheme == "https"
}

func buildProxyTransport(certDir string) (*http.Transport, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{
		Timeout:   socketProxyDialTimeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
	if certDir == "" {
		return tr, nil
	}
	caPEM, err := os.ReadFile(filepath.Join(certDir, "ca.pem"))
	if err != nil {
		return nil, fmt.Errorf("read ca.pem: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse ca.pem: no certificates found")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(certDir, "cert.pem"), filepath.Join(certDir, "key.pem"))
	if err != nil {
		return nil, fmt.Errorf("load client key pair: %w", err)
	}
	tr.TLSClientConfig = &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	return tr, nil
}

func startRemoteSocketProxy(name string, target *url.URL, tr *http.Transport, log *zap.Logger) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("listen socket proxy for %q: %w", name, err)
	}

	var (
		mu   sync.Mutex
		down bool
	)
	markDown := func(err error) {
		mu.Lock()
		alreadyDown := down
		down = true
		mu.Unlock()
		if !alreadyDown {
			log.Warn("remote docker socket unreachable; continuing with reachable hosts",
				zap.String("host", name), zap.Error(err))
		}
	}
	markUp := func() {
		mu.Lock()
		wasDown := down
		down = false
		mu.Unlock()
		if wasDown {
			log.Info("remote docker socket recovered", zap.String("host", name))
		}
	}

	basePath := strings.TrimSuffix(target.Path, "/")
	proxy := httputil.NewSingleHostReverseProxy(target)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = target.Host
	}
	proxy.Transport = tr
	proxy.FlushInterval = -1
	proxy.ModifyResponse = func(resp *http.Response) error {
		markUp()
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() != nil && !isPingPath(stripBasePath(r.URL.Path, basePath)) {
			return
		}
		markDown(err)
		relPath := stripBasePath(r.URL.Path, basePath)
		switch {
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && isPingPath(relPath):
			// Allow caddy-docker-proxy to start when a remote worker is down or
			// not yet running. Subsequent polls use the real daemon once it appears.
			w.Header().Set("Api-Version", dockerapi.DefaultVersion)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("OK"))
			}
		case r.Method == http.MethodGet && isNetworkListPath(relPath):
			// caddy-docker-proxy aborts ingress-network discovery for all hosts if
			// any host's NetworkList fails. Returning an empty list lets reachable
			// hosts populate the shared ingress networks.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]\n"))
		default:
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isPingPath(stripBasePath(r.URL.Path, basePath)) {
				ctx, cancel := context.WithTimeout(r.Context(), socketProxyPingTimeout)
				defer cancel()
				r = r.WithContext(ctx)
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	go func() { _ = srv.Serve(ln) }()

	return ln.Addr().String(), func() { _ = srv.Close() }, nil
}

func stripBasePath(p, basePath string) string {
	if basePath != "" {
		p = strings.TrimPrefix(p, basePath)
	}
	return path.Clean("/" + p)
}

func isPingPath(p string) bool {
	return matchDockerEndpoint(p, "_ping")
}

func isNetworkListPath(p string) bool {
	return matchDockerEndpoint(p, "networks")
}

func matchDockerEndpoint(p, endpoint string) bool {
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == endpoint {
		return true
	}
	parts := strings.Split(trimmed, "/")
	return len(parts) == 2 && strings.HasPrefix(parts[0], "v") && parts[1] == endpoint
}
