// Package upstream is the round trip to one JSON API, shared by the packages
// in this module: building the request, refusing links that leave the API,
// reading a capped body, decoding it, and caching results in a cache.Store.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/cache"
	"github.com/stevenosloan/tributary-utils/internal/httpx"
)

// maxBody caps how much of a response body Get reads.
const maxBody = 64 << 20

// defaultTimeout is the timeout of the HTTP client used when Config.HTTP is nil.
const defaultTimeout = 30 * time.Second

// maxRetries caps RetryPolicy.Max, which keeps the backoff from overflowing.
const maxRetries = 16

// maxWait caps every wait and budget, so large settings saturate instead of
// overflowing.
const maxWait = time.Duration(math.MaxInt64 / 2)

// defaultFirstWait is the first wait of a RetryPolicy built by NewRetryPolicy
// when none is given.
const defaultFirstWait = 2 * time.Second

// RetryPolicy says how Get answers 429 Too Many Requests. The zero value
// never retries.
type RetryPolicy struct {
	// Max is how many times a request is repeated after a 429; 0 is off.
	Max int
	// FirstWait is the wait before the first repeat. Each later wait doubles
	// it, or is the server's Retry-After if that is longer.
	FirstWait time.Duration
}

// NewRetryPolicy returns the policy for max retries starting at firstWait,
// which defaults to 2s when not positive.
func NewRetryPolicy(max int, firstWait time.Duration) RetryPolicy {
	if firstWait <= 0 {
		firstWait = defaultFirstWait
	}
	return RetryPolicy{Max: max, FirstWait: firstWait}
}

// budget is the total wait of all the retries if none is cut short.
func (p RetryPolicy) budget() time.Duration {
	return scale(p.FirstWait, 1<<min(p.Max, maxRetries)-1)
}

// scale returns d*k, or maxWait if that is more. It is 0 unless d and k are
// both positive.
func scale(d time.Duration, k int64) time.Duration {
	if d <= 0 || k <= 0 {
		return 0
	}
	if d > maxWait/time.Duration(k) {
		return maxWait
	}
	return d * time.Duration(k)
}

// Config describes one upstream API.
type Config struct {
	Base   string       // the API's root URL; a trailing "/" is trimmed
	HTTP   *http.Client // nil: a client with a 30s timeout
	Header http.Header  // sent on every request, e.g. User-Agent or X-Api-Key
	// Cache holds results for CacheGet and CacheSet; nil means every lookup
	// misses and nothing is stored.
	Cache cache.Store
	// CacheNamespace and CacheVersion start every key: the namespace names the
	// client, the version the shape of what's stored.
	CacheNamespace, CacheVersion string
	// Retry repeats a request the server answers with 429. The zero value
	// turns it off.
	Retry RetryPolicy
}

// Client makes requests against one base URL. It is safe for concurrent use.
type Client struct {
	base   string
	hc     *http.Client
	header http.Header
	cache  cache.Store
	prefix string // start of every cache key
	retry  RetryPolicy

	// sleep waits d or until ctx is done, returning ctx's error then. now is
	// the time Retry-After dates are measured from. Tests replace both.
	sleep func(ctx context.Context, d time.Duration) error
	now   func() time.Time
}

// New returns a Client for cfg.
func New(cfg Config) *Client {
	base := strings.TrimRight(cfg.Base, "/")
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	if cfg.Retry.Max > 0 && cfg.Retry.FirstWait <= 0 {
		cfg.Retry.FirstWait = defaultFirstWait
	}
	return &Client{base: base, hc: hc, header: cfg.Header, cache: cfg.Cache,
		prefix: keyPrefix(cfg.CacheNamespace, cfg.CacheVersion, base),
		retry:  cfg.Retry, sleep: sleep, now: time.Now}
}

// keyPrefix returns the start of every key a client stores under: the
// namespace, the version of the stored shape, and the base URL's scheme and
// host (both lowercased), followed by a colon, e.g.
// "weather:v1:https://api.weather.gov:". Including the endpoint lets clients
// on different endpoints share a Store.
func keyPrefix(namespace, version, base string) string {
	origin := strings.ToLower(base)
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		origin = strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	}
	return namespace + ":" + version + ":" + origin + ":"
}

// Base returns the base URL, without a trailing "/".
func (c *Client) Base() string { return c.base }

// OnBase reports whether u is an absolute URL with the base URL's scheme and
// host.
func (c *Client) OnBase(u string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	b, err := url.Parse(c.base)
	return err == nil && pu.Scheme == b.Scheme && strings.EqualFold(pu.Host, b.Host)
}

// resolve turns u into the URL to request: a path (starting with a single
// "/") is appended to the base, and anything else must be on the base.
func (c *Client) resolve(u string) (string, error) {
	if strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") {
		return c.base + u, nil
	}
	if !c.OnBase(u) {
		return "", fmt.Errorf("link %q is not on %s", httpx.Truncate(u, 200), c.base)
	}
	return u, nil
}

// Get fetches u as JSON, adding the configured headers. u is a path on the
// base or an absolute URL on it; any other link is refused. status is 0 if no
// response arrived. A non-nil err means the request failed or the body
// couldn't be read; a non-200 status alone isn't an error.
//
// With a Retry policy, a 429 is repeated after a wait: the policy's first wait
// doubled each time, or the response's Retry-After if that is longer. It gives
// up, returning the 429, when the retries are used up or when Retry-After is
// longer than all the waits together. If ctx ends during a wait, err wraps
// both the 429 and ctx's error.
func (c *Client) Get(ctx context.Context, u string) (status int, body []byte, err error) {
	r, err := c.get(ctx, u)
	return r.status, r.body, err
}

// response is what one round trip returned.
type response struct {
	status     int
	body       []byte
	retryAfter time.Duration // the Retry-After header; 0 if none
}

func (c *Client) get(ctx context.Context, u string) (response, error) {
	u, err := c.resolve(u)
	if err != nil {
		return response{}, err
	}
	for try := 0; ; try++ {
		r, err := c.once(ctx, u)
		if err != nil || r.status != http.StatusTooManyRequests || try >= min(c.retry.Max, maxRetries) ||
			r.retryAfter > c.retry.budget() {
			return r, err
		}
		if err := c.sleep(ctx, max(scale(c.retry.FirstWait, 1<<try), r.retryAfter)); err != nil {
			se := &StatusError{Status: r.status, Body: r.body, RetryAfter: r.retryAfter}
			return r, fmt.Errorf("waiting to retry after %w: %w", se, err)
		}
	}
}

// once makes one request to the resolved URL u.
func (c *Client) once(ctx context.Context, u string) (response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return response{}, err
	}
	for k, vs := range c.header {
		req.Header[k] = vs
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	r := response{status: resp.StatusCode, body: body}
	if r.status == http.StatusTooManyRequests {
		r.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), c.now())
	}
	return r, err
}

// sleep waits d, or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// parseRetryAfter reads a Retry-After header, a number of seconds or an HTTP
// date, as a wait from now, at most maxWait. It is 0 if the header is
// missing, unreadable or in the past.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return scale(time.Second, n)
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(v, "-") {
		return maxWait // too many seconds to count
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// GetJSON is Get, decoding a 200 response into dst. Any other status is a
// *StatusError, and a body that doesn't decode is an error saying so.
func (c *Client) GetJSON(ctx context.Context, u string, dst any) (status int, err error) {
	r, err := c.get(ctx, u)
	if err != nil {
		return r.status, err
	}
	if r.status != http.StatusOK {
		return r.status, &StatusError{Status: r.status, Body: r.body, RetryAfter: r.retryAfter}
	}
	if err := json.Unmarshal(r.body, dst); err != nil {
		return r.status, fmt.Errorf("decoding response: %w", err)
	}
	return r.status, nil
}

// StatusError describes a non-200 response, with the start of its body.
type StatusError struct {
	Status int
	Body   []byte
	// RetryAfter is the wait a 429 response's Retry-After header asked for; 0
	// if it had none or the status isn't 429.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, http.StatusText(e.Status), httpx.Truncate(string(e.Body), 200))
}

// Timeout reports whether a request timed out, either waiting on the server
// or with the server answering 504 itself.
func Timeout(status int, err error) bool {
	var ne net.Error
	return status == http.StatusGatewayTimeout ||
		errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &ne) && ne.Timeout())
}

// RetryAfter returns the wait a *StatusError in err's chain asked for, or 0.
func RetryAfter(err error) time.Duration {
	var se *StatusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// Key returns the cache key for parts: the prefix, then the parts joined by
// colons.
func (c *Client) Key(parts ...string) string { return c.prefix + strings.Join(parts, ":") }

// CacheGet decodes the JSON value under key into dst, reporting whether it
// did. A store error or an undecodable value is a miss, and so is any lookup
// without a Cache.
func (c *Client) CacheGet(ctx context.Context, key string, dst any) bool {
	if c.cache == nil {
		return false
	}
	b, ok, err := c.cache.Get(ctx, key)
	if err != nil || !ok {
		return false
	}
	return json.Unmarshal(b, dst) == nil
}

// CacheSet stores v as JSON for ttl, ignoring any error. It does nothing
// without a Cache or when ttl is not positive.
func (c *Client) CacheSet(ctx context.Context, key string, v any, ttl time.Duration) {
	if c.cache == nil || ttl <= 0 {
		return
	}
	if b, err := json.Marshal(v); err == nil {
		_ = c.cache.Set(ctx, key, b, ttl)
	}
}
