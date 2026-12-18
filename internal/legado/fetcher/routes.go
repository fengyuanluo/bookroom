package fetcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/ssrfnet"
)

// Probe sends a HEAD request through the SSRF guard and immediately closes the
// response body. When HEAD is rejected (405/501/403) or fails, it retries once
// with GET Range: bytes=0-0. It returns the final HTTP status and URL.
func (f *HTTPFetcher) Probe(ctx context.Context, req domain.FetchRequest) (int, string, error) {
	if !req.SkipRateLimit && f.rateLimiter != nil {
		if err := f.rateLimiter.wait(ctx, req.SourceKey, req.ConcurrentRate); err != nil {
			return 0, "", err
		}
	}
	route, err := f.routeFor(req)
	if err != nil {
		return 0, "", err
	}
	do := func(method string, extraHeaders map[string]string) (int, string, error) {
		attempt := req
		attempt.Method = method
		if len(extraHeaders) > 0 {
			headers := make(map[string]string, len(req.Headers)+len(extraHeaders))
			for k, v := range req.Headers {
				headers[k] = v
			}
			for k, v := range extraHeaders {
				headers[k] = v
			}
			attempt.Headers = headers
		}
		timeout := attempt.Timeout
		if timeout <= 0 {
			timeout = f.timeout
		}
		callCtx := ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		httpReq, err := f.buildHTTPRequest(callCtx, route.guard, attempt)
		if err != nil {
			return 0, "", err
		}
		resp, err := route.client.Do(httpReq)
		if err != nil {
			if errors.Is(err, ssrfnet.ErrBlocked) || errors.Is(err, ssrfnet.ErrCredentialedDowngrade) {
				return 0, "", fmt.Errorf("%w: %v", domain.ErrFetchBlocked, err)
			}
			return 0, "", err
		}
		status := resp.StatusCode
		finalURL := req.URL
		if resp.Request != nil && resp.Request.URL != nil {
			finalURL = resp.Request.URL.String()
		}
		_ = resp.Body.Close()
		return status, finalURL, nil
	}
	status, finalURL, headErr := do(http.MethodHead, nil)
	if headErr == nil && status != http.StatusMethodNotAllowed && status != http.StatusNotImplemented && status != http.StatusForbidden {
		return status, finalURL, nil
	}
	getStatus, getURL, getErr := do(http.MethodGet, map[string]string{"Range": "bytes=0-0"})
	if getErr != nil {
		if headErr != nil {
			return 0, "", getErr
		}
		return 0, "", getErr
	}
	return getStatus, getURL, nil
}

// CloseIdleConnections closes idle connections on all cached transports.
func (f *HTTPFetcher) CloseIdleConnections() {
	f.mu.Lock()
	transports := make([]*http.Transport, 0, len(f.routeLookup))
	for _, elem := range f.routeLookup {
		transports = append(transports, elem.Value.(*routeEntry).transport)
	}
	f.mu.Unlock()
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
}

func (f *HTTPFetcher) routeFor(req domain.FetchRequest) (*routeEntry, error) {
	var key routeKey
	key.boundOrigin = req.TrustedOrigin
	key.disableRedirects = req.DisableRedirects || f.maxRedirects <= 0

	headerTimeout := f.timeout
	if req.Timeout > headerTimeout {
		headerTimeout = req.Timeout
	}
	if headerTimeout <= 0 {
		headerTimeout = 30 * time.Second
	}
	key.minHeaderTimeout = bucketRouteTimeout(headerTimeout)

	proxyRaw := f.defaultProxyURL
	usingSourceProxy := false
	if strings.TrimSpace(req.Proxy) != "" {
		if f.allowSourceProxy {
			proxyRaw = strings.TrimSpace(req.Proxy)
			usingSourceProxy = true
		} else {
			slog.Debug("ignoring untrusted book-source proxy (LEGADO_ALLOW_SOURCE_PROXY=false)")
		}
	}

	var parsedProxy *url.URL
	if proxyRaw != "" {
		if strings.TrimSpace(req.DNSIP) != "" && f.allowSourceDNSIP {
			return nil, errors.New("proxy and dnsIp cannot be combined")
		}
		u, err := parseProxy(proxyRaw)
		if err != nil {
			return nil, err
		}
		parsedProxy = u
		key.proxy = u.String()
	}

	var pinIP net.IP
	if rawDNS := strings.TrimSpace(req.DNSIP); rawDNS != "" {
		if !f.allowSourceDNSIP {
			slog.Debug("ignoring untrusted book-source dnsIp (LEGADO_ALLOW_SOURCE_DNS_IP=false)")
		} else {
			pinIP = net.ParseIP(rawDNS)
			if pinIP == nil {
				return nil, fmt.Errorf("invalid dnsIp: %q", rawDNS)
			}
			parsedTarget, err := url.Parse(req.URL)
			if err != nil {
				return nil, err
			}
			key.pinHost = strings.ToLower(parsedTarget.Hostname())
			key.pinIP = pinIP.String()
		}
	}

	f.mu.Lock()
	if elem, ok := f.routeLookup[key]; ok {
		f.routeOrder.MoveToFront(elem)
		entry := elem.Value.(*routeEntry)
		f.mu.Unlock()
		return entry, nil
	}
	f.mu.Unlock()

	maxRedir := max(0, f.maxRedirects)
	guard := ssrfnet.NewGuard(ssrfnet.Options{
		BoundOrigin:           key.boundOrigin,
		AllowPrivate:          f.allowPrivate,
		AllowLoopback:         f.allowLoopback,
		TrustedHosts:          f.trustedHosts,
		MaxRedirects:          maxRedir,
		DisableRedirects:      key.disableRedirects,
		DialTimeout:           min(headerTimeout, 15*time.Second),
		ResponseHeaderTimeout: headerTimeout,
		ProxyURL:              key.proxy,
	})
	if parsedProxy != nil && usingSourceProxy {
		if err := guard.ValidateParsedURL(&url.URL{Scheme: "http", Host: parsedProxy.Host}); err != nil {
			return nil, fmt.Errorf("%w: proxy target blocked: %v", domain.ErrFetchBlocked, err)
		}
	}
	tr, err := guard.NewTransport()
	if err != nil {
		return nil, err
	}
	if pinIP != nil && key.pinHost != "" {
		if err := guard.ValidateParsedURL(&url.URL{Scheme: "http", Host: pinIP.String()}); err != nil {
			tr.CloseIdleConnections()
			return nil, fmt.Errorf("%w: dnsIp blocked: %v", domain.ErrFetchBlocked, err)
		}
		origDial := tr.DialContext
		pinHost := key.pinHost
		pinAddr := pinIP.String()
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr == nil && strings.EqualFold(host, pinHost) {
				addr = net.JoinHostPort(pinAddr, port)
			}
			return origDial(ctx, network, addr)
		}
	}
	client := &http.Client{
		Transport:     guard.WrapRoundTripper(tr),
		Timeout:       0,
		CheckRedirect: guard.CheckRedirect,
	}
	entry := &routeEntry{key: key, client: client, transport: tr, guard: guard}

	f.mu.Lock()
	if elem, ok := f.routeLookup[key]; ok {
		f.routeOrder.MoveToFront(elem)
		existing := elem.Value.(*routeEntry)
		f.mu.Unlock()
		tr.CloseIdleConnections()
		return existing, nil
	}
	f.routeLookup[key] = f.routeOrder.PushFront(entry)
	for f.routeOrder.Len() > maxRouteClients {
		oldest := f.routeOrder.Back()
		if oldest == nil {
			break
		}
		f.routeOrder.Remove(oldest)
		evicted := oldest.Value.(*routeEntry)
		delete(f.routeLookup, evicted.key)
		evicted.transport.CloseIdleConnections()
	}
	f.mu.Unlock()
	return entry, nil
}
