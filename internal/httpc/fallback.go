package httpc

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"git.nadeko.net/Fijxu/ytproxy-go/internal/metrics"
)

const fallbackFor = 10 * time.Minute

type fallbackTransport struct {
	direct   http.RoundTripper
	fallback http.RoundTripper

	mu    sync.Mutex
	links map[string]time.Time
}

func newFallbackTransport(proxy *url.URL) *fallbackTransport {
	direct := H2client.Transport.(*http.Transport).Clone()
	direct.Proxy = nil
	direct.Dial = nil
	direct.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", addr)
	}
	fallback := H2client.Transport.(*http.Transport).Clone()
	fallback.Proxy = http.ProxyURL(proxy)
	return &fallbackTransport{direct: direct, fallback: fallback, links: map[string]time.Time{}}
}

func linkKey(u *url.URL) string {
	q := u.Query()
	return q.Get("ei") + " " + q.Get("id") + " " + q.Get("itag")
}

func (t *fallbackTransport) needsFallback(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.links[key]
	return ok && time.Since(at) < fallbackFor
}

func (t *fallbackTransport) remember(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.links) > 5000 {
		for k, at := range t.links {
			if time.Since(at) >= fallbackFor {
				delete(t.links, k)
			}
		}
	}
	t.links[key] = time.Now()
}

func (t *fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/videoplayback" {
		return t.fallback.RoundTrip(req)
	}
	key := linkKey(req.URL)
	if !t.needsFallback(key) {
		resp, err := t.direct.RoundTrip(req)
		if err == nil && resp.StatusCode != http.StatusForbidden {
			metrics.Metrics.VideoplaybackRoute.WithLabelValues("direct").Inc()
			return resp, nil
		}
		if err == nil {
			_ = resp.Body.Close()
		} else if req.Context().Err() != nil {
			return nil, err
		}
	}
	resp, err := t.fallback.RoundTrip(req.Clone(req.Context()))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusForbidden {
		metrics.Metrics.VideoplaybackRoute.WithLabelValues("refused").Inc()
		return resp, nil
	}
	t.remember(key)
	metrics.Metrics.VideoplaybackRoute.WithLabelValues("fallback").Inc()
	return resp, nil
}
