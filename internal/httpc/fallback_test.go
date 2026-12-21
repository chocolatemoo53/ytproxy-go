package httpc

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type fakeRoute struct {
	status int
	calls  int
}

func (f *fakeRoute) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls++
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}

func TestFallbackTransport(t *testing.T) {
	const video = "https://rr1.googlevideo.com/videoplayback?ei=a&id=b&itag=140"
	cases := []struct {
		name                    string
		url                     string
		direct, fallback, want  int
		directCalls, otherCalls int
	}{
		{"direct works", video, 200, 200, 200, 2, 0},
		{"refused links stay on the fallback", video, 403, 200, 200, 1, 2},
		{"refused by both tries direct again", video, 403, 403, 403, 2, 2},
		{"images use the fallback", "https://i.ytimg.com/vi/x/default.jpg", 200, 200, 200, 0, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			direct, fallback := &fakeRoute{status: c.direct}, &fakeRoute{status: c.fallback}
			transport := &fallbackTransport{direct: direct, fallback: fallback, links: map[string]time.Time{}}
			for i := 0; i < 2; i++ {
				req, _ := http.NewRequest(http.MethodGet, c.url, nil)
				resp, err := transport.RoundTrip(req)
				if err != nil || resp.StatusCode != c.want {
					t.Fatalf("got %v %v, want %d", resp, err, c.want)
				}
			}
			if direct.calls != c.directCalls || fallback.calls != c.otherCalls {
				t.Errorf("direct %d, fallback %d; want %d, %d", direct.calls, fallback.calls, c.directCalls, c.otherCalls)
			}
		})
	}
}
