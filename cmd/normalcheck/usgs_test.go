package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testAPI(base string) (*statsClient, *ogcClient) {
	a := api{hc: http.DefaultClient, backoff: time.Millisecond}
	return &statsClient{a, base}, &ogcClient{a, base}
}

func TestNormalsChoosesLongestMean(t *testing.T) {
	f := &fakeUSGS{Normals: map[string][]string{"1": {normalsPage("1", "",
		fakeSeries{Stat: "Max", ID: "max", Samples: 90, Values: stdValues},
		fakeSeries{Stat: "Mean", ID: "short", Samples: 20, Values: stdValues},
		fakeSeries{Stat: "Mean", ID: "long", Samples: 40, Values: stdValues,
			Days: map[string]string{"02-29": `["1","2","3","4","5","6","7"]`}},
		fakeSeries{Stat: "Min", ID: "min", Samples: 10, Values: stdValues},
	)}}}
	srv := f.start(t)
	stats, _ := testAPI(srv.URL)
	n, err := stats.Normals(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Chosen != "long" {
		t.Errorf("chosen %q, want long (Max has more samples but isn't a Mean)", n.Chosen)
	}
	if n.Series["Mean"] != 2 || n.Series["Max"] != 1 || n.Series["Min"] != 1 {
		t.Errorf("series = %v", n.Series)
	}
	if len(n.Days) != 366 {
		t.Errorf("%d days, want 366 (month-of-year entries ignored)", len(n.Days))
	}
	if d, ok := n.Days["02-29"]; !ok || d.Edges[0] != 1 || d.Edges[5] != 7 {
		t.Errorf("02-29 = %+v, %v", d, ok)
	}
	if n.SampleMin != 40 || n.SampleMedian != 40 || n.CoarseDays != 0 {
		t.Errorf("min %d median %d coarse %d", n.SampleMin, n.SampleMedian, n.CoarseDays)
	}
}

func TestNormalsYearsLeaveOutLeapDay(t *testing.T) {
	// 02-29 has a sample only every fourth year; it mustn't set the minimum.
	f := &fakeUSGS{Normals: map[string][]string{"1": {normalsPage("1", "",
		fakeSeries{Stat: "Mean", ID: "m", Samples: 40, Values: stdValues,
			DaySamples: map[string]int{"02-29": 10, "07-04": 38}},
	)}}}
	srv := f.start(t)
	stats, _ := testAPI(srv.URL)
	n, err := stats.Normals(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if n.SampleMin != 38 || n.SampleMedian != 40 {
		t.Errorf("min %d median %d, want 38 and 40", n.SampleMin, n.SampleMedian)
	}
	if _, ok := n.Days["02-29"]; !ok {
		t.Error("02-29 dropped from Days; it should only be left out of the years")
	}
}

func TestNormalsMissingPercentiles(t *testing.T) {
	// nan strings and nulls are missing; positions come from "percentiles".
	f := &fakeUSGS{Normals: map[string][]string{"1": {normalsPage("1", "",
		fakeSeries{Stat: "Mean", ID: "m", Samples: 3,
			Pcts:   []string{"95", "75", "50", "25", "10", "5", "90"},
			Values: []string{"nan", "50", "40", "30", "20", "null", "70"},
			Days:   map[string]string{"01-01": `["80","50","40","30","20","10","70"]`}},
	)}}}
	srv := f.start(t)
	stats, _ := testAPI(srv.URL)
	n, err := stats.Normals(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	d := n.Days["03-15"]
	if d.Has != [6]bool{false, true, true, true, true, false} || d.Edges[1] != 20 || d.Edges[3] != 50 || d.Edges[4] != 70 {
		t.Errorf("03-15 = %+v", d)
	}
	if !n.Days["01-01"].complete() {
		t.Errorf("01-01 = %+v, want complete", n.Days["01-01"])
	}
	if n.CoarseDays != 365 {
		t.Errorf("CoarseDays = %d, want 365", n.CoarseDays)
	}
}

func TestNormalsPaging(t *testing.T) {
	f := &fakeUSGS{Normals: map[string][]string{"1": {
		normalsPage("1", "p1", fakeSeries{Stat: "Max", ID: "max", Samples: 9, Values: stdValues}),
		normalsPage("1", "p2", fakeSeries{Stat: "Mean", ID: "m1", Samples: 5, Values: stdValues}),
		normalsPage("1", "", fakeSeries{Stat: "Mean", ID: "m2", Samples: 7, Values: stdValues}),
	}}, Hits: map[string]*atomic.Int32{"normals/1": {}}}
	srv := f.start(t)
	stats, _ := testAPI(srv.URL)
	n, err := stats.Normals(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Chosen != "m2" || n.Series["Mean"] != 2 || n.Series["Max"] != 1 {
		t.Errorf("chosen %q series %v", n.Chosen, n.Series)
	}
	if got := f.Hits["normals/1"].Load(); got != 3 {
		t.Errorf("%d requests, want 3", got)
	}
}

func TestNormalsNone(t *testing.T) {
	f := &fakeUSGS{}
	srv := f.start(t)
	stats, _ := testAPI(srv.URL)
	n, err := stats.Normals(context.Background(), "9")
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Series) != 0 || n.Chosen != "" || len(n.Days) != 0 {
		t.Errorf("got %+v, want empty", n)
	}
	// Only Max and Min series: listed, but nothing is chosen.
	f = &fakeUSGS{Normals: map[string][]string{"2": {normalsPage("2", "",
		fakeSeries{Stat: "Max", ID: "x", Samples: 4, Values: stdValues})}}}
	srv = f.start(t)
	stats, _ = testAPI(srv.URL)
	if n, err = stats.Normals(context.Background(), "2"); err != nil || n.Chosen != "" || n.Series["Max"] != 1 || len(n.Days) != 0 {
		t.Errorf("max only: %+v, %v", n, err)
	}
}

func TestRateLimitRetried(t *testing.T) {
	f := &fakeUSGS{RateLimit429: 2, Normals: map[string][]string{"1": {normalsPage("1", "",
		fakeSeries{Stat: "Mean", ID: "m", Samples: 5, Values: stdValues})}}}
	srv := f.start(t)
	stats, _ := testAPI(srv.URL)
	if n, err := stats.Normals(context.Background(), "1"); err != nil || n.Chosen != "m" {
		t.Fatalf("got %+v, %v", n, err)
	}
	if f.Calls.Load() != 3 {
		t.Errorf("%d calls, want 3", f.Calls.Load())
	}
	f = &fakeUSGS{RateLimit429: 100}
	srv = f.start(t)
	stats, _ = testAPI(srv.URL)
	if _, err := stats.Normals(context.Background(), "1"); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Errorf("got %v, want a rate limit error", err)
	}
	if f.Calls.Load() != retries+1 {
		t.Errorf("%d calls, want %d", f.Calls.Load(), retries+1)
	}
}

func TestDailyUnsortedPagedAndSeries(t *testing.T) {
	rows := []fakeDaily{
		{"a", "2026-03-05", "50"}, {"a", "2026-03-01", "10"}, {"a", "2026-03-04", ""},
		{"a", "2026-03-03", "-999999"}, {"a", "2026-03-02", "20.5"}, {"a", "2026-03-06", "nan"},
		{"b", "2026-03-01", "999"}, // the larger series has this day: ignored
		{"b", "2026-03-06", "60"},  // only the smaller series has this day: filled in
		{"a", "2026-02-27", "1"},   // outside the window
	}
	f := &fakeUSGS{Daily: map[string][]fakeDaily{"1": rows}, PageSize: 2,
		Hits: map[string]*atomic.Int32{"daily/1": {}}}
	srv := f.start(t)
	_, ogc := testAPI(srv.URL)
	set, err := ogc.Daily(context.Background(), "1", "2026-03-01", "2026-03-31")
	if err != nil {
		t.Fatal(err)
	}
	got := set.Values
	if set.Series != 2 {
		t.Errorf("series = %d, want 2", set.Series)
	}
	want := []dayValue{{"2026-03-01", 10}, {"2026-03-02", 20.5}, {"2026-03-05", 50}, {"2026-03-06", 60}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %v, want %v", i, got[i], want[i])
		}
	}
	if h := f.Hits["daily/1"].Load(); h != 4 { // 8 rows in the window, 2 per page
		t.Errorf("%d pages, want 4", h)
	}
}

func TestDailySeriesChange(t *testing.T) {
	// The series ID changes on 3 March: neither series alone has every day.
	var rows []fakeDaily
	for d := 1; d <= 5; d++ {
		rows = append(rows, fakeDaily{"old", fmt.Sprintf("2026-03-%02d", d), "10"})
	}
	for d := 3; d <= 8; d++ {
		rows = append(rows, fakeDaily{"new", fmt.Sprintf("2026-03-%02d", d), "20"})
	}
	f := &fakeUSGS{Daily: map[string][]fakeDaily{"1": rows}}
	srv := f.start(t)
	_, ogc := testAPI(srv.URL)
	set, err := ogc.Daily(context.Background(), "1", "2026-03-01", "2026-03-31")
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Values) != 8 || set.Series != 2 {
		t.Fatalf("got %d days from %d series, want 8 from 2", len(set.Values), set.Series)
	}
	// "new" has more values, so it wins the days both have.
	if set.Values[0].Value != 10 || set.Values[2].Value != 20 || set.Values[4].Value != 20 || set.Values[7].Date != "2026-03-08" {
		t.Errorf("values = %v", set.Values)
	}
}

func TestDailyRefusesForeignNextLink(t *testing.T) {
	srv := httpServer(t, `{"features":[],"links":[{"rel":"next","href":"https://elsewhere.example/next"}]}`)
	_, ogc := testAPI(srv)
	if _, err := ogc.Daily(context.Background(), "1", "2026-03-01", "2026-03-31"); err == nil || !strings.Contains(err.Error(), "not on") {
		t.Errorf("got %v, want a foreign link error", err)
	}
}

func TestLocation(t *testing.T) {
	f := &fakeUSGS{Locations: map[string]string{
		"1": locationJSON("RIVER AT A", "44.7", "EST", "Y", -83.7, 34.7),
		"2": locationJSON("RIVER AT B", "", "", "N", -84, 35),
	}}
	srv := f.start(t)
	_, ogc := testAPI(srv.URL)
	l, err := ogc.Location(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Name != "RIVER AT A" || l.DrainageAreaMi2 == nil || *l.DrainageAreaMi2 != 44.7 ||
		l.Lat != 34.7 || l.Lon != -83.7 || l.TimeZoneAbbr != "EST" || l.UsesDST != "Y" {
		t.Errorf("got %+v", l)
	}
	if l, err = ogc.Location(context.Background(), "2"); err != nil || l.DrainageAreaMi2 != nil || l.TimeZoneAbbr != "" {
		t.Errorf("no area or zone: %+v, %v", l, err)
	}
	if _, err = ogc.Location(context.Background(), "3"); err == nil || !strings.Contains(err.Error(), "no such site") {
		t.Errorf("unknown site: %v", err)
	}
}

func TestMemoRunsOnce(t *testing.T) {
	var m memo[int]
	var calls atomic.Int32
	for range 3 {
		v, err := m.do("k", func() (int, error) { calls.Add(1); return 7, nil })
		if v != 7 || err != nil {
			t.Fatal(v, err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d calls", calls.Load())
	}
}

// limitedAPI is a client with a run-wide limiter, like newEnv makes.
func limitedAPI(base string) (*statsClient, *ogcClient, *rateLimit) {
	lim := &rateLimit{}
	a := api{hc: http.DefaultClient, backoff: time.Millisecond, lim: lim}
	return &statsClient{a, base}, &ogcClient{a, base}, lim
}

func TestRateLimitTripsRun(t *testing.T) {
	f := &fakeUSGS{RateLimit429: 1 << 30}
	srv := f.start(t)
	stats, ogc, lim := limitedAPI(srv.URL)
	if _, err := stats.Normals(context.Background(), "1"); err == nil || !strings.Contains(err.Error(), "rate limit reached") {
		t.Fatalf("got %v", err)
	}
	if lim.tripped() == nil {
		t.Fatal("limit not tripped")
	}
	calls := f.Calls.Load()
	if calls != retries+1 {
		t.Errorf("%d calls before tripping, want %d", calls, retries+1)
	}
	// Every later request, to any client, fails with no HTTP call.
	if _, err := stats.Normals(context.Background(), "2"); err == nil || !strings.Contains(err.Error(), "-api-key") {
		t.Errorf("stats after trip: %v", err)
	}
	if _, err := ogc.Location(context.Background(), "2"); err == nil || !strings.Contains(err.Error(), "rate limit reached") {
		t.Errorf("location after trip: %v", err)
	}
	if _, err := ogc.Daily(context.Background(), "2", "2026-01-01", "2026-01-02"); err == nil {
		t.Error("daily after trip: no error")
	}
	if f.Calls.Load() != calls {
		t.Errorf("%d HTTP calls after trip", f.Calls.Load()-calls)
	}
}

func TestRetryAfterSkipsRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httpServerFunc(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1048")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	stats, _, lim := limitedAPI(srv)
	_, err := stats.Normals(context.Background(), "1")
	if err == nil || !strings.Contains(err.Error(), "try again in about 18 minutes") {
		t.Fatalf("got %v", err)
	}
	if calls.Load() != 1 || lim.tripped() == nil {
		t.Errorf("%d calls, tripped %v; want 1 call and a trip", calls.Load(), lim.tripped())
	}
}

func TestShortRetryAfterIsWaitedOut(t *testing.T) {
	var calls atomic.Int32
	srv := httpServerFunc(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "slow", http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"features":[],"next":null}`))
	})
	stats, _, lim := limitedAPI(srv)
	if _, err := stats.Normals(context.Background(), "1"); err != nil || lim.tripped() != nil || calls.Load() != 2 {
		t.Errorf("err %v, %d calls, tripped %v", err, calls.Load(), lim.tripped())
	}
}

func TestRetryAfterParse(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h := func(v string) http.Header { return http.Header{"Retry-After": {v}} }
	if d := retryAfter(h("90"), now); d != 90*time.Second {
		t.Errorf("seconds: %v", d)
	}
	if d := retryAfter(h(now.Add(time.Hour).Format(http.TimeFormat)), now); d != time.Hour {
		t.Errorf("date: %v", d)
	}
	for _, v := range []string{"", "soon", "-5"} {
		if d := retryAfter(h(v), now); d != 0 {
			t.Errorf("%q: %v", v, d)
		}
	}
}

func TestRunFailsOnRateLimit(t *testing.T) {
	old := retryBackoff
	retryBackoff = time.Millisecond
	t.Cleanup(func() { retryBackoff = old })
	f := &fakeUSGS{RateLimit429: 1 << 30}
	srv := f.start(t)
	path := t.TempDir() + "/sites.txt"
	writeTestFile(t, path, "11111111 a\n22222222 a\n33333333 b\n44444444 b\n55555555 b\n")
	for _, args := range [][]string{
		{"coverage", "-sites", path},
		{"daymean", "-sites", path},
		{"pairs", "-pairs", path},
	} {
		if args[0] == "pairs" {
			writeTestFile(t, path, "11111111 22222222 a\n")
		}
		args = append(args, "-usgs-url", srv.URL, "-stats-url", srv.URL)
		if args[0] == "pairs" {
			args = append(args, "-nldi-url", srv.URL)
		}
		var out, errb strings.Builder
		code := run(args, &out, &errb)
		if code == 0 || !strings.Contains(errb.String(), "rate limit reached") || strings.Count(errb.String(), "rate limit reached") != 1 || out.Len() != 0 {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", args[0], code, out.String(), errb.String())
		}
	}
}
