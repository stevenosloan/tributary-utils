package readings

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func dv(series, day, val string) string {
	return fmt.Sprintf(`{"time_series_id":%q,"monitoring_location_id":"USGS-a","parameter_code":"00060","statistic_id":"00003","time":%q,"value":%s,"unit_of_measure":"ft^3/s","approval_status":"Approved","qualifier":null}`,
		series, day, val)
}

func TestDaily(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []*http.Request
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r)
		mu.Unlock()
		if r.URL.Path != "/collections/daily/items" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, fixture(t, "daily.json"))
	}))
	defer srv.Close()

	c := NewClient(&Options{BaseURL: srv.URL, APIKey: "k"})
	got, err := c.Daily(ctx, "USGS-02390000", "00060", "2026-11-01", "2026-11-10")
	if err != nil {
		t.Fatal(err)
	}
	// The fixture is unsorted: 11-01, 11-09, 11-07, 11-10, 11-08, 11-02.
	var days []string
	for _, v := range got {
		days = append(days, v.Date)
	}
	if want := "2026-11-01 2026-11-02 2026-11-07 2026-11-08 2026-11-09 2026-11-10"; strings.Join(days, " ") != want {
		t.Fatalf("days = %v, want %s", days, want)
	}
	if v := got[0]; v.Value != 47.7 || v.Approval != "Provisional" || v.SeriesID != "dcc379f993e7483c81b7161d8b05d2ea" {
		t.Errorf("first = %+v", v)
	}
	if len(reqs) != 1 {
		t.Fatalf("got %d requests", len(reqs))
	}
	q := reqs[0].URL.Query()
	if q.Get("monitoring_location_id") != "USGS-02390000" || q.Get("parameter_code") != "00060" ||
		q.Get("statistic_id") != "00003" || q.Get("time") != "2026-11-01/2026-11-10" || q.Get("f") != "json" ||
		reqs[0].Header.Get("X-Api-Key") != "k" {
		t.Errorf("query = %v, key %q", q, reqs[0].Header.Get("X-Api-Key"))
	}
}

func TestDailyDropsMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, fc("",
			dv("s1", "2026-11-03", `"5"`),
			dv("s1", "2026-11-02", `null`),
			dv("s1", "2026-11-04", `"-999999"`),
			dv("s1", "2026-11-05", `"NaN"`),
			dv("s1", "2026-11-06", `"Infinity"`),
			dv("s1", "2026-11-07", `"abc"`),
			dv("s1", "2026-11-08", `"0"`),
			dv("s0", "2026-11-03", `"6"`),
		))
	}))
	defer srv.Close()
	got, err := NewClient(&Options{BaseURL: srv.URL}).Daily(ctx, "a", "00060", "2026-11-01", "2026-11-09")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].SeriesID != "s0" || got[1].SeriesID != "s1" || got[2].Value != 0 {
		t.Errorf("got %+v; want s0 and s1 on 11-03 (by series), then 0 on 11-08", got)
	}
}

func TestDailyEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, fc("")) }))
	defer srv.Close()
	got, err := NewClient(&Options{BaseURL: srv.URL}).Daily(ctx, "a", "00060", "2026-11-01", "2026-11-01")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("got %v, %v; want empty, nil", got, err)
	}
}

func TestDailyPaging(t *testing.T) {
	var srv *httptest.Server
	hits := 0
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Query().Get("cursor") {
		case "2":
			// Links to itself, a page already followed.
			fmt.Fprint(w, fc(srv.URL+"/collections/daily/items?cursor=2", dv("s1", "2026-11-01", `"1"`)))
		default:
			fmt.Fprint(w, fc(srv.URL+"/collections/daily/items?cursor=2", dv("s1", "2026-11-02", `"2"`)))
		}
	}))
	defer srv.Close()
	got, err := NewClient(&Options{BaseURL: srv.URL}).Daily(ctx, "a", "00060", "2026-11-01", "2026-11-02")
	if err != nil || len(got) != 2 || got[0].Value != 1 || hits != 2 {
		t.Errorf("got %+v, %v after %d requests", got, err, hits)
	}
}

func TestDailyRefusesOffBaseNextLink(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed a link off the base URL")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, fc(other.URL+"/next", dv("s1", "2026-11-02", `"2"`)))
	}))
	defer srv.Close()
	_, err := NewClient(&Options{BaseURL: srv.URL, APIKey: "k"}).Daily(ctx, "a", "00060", "2026-11-01", "2026-11-02")
	var re *Error
	if !errors.As(err, &re) || re.Op != "daily" || !strings.Contains(err.Error(), "is not on") {
		t.Errorf("got %v", err)
	}
}

func TestDailyBadArgs(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL})
	for name, args := range map[string][4]string{
		"empty site":   {"", "00060", "2026-11-01", "2026-11-02"},
		"bare prefix":  {"USGS-", "00060", "2026-11-01", "2026-11-02"},
		"empty code":   {"a", "", "2026-11-01", "2026-11-02"},
		"bad start":    {"a", "00060", "11/01/2026", "2026-11-02"},
		"bad end":      {"a", "00060", "2026-11-01", ""},
		"reversed":     {"a", "00060", "2026-11-03", "2026-11-02"},
		"time of day":  {"a", "00060", "2026-11-01T00:00:00Z", "2026-11-02"},
		"open-ended":   {"a", "00060", "..", "2026-11-02"},
		"not a date":   {"a", "00060", "2026-02-31", "2026-03-02"},
		"padded dates": {"a", "00060", " 2026-11-01", "2026-11-02"},
	} {
		_, err := c.Daily(ctx, args[0], args[1], args[2], args[3])
		var re *Error
		if !errors.As(err, &re) || re.Op != "daily" {
			t.Errorf("%s: got %v, want *Error", name, err)
		}
	}
	if called {
		t.Error("bad arguments made a request")
	}
	// The same day is a valid window.
	if _, err := c.Daily(ctx, "a", "00060", "2026-11-02", "2026-11-02"); err == nil || !called {
		t.Errorf("same-day window: err %v, called %v", err, called)
	}
}

func TestDailyErrors(t *testing.T) {
	status := http.StatusInternalServerError
	body := "boom"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusOK {
			fmt.Fprint(w, body)
			return
		}
		http.Error(w, body, status)
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL})

	_, err := c.Daily(ctx, "a", "00060", "2026-11-01", "2026-11-02")
	var re *Error
	if !errors.As(err, &re) || re.Status != 500 || re.Op != "daily" || re.RetryAfter != 0 {
		t.Errorf("500: got %v", err)
	}

	status, body = http.StatusOK, "{"
	_, err = c.Daily(ctx, "a", "00060", "2026-11-01", "2026-11-02")
	if !errors.As(err, &re) || re.Status != 200 || !strings.Contains(err.Error(), "decoding response") {
		t.Errorf("decode: got %v", err)
	}
}

func TestLocation(t *testing.T) {
	var path, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.RawQuery
		fmt.Fprint(w, fixture(t, "location.json"))
	}))
	defer srv.Close()
	loc, err := NewClient(&Options{BaseURL: srv.URL}).Location(ctx, "02390000")
	if err != nil {
		t.Fatal(err)
	}
	if path != "/collections/monitoring-locations/items/USGS-02390000" || query != "f=json" {
		t.Errorf("requested %s?%s", path, query)
	}
	if loc.Name != "AMICALOLA CREEK NEAR DAWSONVILLE, GA." || loc.DrainageAreaMi2 == nil || *loc.DrainageAreaMi2 != 89 ||
		loc.TimeZone != "EST" || loc.UsesDST == nil || !*loc.UsesDST ||
		loc.Lat != 34.4262777777778 || loc.Lon != -84.2125277777778 {
		t.Errorf("loc = %+v", loc)
	}
}

func TestLocationNullable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"type":"Feature","properties":{"monitoring_location_name":"X","drainage_area":null,"time_zone_abbreviation":null,"uses_daylight_savings":"N"},"geometry":{"type":"Point","coordinates":[-100.5,40.25]}}`)
	}))
	defer srv.Close()
	loc, err := NewClient(&Options{BaseURL: srv.URL}).Location(ctx, "USGS-1")
	if err != nil {
		t.Fatal(err)
	}
	if loc.DrainageAreaMi2 != nil || loc.TimeZone != "" || loc.UsesDST == nil || *loc.UsesDST || loc.Lon != -100.5 || loc.Lat != 40.25 {
		t.Errorf("loc = %+v", loc)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"properties":{"uses_daylight_savings":null},"geometry":null}`)
	}))
	defer srv2.Close()
	loc, err = NewClient(&Options{BaseURL: srv2.URL}).Location(ctx, "1")
	if err != nil || loc.UsesDST != nil || loc.Lat != 0 {
		t.Errorf("sparse: %+v, %v", loc, err)
	}
}

func TestLocationErrors(t *testing.T) {
	status, body := http.StatusNotFound, `{"code":"NotFound"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusOK {
			fmt.Fprint(w, body)
			return
		}
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "42")
		}
		http.Error(w, body, status)
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL})

	if _, err := c.Location(ctx, "0239000"); !errors.Is(err, ErrUnknownSite) {
		t.Errorf("404: got %v, want ErrUnknownSite", err)
	}

	status = http.StatusInternalServerError
	_, err := c.Location(ctx, "a")
	var re *Error
	if !errors.As(err, &re) || re.Status != 500 || re.Op != "monitoring-locations" || errors.Is(err, ErrUnknownSite) {
		t.Errorf("500: got %v", err)
	}

	status = http.StatusTooManyRequests
	_, err = c.Location(ctx, "a")
	if !errors.As(err, &re) || re.Status != 429 || re.RetryAfter != 42*time.Second {
		t.Errorf("429: got %v (RetryAfter %v)", err, re)
	}

	status, body = http.StatusOK, "{"
	_, err = c.Location(ctx, "a")
	if !errors.As(err, &re) || !strings.Contains(err.Error(), "decoding response") {
		t.Errorf("decode: got %v", err)
	}

	for _, s := range []string{"", " ", "USGS-"} {
		if _, err := c.Location(ctx, s); !errors.As(err, &re) || re.Status != 0 {
			t.Errorf("Location(%q) = %v", s, err)
		}
	}
}

func TestRateLimitOptions(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "30")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	// Off by default: one request, with the wait the API asked for reported.
	_, err := NewClient(&Options{BaseURL: srv.URL}).Daily(ctx, "a", "00060", "2026-11-01", "2026-11-02")
	var re *Error
	if !errors.As(err, &re) || re.Status != 429 || re.RetryAfter != 30*time.Second || hits != 1 {
		t.Errorf("default: got %v after %d requests", err, hits)
	}

	// On, but the wait asked for is over the budget of 1s+2s: gives up at once.
	hits = 0
	c := NewClient(&Options{BaseURL: srv.URL, RateLimitRetries: 2, RateLimitBackoff: time.Second})
	_, err = c.Daily(ctx, "a", "00060", "2026-11-01", "2026-11-02")
	if !errors.As(err, &re) || re.Status != 429 || re.RetryAfter != 30*time.Second || hits != 1 {
		t.Errorf("over budget: got %v after %d requests", err, hits)
	}
	if _, err := c.Latest(ctx, []string{"a"}); !errors.As(err, &re) || re.RetryAfter != 30*time.Second {
		t.Errorf("Latest: got %v", err)
	}
}

func TestDailyCutsTimestampsToDates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, fc("",
			dv("s1", "2026-11-03T00:00:00+00:00", `"3"`),
			dv("s1", "2026-11-02", `"2"`),
			dv("s1", "2026-11", `"9"`),
			dv("s1", "", `"9"`),
		))
	}))
	defer srv.Close()
	got, err := NewClient(&Options{BaseURL: srv.URL}).Daily(ctx, "a", "00060", "2026-11-01", "2026-11-05")
	if err != nil || len(got) != 2 || got[0].Date != "2026-11-02" || got[1].Date != "2026-11-03" || got[1].Value != 3 {
		t.Errorf("got %+v, %v", got, err)
	}
}
