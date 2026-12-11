package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stevenosloan/tributary-utils/cache"
)

var ctx = context.Background()

// server answers every request with its path and the headers it saw echoed
// back as JSON fields.
func server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			http.Error(w, "no such thing", http.StatusNotFound)
		case "/bad":
			w.Write([]byte("{"))
		default:
			w.Write([]byte(`{"path":"` + r.URL.RequestURI() + `","accept":"` + r.Header.Get("Accept") +
				`","agent":"` + r.Header.Get("User-Agent") + `"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type echo struct{ Path, Accept, Agent string }

func TestGetPathAndAbsolute(t *testing.T) {
	srv := server(t)
	c := New(Config{Base: srv.URL + "/", HTTP: srv.Client(), Header: http.Header{"User-Agent": {"test-agent"}}})
	if c.Base() != srv.URL {
		t.Errorf("Base = %q", c.Base())
	}
	for _, u := range []string{"/a?x=1", srv.URL + "/a?x=1"} {
		var got echo
		status, err := c.GetJSON(ctx, u, &got)
		if err != nil || status != 200 {
			t.Fatalf("%s: %d %v", u, status, err)
		}
		if got.Path != "/a?x=1" || got.Accept != "application/json" || got.Agent != "test-agent" {
			t.Errorf("%s: got %+v", u, got)
		}
	}
}

func TestOnBase(t *testing.T) {
	c := New(Config{Base: "https://API.Example.test/v1"})
	for u, want := range map[string]bool{
		"https://api.example.test/other": true,
		"HTTPS://Api.Example.Test/x":     true,
		"http://api.example.test/x":      false,
		"https://api.example.test:8443/": false,
		"https://other.test/x":           false,
		"/x":                             false,
	} {
		if got := c.OnBase(u); got != want {
			t.Errorf("OnBase(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestGetRefusesOffBase(t *testing.T) {
	srv := server(t)
	c := New(Config{Base: srv.URL, HTTP: srv.Client()})
	long := "https://evil.test/" + strings.Repeat("x", 300)
	for _, u := range []string{"https://evil.test/a", "//evil.test/a", "a/b", "", long} {
		status, _, err := c.Get(ctx, u)
		if err == nil || status != 0 || !strings.Contains(err.Error(), "is not on "+srv.URL) {
			t.Errorf("Get(%.30q) = %d, %v", u, status, err)
		}
	}
	_, _, err := c.Get(ctx, long)
	if !strings.HasPrefix(err.Error(), `link "https://evil.test/xxx`) || !strings.Contains(err.Error(), "…\" is not on ") {
		t.Errorf("long link error = %v", err)
	}
	if strings.Contains(err.Error(), strings.Repeat("x", 250)) {
		t.Errorf("link not truncated: %v", err)
	}
}

func TestGetJSONErrors(t *testing.T) {
	srv := server(t)
	c := New(Config{Base: srv.URL, HTTP: srv.Client()})
	var dst echo

	status, err := c.GetJSON(ctx, "/missing", &dst)
	var se *StatusError
	if status != 404 || !errors.As(err, &se) || se.Status != 404 {
		t.Fatalf("got %d, %v", status, err)
	}
	if want := "404 Not Found: no such thing\n"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}

	status, err = c.GetJSON(ctx, "/bad", &dst)
	if status != 200 || err == nil || !strings.HasPrefix(err.Error(), "decoding response: ") {
		t.Errorf("got %d, %v", status, err)
	}

	srv.Close()
	status, err = c.GetJSON(ctx, "/a", &dst)
	if status != 0 || err == nil {
		t.Errorf("closed server: %d, %v", status, err)
	}
}

func TestStatusErrorTruncates(t *testing.T) {
	e := &StatusError{Status: 503, Body: []byte(strings.Repeat("y", 300))}
	want := "503 Service Unavailable: " + strings.Repeat("y", 200) + "…"
	if e.Error() != want {
		t.Errorf("got %q", e.Error())
	}
}

func TestTimeout(t *testing.T) {
	if !Timeout(http.StatusGatewayTimeout, nil) || !Timeout(0, context.DeadlineExceeded) {
		t.Error("timeout not recognised")
	}
	if Timeout(http.StatusBadGateway, errors.New("x")) {
		t.Error("plain error is not a timeout")
	}
}

func TestKey(t *testing.T) {
	for base, want := range map[string]string{
		"https://API.Example.test/v1": "ns:v1:https://api.example.test:",
		"http://127.0.0.1:8080":       "ns:v1:http://127.0.0.1:8080:",
	} {
		c := New(Config{Base: base, CacheNamespace: "ns", CacheVersion: "v1"})
		if got := c.Key(); got != want {
			t.Errorf("Key() for %q = %q, want %q", base, got, want)
		}
		if got := c.Key("kind", "id"); got != want+"kind:id" {
			t.Errorf("Key(kind, id) = %q", got)
		}
	}
	a := New(Config{Base: "http://a", CacheNamespace: "ns", CacheVersion: "v1"})
	b := New(Config{Base: "https://a", CacheNamespace: "ns", CacheVersion: "v1"})
	d := New(Config{Base: "http://b", CacheNamespace: "ns", CacheVersion: "v1"})
	if a.Key("k") == b.Key("k") || a.Key("k") == d.Key("k") {
		t.Error("key ignores scheme or host")
	}
}

type failing struct{}

func (failing) Get(context.Context, string) ([]byte, bool, error) { return nil, false, errors.New("x") }
func (failing) Set(context.Context, string, []byte, time.Duration) error {
	return errors.New("x")
}

func TestCache(t *testing.T) {
	m := cache.NewMemory()
	c := New(Config{Base: "http://a", Cache: m})
	var got []int
	c.CacheSet(ctx, "k", []int{1, 2}, time.Hour)
	if !c.CacheGet(ctx, "k", &got) || len(got) != 2 {
		t.Errorf("got %v", got)
	}

	m.Set(ctx, "bad", []byte("{"), time.Hour)
	if c.CacheGet(ctx, "bad", &got) || c.CacheGet(ctx, "none", &got) {
		t.Error("undecodable or missing value hit")
	}

	c.CacheSet(ctx, "zero", 1, 0)
	c.CacheSet(ctx, "neg", 1, -time.Second)
	var n int
	if c.CacheGet(ctx, "zero", &n) || c.CacheGet(ctx, "neg", &n) {
		t.Error("ttl <= 0 stored a value")
	}

	f := New(Config{Base: "http://a", Cache: failing{}})
	if f.CacheGet(ctx, "k", &got) {
		t.Error("store error hit")
	}
	f.CacheSet(ctx, "k", 1, time.Hour) // must not panic

	none := New(Config{Base: "http://a"})
	none.CacheSet(ctx, "k", 1, time.Hour)
	if none.CacheGet(ctx, "k", &n) {
		t.Error("nil Cache hit")
	}
}
