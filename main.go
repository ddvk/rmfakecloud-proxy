//go:generate go run generate/versioninfo.go

// secure is a super simple TLS termination proxy
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	CertFile       string `yaml:"cert"`
	KeyFile        string `yaml:"key"`
	Upstream       string `yaml:"upstream"`
	Addr           string `yaml:"addr"`
	ClientCertFile string `yaml:"client_cert"`
	ClientKeyFile  string `yaml:"client_key"`
}

var (
	version    bool
	configFile string
)

const (
	upstreamDialTimeout = 2 * time.Second
	upstreamWaitTimeout = 10 * time.Second
	upstreamRetryDelay  = 250 * time.Millisecond
	upstreamDNSAddress  = "8.8.8.8:443"
)

type dnsOverHTTPSResponse struct {
	Status  int `json:"Status"`
	Answers []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

var upstreamDNSClient = &http.Client{
	Timeout: upstreamDialTimeout,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialer := &net.Dialer{Timeout: upstreamDialTimeout}
			return dialer.DialContext(ctx, network, upstreamDNSAddress)
		},
	},
}

func resolveUpstream(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}

	var ips []net.IP
	for _, recordType := range []string{"A", "AAAA"} {
		queryURL := "https://dns.google/resolve?name=" + url.QueryEscape(host) + "&type=" + recordType
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, queryURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/dns-json")

		resp, err := upstreamDNSClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("query Google DNS for %q (%s): %w", host, recordType, err)
		}
		var result dnsOverHTTPSResponse
		decodeErr := json.NewDecoder(resp.Body).Decode(&result)
		closeErr := resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode Google DNS response for %q: %w", host, decodeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close Google DNS response for %q: %w", host, closeErr)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("Google DNS returned HTTP %s for %q", resp.Status, host)
		}
		if result.Status != 0 && result.Status != 3 { // NOERROR or NXDOMAIN
			return nil, fmt.Errorf("Google DNS returned status %d for %q", result.Status, host)
		}
		for _, answer := range result.Answers {
			if answer.Type != 1 && answer.Type != 28 {
				continue
			}
			if ip := net.ParseIP(answer.Data); ip != nil {
				ips = append(ips, ip)
			}
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("Google DNS returned no A or AAAA addresses for %q", host)
	}
	return ips, nil
}

func dialResolvedUpstream(ctx context.Context, network, address, independentDNSHost string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream address %q: %w", address, err)
	}
	if strings.EqualFold(host, "localhost") ||
		net.ParseIP(host) != nil ||
		!strings.EqualFold(strings.TrimSuffix(host, "."), independentDNSHost) {
		dialer := &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: 30 * time.Second}
		return dialer.DialContext(ctx, network, address)
	}

	ips, err := resolveUpstream(ctx, host)
	if err != nil {
		return nil, err
	}

	dialer := &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range ips {
		resolvedAddress := net.JoinHostPort(ip.String(), port)
		conn, err := dialer.DialContext(ctx, network, resolvedAddress)
		if err == nil {
			log.Printf("resolved upstream %s via %s to %s", host, upstreamDNSAddress, ip.String())
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("resolver returned no addresses")
	}
	return nil, fmt.Errorf("connect to resolved upstream %q: %w", host, lastErr)
}

// dialUpstream waits briefly for the upstream to become reachable after a
// connection failure. The successful probe connection is used by the request.
func dialUpstream(ctx context.Context, network, address, independentDNSHost string) (net.Conn, error) {
	waitCtx, cancel := context.WithTimeout(ctx, upstreamWaitTimeout)
	defer cancel()

	conn, err := dialResolvedUpstream(waitCtx, network, address, independentDNSHost)
	if err == nil {
		return conn, nil
	}

	log.Printf("upstream connection to %s failed (%v); waiting up to %s for network", address, err, upstreamWaitTimeout)
	lastErr := err
	for {
		timer := time.NewTimer(upstreamRetryDelay)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return nil, fmt.Errorf("upstream %s remained unreachable for up to %s: %w", address, upstreamWaitTimeout, lastErr)
		case <-timer.C:
		}

		conn, err = dialResolvedUpstream(waitCtx, network, address, independentDNSHost)
		if err == nil {
			log.Printf("upstream connection to %s became available", address)
			return conn, nil
		}
		lastErr = err
	}
}

func getConfig() (config *Config, err error) {
	cfg := Config{}
	flag.StringVar(&configFile, "c", "", "config file")
	flag.StringVar(&cfg.Addr, "addr", ":443", "listen address")
	flag.StringVar(&cfg.CertFile, "cert", "", "path to cert file")
	flag.StringVar(&cfg.KeyFile, "key", "", "path to key file")
	flag.StringVar(&cfg.ClientCertFile, "client-cert", "", "path to client cert file for mTLS (optional)")
	flag.StringVar(&cfg.ClientKeyFile, "client-key", "", "path to client key file for mTLS (optional)")
	flag.BoolVar(&version, "version", false, "print version string and exit")

	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"usage: %s -c [config.yml] [-addr host:port] -cert certfile -key keyfile [-client-cert file] [-client-key file] [-version] upstream\n",
			filepath.Base(os.Args[0]))
		flag.PrintDefaults()
		fmt.Fprintln(flag.CommandLine.Output(), "  upstream string\n    \tupstream url")
	}
	flag.Parse()

	if version {
		fmt.Fprintln(flag.CommandLine.Output(), Version)
		os.Exit(0)
	}

	if configFile != "" {
		var data []byte
		data, err = os.ReadFile(configFile)

		if err != nil {
			return
		}
		err = yaml.Unmarshal(data, &cfg)
		if err != nil {
			return nil, fmt.Errorf("cant parse config, %v", err)
		}
		if _, err := strconv.Atoi(cfg.Addr); err == nil {
			cfg.Addr = ":" + cfg.Addr

		}
		return &cfg, nil
	}

	if flag.NArg() == 1 {
		cfg.Upstream = flag.Arg(0)
	} else {
		flag.Usage()
		os.Exit(2)
	}

	return &cfg, nil
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

func joinURLPath(a, b *url.URL) (path, rawpath string) {
	if a.RawPath == "" && b.RawPath == "" {
		return singleJoiningSlash(a.Path, b.Path), ""
	}
	// Same as singleJoiningSlash, but uses EscapedPath to determine
	// whether a slash should be added
	apath := a.EscapedPath()
	bpath := b.EscapedPath()

	aslash := strings.HasSuffix(apath, "/")
	bslash := strings.HasPrefix(bpath, "/")

	switch {
	case aslash && bslash:
		return a.Path + b.Path[1:], apath + bpath[1:]
	case !aslash && !bslash:
		return a.Path + "/" + b.Path, apath + "/" + bpath
	}
	return a.Path + b.Path, apath + bpath
}

func _main() error {
	cfg, err := getConfig()
	if err != nil {
		return err
	}

	upstream, err := url.Parse(cfg.Upstream)
	if err != nil {
		return fmt.Errorf("invalid upstream address: %v", err)
	}

	upstreamQuery := upstream.RawQuery
	independentDNSHost := upstream.Hostname()
	director := func(req *http.Request) {
		req.URL.Scheme = upstream.Scheme
		req.Host = upstream.Host
		req.URL.Host = upstream.Host
		req.URL.Path, req.URL.RawPath = joinURLPath(upstream, req.URL)
		if upstreamQuery == "" || req.URL.RawQuery == "" {
			req.URL.RawQuery = upstreamQuery + req.URL.RawQuery
		} else {
			req.URL.RawQuery = upstreamQuery + "&" + req.URL.RawQuery
		}
		if _, ok := req.Header["User-Agent"]; !ok {
			// explicitly disable User-Agent so it's not set to default value
			req.Header.Set("User-Agent", "")
		}
	}

	var transport *http.Transport
	if cfg.ClientCertFile != "" && cfg.ClientKeyFile != "" {
		clientCert, err := tls.LoadX509KeyPair(cfg.ClientCertFile, cfg.ClientKeyFile)
		if err != nil {
			return fmt.Errorf("failed to load client certificate: %v", err)
		}

		tlsConfig := &tls.Config{
			Certificates: []tls.Certificate{clientCert},
		}

		transport = &http.Transport{
			TLSClientConfig: tlsConfig,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return dialUpstream(ctx, network, address, independentDNSHost)
			},
		}
		log.Printf("mTLS enabled with client-cert=%s client-key=%s", cfg.ClientCertFile, cfg.ClientKeyFile)
	} else {
		transport = http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			return dialUpstream(ctx, network, address, independentDNSHost)
		}
	}

	srv := http.Server{
		Handler: &httputil.ReverseProxy{
			Director:  director,
			Transport: transport,
		},
		Addr: cfg.Addr,
	}

	done := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		fmt.Println(<-sig)

		if err := srv.Shutdown(context.Background()); err != nil {
			fmt.Printf("Shutdown: %v", err)
		}
		close(done)
	}()

	log.Printf("cert-file=%s key-file=%s listen-addr=%s upstream-url=%s", cfg.CertFile, cfg.KeyFile, srv.Addr, upstream.String())
	if cfg.ClientCertFile != "" && cfg.ClientKeyFile != "" {
		log.Printf("client-cert=%s client-key=%s", cfg.ClientCertFile, cfg.ClientKeyFile)
	}

	if err := srv.ListenAndServeTLS(cfg.CertFile, cfg.KeyFile); err != http.ErrServerClosed {
		return fmt.Errorf("ListenAndServeTLS: %v", err)
	}

	<-done
	return nil
}

func main() {
	err := _main()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
