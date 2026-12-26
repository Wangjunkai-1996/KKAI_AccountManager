package login

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Use the same explicit IPv4 path as direct login, ignoring ambient proxies.
// The endpoint is fixed by the caller; it never comes from account input.
func directPublicIPv4(parent context.Context, endpoint string) (string, error) {
	return observePublicIPv4(parent, endpoint, "")
}

// ObservePublicIPv4 probes the exact login proxy, without fallback or ambient proxies.
func ObservePublicIPv4(ctx context.Context, proxy string) (string, error) {
	return observePublicIPv4(ctx, "https://api.ipify.org", proxy)
}
func observePublicIPv4(parent context.Context, endpoint, proxy string) (string, error) {
	if strings.EqualFold(strings.TrimSpace(proxy), "direct") {
		proxy = ""
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	transport := &http.Transport{Proxy: nil, DialContext: dialDirectIPv4}
	if proxy != "" {
		if err := ValidateHTTPProxy(proxy); err != nil {
			return "", err
		}
		u, err := url.Parse(proxy)
		if err != nil {
			return "", err
		}
		transport.Proxy = http.ProxyURL(u)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", errors.New("direct IP observer unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 65))
	if err != nil {
		return "", err
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(string(data)))
	if len(data) > 64 || err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return "", errors.New("direct public IPv4 not confirmed")
	}
	return ip.String(), nil
}
