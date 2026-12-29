package command

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	dockerapi "github.com/docker/docker/api"
	"go.uber.org/zap"
)

var (
	socketProxyDialTimeout    = 3 * time.Second
	socketProxyPingTimeout    = 3 * time.Second
	socketProxyRequestTimeout = 10 * time.Second
)

type clientCtxKey struct{}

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
		parsed, err := validateSocketURL(socket)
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

func isGatewayOutageStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func hasOutageFallback(method, relPath string) bool {
	switch {
	case (method == http.MethodGet || method == http.MethodHead) && isPingPath(relPath):
		return true
	case method == http.MethodGet && isNetworkListPath(relPath):
		return true
	case method == http.MethodGet && isContainerInspectPath(relPath):
		return true
	default:
		return false
	}
}

func startRemoteSocketProxy(name string, target *url.URL, tr *http.Transport, log *zap.Logger) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("listen socket proxy for %q: %w", name, err)
	}

	var (
		mu                 sync.Mutex
		down               bool
		upstreamAPIVersion string
	)
	markDown := func(err error) {
		mu.Lock()
		alreadyDown := down
		down = true
		upstreamAPIVersion = ""
		mu.Unlock()
		if !alreadyDown {
			log.Warn("remote docker socket unreachable; continuing with reachable hosts",
				zap.String("host", name), zap.Error(err))
		}
	}
	markUp := func(apiVersion string) {
		mu.Lock()
		wasDown := down
		down = false
		if apiVersion != "" {
			upstreamAPIVersion = apiVersion
		}
		mu.Unlock()
		if wasDown {
			log.Info("remote docker socket recovered", zap.String("host", name))
		}
	}
	cachedAPIVersion := func() string {
		mu.Lock()
		defer mu.Unlock()
		return upstreamAPIVersion
	}

	basePath := strings.TrimSuffix(target.Path, "/")
	probeClient := &http.Client{Transport: tr}
	probeAPIVersion := func(ctx context.Context) (string, error) {
		pingCtx, cancel := context.WithTimeout(ctx, socketProxyPingTimeout)
		defer cancel()
		pingURL := *target
		pingURL.Path = basePath + "/_ping"
		req, err := http.NewRequestWithContext(pingCtx, http.MethodGet, pingURL.String(), nil)
		if err != nil {
			return "", err
		}
		resp, err := probeClient.Do(req)
		if err != nil {
			return "", err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if isGatewayOutageStatus(resp.StatusCode) {
			return "", fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
		}
		ver := strings.TrimSpace(resp.Header.Get("Api-Version"))
		markUp(ver)
		return ver, nil
	}

	handleOutage := func(w http.ResponseWriter, r *http.Request, relPath string, err error) {
		markDown(err)
		switch {
		case (r.Method == http.MethodGet || r.Method == http.MethodHead) && isPingPath(relPath):
			// Allow caddy-docker-proxy to start when a remote worker is down or
			// not yet running. Subsequent polls negotiate the real API version
			// once the worker appears.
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
		case r.Method == http.MethodGet && isContainerInspectPath(relPath):
			// Under default network discovery (CADDY_INGRESS_NETWORKS unset),
			// caddy-docker-proxy inspects its own container on every host and
			// discards all networks if one fails. Return empty networks so
			// reachable hosts still supply the ingress networks.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"NetworkSettings\":{\"Networks\":{}}}\n"))
		default:
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = target.Host
	}
	proxy.Transport = tr
	proxy.FlushInterval = -1
	proxy.ModifyResponse = func(resp *http.Response) error {
		relPath := ""
		if resp.Request != nil {
			relPath = stripBasePath(resp.Request.URL.Path, basePath)
		}
		// Only treat 502/503/504 as a proxy outage on endpoints with an outage
		// fallback (ping, network list, container inspect). Swarm workers
		// normally return 503 ("This node is not a swarm manager") for /configs
		// and /services; pass those through without flapping reachability state.
		if isGatewayOutageStatus(resp.StatusCode) && resp.Request != nil && hasOutageFallback(resp.Request.Method, relPath) {
			_ = resp.Body.Close()
			return fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
		}
		if !isGatewayOutageStatus(resp.StatusCode) {
			markUp(strings.TrimSpace(resp.Header.Get("Api-Version")))
		}
		if resp.StatusCode == http.StatusNotFound &&
			resp.Request != nil &&
			resp.Request.Method == http.MethodGet &&
			isContainerInspectPath(relPath) {
			// Under default network discovery (CADDY_INGRESS_NETWORKS unset),
			// caddy-docker-proxy inspects its own container ID on every host.
			// A reachable remote worker legitimately returns 404 because Caddy
			// does not run there; return empty networks so discovery succeeds.
			_ = resp.Body.Close()
			body := "{\"NetworkSettings\":{\"Networks\":{}}}\n"
			resp.StatusCode = http.StatusOK
			resp.Status = "200 OK"
			resp.Header.Set("Content-Type", "application/json")
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			resp.ContentLength = int64(len(body))
			resp.Body = io.NopCloser(strings.NewReader(body))
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if clientCtx, ok := r.Context().Value(clientCtxKey{}).(context.Context); ok && clientCtx.Err() != nil {
			return
		}
		handleOutage(w, r, stripBasePath(r.URL.Path, basePath), err)
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clientCtx := r.Context()
			relPath := stripBasePath(r.URL.Path, basePath)

			// If this request carries a Docker API version prefix and we have not
			// yet negotiated the upstream daemon's version (e.g. after a synthetic
			// startup ping or an outage), probe /_ping and cap the version so an
			// older recovered daemon accepts the client's requests.
			if reqVer, rest, ok := splitVersionedPath(relPath); ok && !isPingPath(relPath) {
				upstreamVer := cachedAPIVersion()
				if upstreamVer == "" {
					var err error
					upstreamVer, err = probeAPIVersion(clientCtx)
					if err != nil {
						if clientCtx.Err() != nil {
							return
						}
						handleOutage(w, r, relPath, err)
						return
					}
				}
				if upstreamVer != "" && compareAPIVersion(reqVer, upstreamVer) > 0 {
					r = r.Clone(clientCtx)
					r.URL.Path = "/v" + upstreamVer + "/" + rest
				}
			}

			reqCtx := context.WithValue(clientCtx, clientCtxKey{}, clientCtx)
			var cancel context.CancelFunc
			switch {
			case isEventsPath(relPath):
				// Keep streaming /events connections open.
			case isPingPath(relPath):
				reqCtx, cancel = context.WithTimeout(reqCtx, socketProxyPingTimeout)
			default:
				reqCtx, cancel = context.WithTimeout(reqCtx, socketProxyRequestTimeout)
			}
			if cancel != nil {
				defer cancel()
			}
			proxy.ServeHTTP(w, r.WithContext(reqCtx))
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

func isEventsPath(p string) bool {
	return matchDockerEndpoint(p, "events")
}

func isContainerInspectPath(p string) bool {
	trimmed := strings.TrimPrefix(p, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) == 4 && isVersionSegment(parts[0]) {
		parts = parts[1:]
	}
	return len(parts) == 3 && parts[0] == "containers" && parts[1] != "" && parts[2] == "json"
}

func matchDockerEndpoint(p, endpoint string) bool {
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == endpoint {
		return true
	}
	parts := strings.Split(trimmed, "/")
	return len(parts) == 2 && isVersionSegment(parts[0]) && parts[1] == endpoint
}

func isVersionSegment(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	_, _, ok := parseAPIVersion(s[1:])
	return ok
}

func splitVersionedPath(p string) (ver, rest string, ok bool) {
	trimmed := strings.TrimPrefix(p, "/")
	seg, rem, found := strings.Cut(trimmed, "/")
	if !found || !isVersionSegment(seg) {
		return "", "", false
	}
	return seg[1:], rem, true
}

func parseAPIVersion(v string) (major, minor int, ok bool) {
	majStr, minStr, found := strings.Cut(v, ".")
	if !found {
		return 0, 0, false
	}
	maj, err := strconv.Atoi(majStr)
	if err != nil || maj < 0 {
		return 0, 0, false
	}
	min, err := strconv.Atoi(minStr)
	if err != nil || min < 0 {
		return 0, 0, false
	}
	return maj, min, true
}

func compareAPIVersion(a, b string) int {
	aMaj, aMin, aOK := parseAPIVersion(a)
	bMaj, bMin, bOK := parseAPIVersion(b)
	if !aOK || !bOK {
		return 0
	}
	if aMaj != bMaj {
		if aMaj > bMaj {
			return 1
		}
		return -1
	}
	if aMin != bMin {
		if aMin > bMin {
			return 1
		}
		return -1
	}
	return 0
}
