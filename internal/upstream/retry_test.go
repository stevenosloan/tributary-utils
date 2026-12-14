package upstream

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// limited answers the first n requests with 429 and the given Retry-After
// header (none if empty), then with a JSON body. hits counts requests.
func limited(t *testing.T, n int, retryAfter string) (srv *httptest.Server, hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if int(hits.Add(1)) <= n {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// recorder replaces c's sleep, recording the waits asked for.
func recorder(c *Client) *[]time.Duration {
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	return &waits
}

func waitsEqual(got []time.Duration, want ...time.Duration) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestRetryThenSucceed(t *testing.T) {
	srv, hits := limited(t, 2, "")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: time.Second}})
	waits := recorder(c)
	var got struct{ OK bool }
	status, err := c.GetJSON(ctx, "/a", &got)
	if err != nil || status != 200 || !got.OK {
		t.Fatalf("got %d, %v, %+v", status, err, got)
	}
	if hits.Load() != 3 || !waitsEqual(*waits, time.Second, 2*time.Second) {
		t.Errorf("hits = %d, waits = %v", hits.Load(), *waits)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	srv, hits := limited(t, 2, "5")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: time.Second}})
	waits := recorder(c)
	if _, err := c.GetJSON(ctx, "/a", &struct{}{}); err != nil {
		t.Fatal(err)
	}
	// Retry-After is longer than both backoffs, 1s and 2s.
	if hits.Load() != 3 || !waitsEqual(*waits, 5*time.Second, 5*time.Second) {
		t.Errorf("hits = %d, waits = %v", hits.Load(), *waits)
	}
}

func TestRetryAfterShorterThanBackoff(t *testing.T) {
	srv, _ := limited(t, 2, "1")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: 3 * time.Second}})
	waits := recorder(c)
	if _, err := c.GetJSON(ctx, "/a", &struct{}{}); err != nil {
		t.Fatal(err)
	}
	if !waitsEqual(*waits, 3*time.Second, 6*time.Second) {
		t.Errorf("waits = %v", *waits)
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	srv, _ := limited(t, 1, now.Add(7*time.Second).Format(http.TimeFormat))
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 4, FirstWait: time.Second}})
	c.now = func() time.Time { return now }
	waits := recorder(c)
	if _, err := c.GetJSON(ctx, "/a", &struct{}{}); err != nil {
		t.Fatal(err)
	}
	if !waitsEqual(*waits, 7*time.Second) {
		t.Errorf("waits = %v", *waits)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"":                        0,
		"30":                      30 * time.Second,
		" 30 ":                    30 * time.Second,
		"0":                       0,
		"-5":                      0,
		"soon":                    0,
		"99999999999999":          maxWait,
		"9999999999999999":        maxWait,
		"99999999999999999999999": maxWait,
		"-99999999999999999999":   0,
		now.Add(time.Minute).Format(http.TimeFormat):  time.Minute,
		now.Add(-time.Minute).Format(http.TimeFormat): 0,
	} {
		if got := parseRetryAfter(in, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestRetryAfterOverBudgetGivesUp(t *testing.T) {
	// Budget is 1s * (2^3 - 1) = 7s.
	srv, hits := limited(t, 10, "8")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: time.Second}})
	waits := recorder(c)
	status, err := c.GetJSON(ctx, "/a", &struct{}{})
	var se *StatusError
	if status != 429 || !errors.As(err, &se) || se.RetryAfter != 8*time.Second {
		t.Fatalf("got %d, %v", status, err)
	}
	if hits.Load() != 1 || len(*waits) != 0 {
		t.Errorf("hits = %d, waits = %v", hits.Load(), *waits)
	}
	if RetryAfter(err) != 8*time.Second || RetryAfter(errors.New("x")) != 0 {
		t.Errorf("RetryAfter(err) = %v", RetryAfter(err))
	}

	// Exactly the budget is still waited out.
	srv, hits = limited(t, 1, "7")
	c = New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: time.Second}})
	waits = recorder(c)
	if _, err := c.GetJSON(ctx, "/a", &struct{}{}); err != nil || !waitsEqual(*waits, 7*time.Second) {
		t.Errorf("at budget: %v, waits %v", err, *waits)
	}
}

func TestRetriesExhausted(t *testing.T) {
	srv, hits := limited(t, 100, "")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 2, FirstWait: time.Second}})
	waits := recorder(c)
	status, err := c.GetJSON(ctx, "/a", &struct{}{})
	var se *StatusError
	if status != 429 || !errors.As(err, &se) || se.RetryAfter != 0 {
		t.Fatalf("got %d, %v", status, err)
	}
	if hits.Load() != 3 || !waitsEqual(*waits, time.Second, 2*time.Second) {
		t.Errorf("hits = %d, waits = %v", hits.Load(), *waits)
	}
}

func TestRetryOffByDefault(t *testing.T) {
	srv, hits := limited(t, 100, "1")
	c := New(Config{Base: srv.URL, HTTP: srv.Client()})
	waits := recorder(c)
	status, body, err := c.Get(ctx, "/a")
	if err != nil || status != 429 || !strings.Contains(string(body), "slow down") {
		t.Fatalf("got %d, %q, %v", status, body, err)
	}
	if hits.Load() != 1 || len(*waits) != 0 {
		t.Errorf("hits = %d, waits = %v", hits.Load(), *waits)
	}
}

func TestRetryOnlyOn429(t *testing.T) {
	srv := server(t)
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: time.Second}})
	waits := recorder(c)
	if status, _ := c.GetJSON(ctx, "/missing", &struct{}{}); status != 404 || len(*waits) != 0 {
		t.Errorf("status %d, waits %v", status, *waits)
	}
}

// cancelOn429 is a transport that answers 429 and cancels the context as it
// does, so the client is left waiting to retry on a done context.
type cancelOn429 struct{ cancel context.CancelFunc }

func (c cancelOn429) RoundTrip(r *http.Request) (*http.Response, error) {
	c.cancel()
	return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {strconv.Itoa(1)}},
		Body: io.NopCloser(strings.NewReader("slow down")), Request: r}, nil
}

func TestRetryContextDoneDuringWait(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The default sleep is used: a wait of an hour must end with the context.
	c := New(Config{Base: "http://example.test", HTTP: &http.Client{Transport: cancelOn429{cancel}},
		Retry: RetryPolicy{Max: 3, FirstWait: time.Hour}})
	status, err := c.GetJSON(cctx, "/a", &struct{}{})
	var se *StatusError
	if status != 429 || !errors.Is(err, context.Canceled) || !errors.As(err, &se) || se.Status != 429 {
		t.Fatalf("got %d, %v", status, err)
	}
}

func TestNewRetryPolicy(t *testing.T) {
	if p := NewRetryPolicy(2, 0); p.Max != 2 || p.FirstWait != 2*time.Second {
		t.Errorf("default = %+v", p)
	}
	if p := NewRetryPolicy(2, time.Second); p.FirstWait != time.Second {
		t.Errorf("given = %+v", p)
	}
	if p := (RetryPolicy{Max: 100, FirstWait: time.Millisecond}); p.budget() != time.Millisecond*(1<<16-1) {
		t.Errorf("budget not capped: %v", p.budget())
	}
}

func TestRetryAfterHugeGivesUp(t *testing.T) {
	srv, hits := limited(t, 10, "99999999999999999999")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3, FirstWait: time.Second}})
	waits := recorder(c)
	_, err := c.GetJSON(ctx, "/a", &struct{}{})
	if RetryAfter(err) != maxWait || hits.Load() != 1 || len(*waits) != 0 {
		t.Errorf("RetryAfter %v, hits %d, waits %v", RetryAfter(err), hits.Load(), *waits)
	}
}

func TestRetryWaitsSaturate(t *testing.T) {
	huge := time.Duration(math.MaxInt64 - 1)
	p := RetryPolicy{Max: 100, FirstWait: huge}
	if p.budget() != maxWait || scale(huge, 1<<15) != maxWait || scale(time.Second, 3) != 3*time.Second {
		t.Errorf("budget %v", p.budget())
	}
	srv, hits := limited(t, 3, "")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: p})
	waits := recorder(c)
	if _, err := c.GetJSON(ctx, "/a", &struct{}{}); err != nil || hits.Load() != 4 {
		t.Fatalf("err %v, hits %d", err, hits.Load())
	}
	for _, w := range *waits {
		if w <= 0 || w > maxWait {
			t.Errorf("wait %v out of range (waits %v)", w, *waits)
		}
	}
}

func TestRetryPolicyWithoutFirstWait(t *testing.T) {
	srv, _ := limited(t, 1, "")
	c := New(Config{Base: srv.URL, HTTP: srv.Client(), Retry: RetryPolicy{Max: 3}})
	waits := recorder(c)
	if _, err := c.GetJSON(ctx, "/a", &struct{}{}); err != nil || !waitsEqual(*waits, 2*time.Second) {
		t.Errorf("err %v, waits %v", err, *waits)
	}
}

func TestRetryAfterOnly429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := New(Config{Base: srv.URL, HTTP: srv.Client()})
	_, err := c.GetJSON(ctx, "/a", &struct{}{})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 503 || se.RetryAfter != 0 {
		t.Errorf("got %v", err)
	}
}
