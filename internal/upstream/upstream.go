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
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/cache"
	"github.com/stevenosloan/tributary-utils/internal/httpx"
)

// maxBody caps how much of a response body Get reads.
const maxBody = 64 << 20

// defaultTimeout is the timeout of the HTTP client used when Config.HTTP is nil.
const defaultTimeout = 30 * time.Second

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
}

// Client makes requests against one base URL. It is safe for concurrent use.
type Client struct {
	base   string
	hc     *http.Client
	header http.Header
	cache  cache.Store
	prefix string // start of every cache key
}

// New returns a Client for cfg.
func New(cfg Config) *Client {
	base := strings.TrimRight(cfg.Base, "/")
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{base: base, hc: hc, header: cfg.Header, cache: cfg.Cache,
		prefix: keyPrefix(cfg.CacheNamespace, cfg.CacheVersion, base)}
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
func (c *Client) Get(ctx context.Context, u string) (status int, body []byte, err error) {
	u, err = c.resolve(u)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	for k, vs := range c.header {
		req.Header[k] = vs
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, body, err
}

// GetJSON is Get, decoding a 200 response into dst. Any other status is a
// *StatusError, and a body that doesn't decode is an error saying so.
func (c *Client) GetJSON(ctx context.Context, u string, dst any) (status int, err error) {
	status, body, err := c.Get(ctx, u)
	if err != nil {
		return status, err
	}
	if status != http.StatusOK {
		return status, &StatusError{Status: status, Body: body}
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return status, fmt.Errorf("decoding response: %w", err)
	}
	return status, nil
}

// StatusError describes a non-200 response, with the start of its body.
type StatusError struct {
	Status int
	Body   []byte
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
