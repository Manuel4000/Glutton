package engine

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Proxy settings. "" follows the system (the HTTPS_PROXY/HTTP_PROXY/NO_PROXY
// environment variables), "direct" ignores them, and a URL sends everything
// through that proxy: http://, https:// or socks5:// (socks5h:// lets the
// proxy look up names, which keeps your DNS private too). Go's HTTP client
// speaks all of these itself, so no extra code is involved.

type proxySetting struct {
	direct bool
	u      *url.URL
}

// ParseProxy checks a proxy setting and says what's wrong with it, if anything.
func ParseProxy(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "direct") {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s // "host:port" means an HTTP proxy
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, errors.New("a proxy looks like http://host:port or socks5://host:port")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("Glutton can use http://, https:// and socks5:// proxies")
	}
	if u.Port() == "" {
		return nil, errors.New("the proxy needs a port, like :8080 or :1080")
	}
	return u, nil
}

func (sp *ipSpreader) setProxy(s string) {
	u, err := ParseProxy(s)
	switch {
	case err != nil, strings.TrimSpace(s) == "":
		sp.proxy.Store(nil) // follow the system
	case u == nil:
		sp.proxy.Store(&proxySetting{direct: true})
	default:
		sp.proxy.Store(&proxySetting{u: u})
	}
}

func isLocalHost(h string) bool {
	if strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(h), ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// proxyFor is the transport's Proxy function.
func (sp *ipSpreader) proxyFor(r *http.Request) (*url.URL, error) {
	p := sp.proxy.Load()
	switch {
	case p == nil:
		return http.ProxyFromEnvironment(r)
	case p.direct, isLocalHost(r.URL.Hostname()):
		return nil, nil
	}
	return p.u, nil
}

// proxied reports whether connections go through a proxy the user chose, in
// which case hunting for the server's addresses is pointless: the proxy
// picks the route.
func (sp *ipSpreader) proxied() bool {
	p := sp.proxy.Load()
	return p != nil && p.u != nil
}

// ytdlpProxyArgs passes the choice on to yt-dlp (which reads the system
// setting on its own).
func (sp *ipSpreader) ytdlpProxyArgs() []string {
	switch p := sp.proxy.Load(); {
	case p == nil:
		return nil
	case p.direct:
		return []string{"--proxy", ""}
	default:
		return []string{"--proxy", p.u.String()}
	}
}

// UseProxy applies a proxy for this run only, without saving it (the
// command line's --proxy).
func (m *Manager) UseProxy(s string) error {
	if _, err := ParseProxy(s); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		s = "direct"
	}
	m.spread.setProxy(s)
	return nil
}

// HTTPClient is the client every request should use (it knows the proxy).
func (m *Manager) HTTPClient() *http.Client { return m.client }
