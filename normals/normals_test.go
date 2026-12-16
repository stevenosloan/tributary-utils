package normals

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

func fixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/observationNormals.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// page builds a response with one series, whose days are given as time of
// year, type and values (percentiles are 5, 50 and 95).
func page(next, id string, days ...string) string {
	n := "null"
	if next != "" {
		n = fmt.Sprintf("%q", next)
	}
	return fmt.Sprintf(`{"type":"FeatureCollection","features":[{"properties":{"monitoring_location_id":"USGS-a","data":[{"parameter_code":"00060","unit_of_measure":"ft^3/s","parent_time_series_id":%q,"parent_statistic_name":"Mean","values":[%s]}]}}],"next":%s}`,
		id, strings.Join(days, ","), n)
}

func day(toy, typ, values string) string {
	return fmt.Sprintf(`{"time_of_year":%q,"time_of_year_type":%q,"values":%s,"percentiles":["5","50","95"],"sample_count":30}`, toy, typ, values)
}

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewClient(&Options{BaseURL: srv.URL})
}

func TestDayOfYear(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []*http.Request
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r)
		mu.Unlock()
		fmt.Fprint(w, fixture(t))
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL, APIKey: "k"})

	got, err := c.DayOfYear(ctx, "USGS-03460000", "00060")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range got {
		ids = append(ids, s.Statistic)
	}
	// The fixture lists Min, Max, Mean; their IDs sort as Mean, Max, Min.
	if want := []string{"Mean", "Max", "Min"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("statistics = %v, want %v (sorted by ID)", ids, want)
	}
	mean := got[0]
	if mean.ID != "4690a15b408342718bde2c7adacf59a2" || mean.Unit != "ft^3/s" || len(mean.Days) != 3 {
		t.Errorf("mean = %+v", mean)
	}
	d := mean.Days["01-01"]
	if d.Samples != 82 || len(d.Percentiles) != 7 || d.Percentiles[0] != (Point{5, 38.48}) || d.Percentiles[6] != (Point{95, 397.95}) {
		t.Errorf("01-01 = %+v", d)
	}
	if _, ok := mean.Days["02-29"]; !ok {
		t.Error("02-29 missing")
	}
	// nan percentiles are dropped, the rest kept in order.
	mx := got[1].Days["02-29"]
	if want := []Point{{25, 121}, {50, 181}, {75, 267}}; !reflect.DeepEqual(mx.Percentiles, want) {
		t.Errorf("max 02-29 = %v, want %v", mx.Percentiles, want)
	}

	if len(reqs) != 1 {
		t.Fatalf("got %d requests", len(reqs))
	}
	q := reqs[0].URL.Query()
	if reqs[0].URL.Path != "/observationNormals" || q.Get("monitoring_location_id") != "USGS-03460000" ||
		q.Get("parameter_code") != "00060" || q.Get("computation_type") != "percentile" || q.Get("normal_type") != "DOY" ||
		q.Has("next_token") || reqs[0].Header.Get("X-Api-Key") != "k" {
		t.Errorf("request = %s, key %q", reqs[0].URL, reqs[0].Header.Get("X-Api-Key"))
	}
}

func TestDayOfYearDropsMissing(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, page("", "s1",
			day("01-01", "day_of_year", `["nan","5.5",null]`),
			day("01-02", "day_of_year", `["nan","nan","nan"]`),
			day("01-03", "day_of_year", `[1,"2","Infinity"]`),
			day("01-04", "month_of_year", `["1","2","3"]`),
			// Values shorter than percentiles: the extra percentile has no value.
			`{"time_of_year":"01-05","time_of_year_type":"day_of_year","values":["9"],"percentiles":["5","50"],"sample_count":3}`,
		))
	})
	got, err := c.DayOfYear(ctx, "a", "00060")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	days := got[0].Days
	if len(days) != 4 {
		t.Fatalf("days = %+v; want 01-01, 01-02, 01-03, 01-05", days)
	}
	// A day with every value missing is kept, with its samples and no points.
	if d := days["01-02"]; d.Samples != 30 || len(d.Percentiles) != 0 {
		t.Errorf("01-02 = %+v; want 30 samples and no percentiles", d)
	}
	if want := []Point{{50, 5.5}}; !reflect.DeepEqual(days["01-01"].Percentiles, want) {
		t.Errorf("01-01 = %v", days["01-01"].Percentiles)
	}
	if want := []Point{{5, 1}, {50, 2}}; !reflect.DeepEqual(days["01-03"].Percentiles, want) {
		t.Errorf("01-03 = %v", days["01-03"].Percentiles)
	}
	if want := []Point{{5, 9}}; !reflect.DeepEqual(days["01-05"].Percentiles, want) {
		t.Errorf("01-05 = %v", days["01-05"].Percentiles)
	}
}

func TestDayOfYearAllMissing(t *testing.T) {
	// A series whose values are all missing is still listed: its days carry
	// sample counts, and its statistic says what the gauge has.
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, page("", "s1", day("01-01", "day_of_year", `["nan","nan","nan"]`)))
	})
	got, err := c.DayOfYear(ctx, "a", "00060")
	if err != nil || len(got) != 1 || len(got[0].Days) != 1 || len(got[0].Days["01-01"].Percentiles) != 0 {
		t.Fatalf("got %+v, %v; want one series with one empty day", got, err)
	}
}

func TestDayOfYearNoData(t *testing.T) {
	for name, body := range map[string]string{
		"unknown site": `{"type":"FeatureCollection","features":[],"next":null}`,
		"other type":   page("", "s1", day("01-01", "month_of_year", `["1","2","3"]`)),
		"no features":  `{}`,
	} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
		got, err := c.DayOfYear(ctx, "0239000", "00060")
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("%s: got %v, %v; want empty, nil", name, got, err)
		}
	}
}

func TestDayOfYearOtherParameter(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Replace(page("", "s1", day("01-01", "day_of_year", `["1","2","3"]`)), `"00060"`, `"00065"`, 1))
	})
	if got, err := c.DayOfYear(ctx, "a", "00060"); err != nil || len(got) != 0 {
		t.Errorf("got %v, %v; want series of another parameter left out", got, err)
	}
}

func TestDayOfYearPaging(t *testing.T) {
	var tokens []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("next_token")
		tokens = append(tokens, tok)
		switch tok {
		case "":
			fmt.Fprint(w, page("t1", "s1", day("01-01", "day_of_year", `["1","2","3"]`)))
		case "t1":
			// Same series continued, and a token it already gave: ends here.
			fmt.Fprint(w, page("t1", "s1", day("01-02", "day_of_year", `["4","5","6"]`)))
		default:
			t.Errorf("unexpected token %q", tok)
		}
	})
	got, err := c.DayOfYear(ctx, "a", "00060")
	if err != nil || len(got) != 1 || len(got[0].Days) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if want := []string{"", "t1"}; !reflect.DeepEqual(tokens, want) {
		t.Errorf("tokens = %q, want %q", tokens, want)
	}
}

func TestDayOfYearPagingNeverEnds(t *testing.T) {
	n := 0
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprint(w, page(fmt.Sprint("t", n), "s1", day("01-01", "day_of_year", `["1","2","3"]`)))
	})
	_, err := c.DayOfYear(ctx, "a", "00060")
	var ne *Error
	if !errors.As(err, &ne) || n != maxPages || !strings.Contains(err.Error(), "pages") {
		t.Errorf("got %v after %d requests", err, n)
	}
}

func TestDayOfYearBadArgs(t *testing.T) {
	called := false
	c := serve(t, func(w http.ResponseWriter, r *http.Request) { called = true })
	for name, args := range map[string][2]string{
		"empty site":  {"", "00060"},
		"bare prefix": {"USGS-", "00060"},
		"empty code":  {"a", " "},
	} {
		_, err := c.DayOfYear(ctx, args[0], args[1])
		var ne *Error
		if !errors.As(err, &ne) || ne.Op != "observationNormals" || ne.Status != 0 {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if called {
		t.Error("bad arguments made a request")
	}
}

func TestDayOfYearErrors(t *testing.T) {
	status, body := http.StatusInternalServerError, "boom"
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "17")
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	})
	var ne *Error

	_, err := c.DayOfYear(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.Status != 500 || ne.Op != "observationNormals" || ne.Timeout() {
		t.Errorf("500: got %v", err)
	}

	status = http.StatusTooManyRequests
	_, err = c.DayOfYear(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.Status != 429 || ne.RetryAfter != 17*time.Second {
		t.Errorf("429: got %v", err)
	}

	status = http.StatusGatewayTimeout
	_, err = c.DayOfYear(ctx, "a", "00060")
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Errorf("504: got %v", err)
	}

	status, body = 200, "{"
	_, err = c.DayOfYear(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.Status != 200 || !strings.Contains(err.Error(), "decoding response") {
		t.Errorf("decode: got %v", err)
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
	var ne *Error

	_, err := NewClient(&Options{BaseURL: srv.URL}).DayOfYear(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.Status != 429 || ne.RetryAfter != 30*time.Second || hits != 1 {
		t.Errorf("default: got %v after %d requests", err, hits)
	}

	// A wait of 30s is over the budget of 1s+2s, so it gives up at once.
	hits = 0
	c := NewClient(&Options{BaseURL: srv.URL, RateLimitRetries: 2, RateLimitBackoff: time.Second})
	_, err = c.DayOfYear(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.RetryAfter != 30*time.Second || hits != 1 {
		t.Errorf("over budget: got %v after %d requests", err, hits)
	}
}

func TestNewClientNil(t *testing.T) {
	if NewClient(nil).up.Base() != DefaultBaseURL {
		t.Error("default base URL not used")
	}
}

func TestDayOfYearKeepsStatisticsApart(t *testing.T) {
	// Two series sharing an empty ID, told apart by statistic.
	series := func(stat, toy, v string) string {
		return fmt.Sprintf(`{"parameter_code":"00060","unit_of_measure":"ft^3/s","parent_time_series_id":"","parent_statistic_name":%q,"values":[%s]}`,
			stat, day(toy, "day_of_year", v))
	}
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"features":[{"properties":{"data":[%s,%s]}}],"next":null}`,
			series("Mean", "01-01", `["1","2","3"]`), series("Max", "01-02", `["4","5","6"]`))
	})
	got, err := c.DayOfYear(ctx, "a", "00060")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Same ID, so ordered by statistic.
	if got[0].Statistic != "Max" || len(got[0].Days) != 1 || got[0].Days["01-02"].Samples == 0 ||
		got[1].Statistic != "Mean" || len(got[1].Days) != 1 || got[1].Days["01-01"].Samples == 0 {
		t.Errorf("got %+v", got)
	}
}

func yearsFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/observationIntervals.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// yearsPage builds a response with one series, whose years are given as
// start, end and value; the sample count is 365.
func yearsPage(next, id string, years ...[3]string) string {
	n := "null"
	if next != "" {
		n = fmt.Sprintf("%q", next)
	}
	var vs []string
	for _, y := range years {
		vs = append(vs, fmt.Sprintf(`{"start_date":%q,"end_date":%q,"interval_type":"water_year","value":%q,"sample_count":365,"approval_status":"approved"}`, y[0], y[1], y[2]))
	}
	return fmt.Sprintf(`{"features":[{"properties":{"data":[{"parameter_code":"00060","unit_of_measure":"ft^3/s","parent_time_series_id":%q,"parent_statistic_name":"Mean","values":[%s]}]}}],"next":%s}`,
		id, strings.Join(vs, ","), n)
}

func TestWaterYears(t *testing.T) {
	var reqs []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, r)
		fmt.Fprint(w, yearsFixture(t))
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL, APIKey: "k"})

	got, err := c.WaterYears(ctx, "USGS-01420500", "00060")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	s := got[0]
	if s.ID != "faa95c04993443cab14855dab545d273" || s.Statistic != "Mean" || s.Unit != "ft^3/s" || len(s.Years) != 7 {
		t.Fatalf("series = %+v", s)
	}
	// The first year of the record is partial: it starts in July, in water year
	// 1913, and the next one starts in October 1913, so it is water year 1914.
	if want := (Year{WaterYear: 1913, Start: "1913-07-25", End: "1913-09-30", Samples: 68, Value: 94.206, Approval: "approved"}); s.Years[0] != want {
		t.Errorf("first = %+v, want %+v", s.Years[0], want)
	}
	if y := s.Years[1]; y.WaterYear != 1914 || y.Samples != 282 {
		t.Errorf("second = %+v", y)
	}
	// The current year is partial and ends early.
	if want := (Year{WaterYear: 2026, Start: "2025-10-01", End: "2026-06-23", Samples: 266, Value: 554.939, Approval: "approved"}); s.Years[6] != want {
		t.Errorf("last = %+v, want %+v", s.Years[6], want)
	}
	if y := s.Years[5]; y.WaterYear != 2025 || y.Samples != 365 {
		t.Errorf("2025 = %+v", y)
	}

	if len(reqs) != 1 {
		t.Fatalf("got %d requests", len(reqs))
	}
	q := reqs[0].URL.Query()
	if reqs[0].URL.Path != "/observationIntervals" || q.Get("monitoring_location_id") != "USGS-01420500" ||
		q.Get("parameter_code") != "00060" || q.Get("interval_type") != "WY" || q.Get("computation_type") != "arithmetic_mean" ||
		q.Has("next_token") || reqs[0].Header.Get("X-Api-Key") != "k" {
		t.Errorf("request = %s, key %q", reqs[0].URL, reqs[0].Header.Get("X-Api-Key"))
	}
}

func TestWaterYearsDropsMissing(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		// Out of order on purpose: results are sorted by water year.
		fmt.Fprint(w, yearsPage("", "s1",
			[3]string{"2021-10-01", "2022-09-30", "12.5"},
			[3]string{"2019-10-01", "2020-09-30", "nan"},
			[3]string{"2018-10-01", "2019-09-30", ""},
			[3]string{"bad", "2018-09-30", "7"},
			[3]string{"2017-10-01", "2018-09-30", "7"},
		))
	})
	got, err := c.WaterYears(ctx, "a", "00060")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	var wys []int
	for _, y := range got[0].Years {
		wys = append(wys, y.WaterYear)
	}
	if want := []int{2018, 2022}; !reflect.DeepEqual(wys, want) {
		t.Errorf("water years = %v, want %v", wys, want)
	}
}

func TestWaterYearsNoData(t *testing.T) {
	other := strings.Replace(yearsPage("", "s1", [3]string{"2021-10-01", "2022-09-30", "1"}), `"00060"`, `"00065"`, 1)
	for name, body := range map[string]string{
		"unknown site":    `{"type":"FeatureCollection","features":[],"next":null}`,
		"other parameter": other,
		"no features":     `{}`,
	} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
		got, err := c.WaterYears(ctx, "0239000", "00060")
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("%s: got %v, %v; want empty, nil", name, got, err)
		}
	}
}

func TestWaterYearsPaging(t *testing.T) {
	var tokens []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("next_token")
		tokens = append(tokens, tok)
		switch tok {
		case "":
			fmt.Fprint(w, yearsPage("t1", "s1", [3]string{"2021-10-01", "2022-09-30", "1"}))
		case "t1":
			fmt.Fprint(w, yearsPage("t1", "s1", [3]string{"2022-10-01", "2023-09-30", "2"}))
		default:
			t.Errorf("unexpected token %q", tok)
		}
	})
	got, err := c.WaterYears(ctx, "a", "00060")
	if err != nil || len(got) != 1 || len(got[0].Years) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if want := []string{"", "t1"}; !reflect.DeepEqual(tokens, want) {
		t.Errorf("tokens = %q, want %q", tokens, want)
	}

	n := 0
	c = serve(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		fmt.Fprint(w, yearsPage(fmt.Sprint("t", n), "s1", [3]string{"2021-10-01", "2022-09-30", "1"}))
	})
	_, err = c.WaterYears(ctx, "a", "00060")
	var ne *Error
	if !errors.As(err, &ne) || n != maxPages || !strings.Contains(err.Error(), "pages") {
		t.Errorf("endless: got %v after %d requests", err, n)
	}
}

func TestWaterYearsErrors(t *testing.T) {
	called := false
	c := serve(t, func(w http.ResponseWriter, r *http.Request) { called = true })
	var ne *Error
	for name, args := range map[string][2]string{"empty site": {"USGS-", "00060"}, "empty code": {"a", " "}} {
		_, err := c.WaterYears(ctx, args[0], args[1])
		if !errors.As(err, &ne) || ne.Op != "observationIntervals" || ne.Status != 0 {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if called {
		t.Error("bad arguments made a request")
	}

	status := http.StatusTooManyRequests
	c = serve(t, func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "17")
		}
		w.WriteHeader(status)
	})
	_, err := c.WaterYears(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.Op != "observationIntervals" || ne.Status != 429 || ne.RetryAfter != 17*time.Second {
		t.Errorf("429: got %v", err)
	}
	status = http.StatusInternalServerError
	_, err = c.WaterYears(ctx, "a", "00060")
	if !errors.As(err, &ne) || ne.Status != 500 || ne.Op != "observationIntervals" {
		t.Errorf("500: got %v", err)
	}
}

func TestWaterYearsRepeatedYear(t *testing.T) {
	// 2022 comes twice on the first page and again on the second: one year,
	// the last value.
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("next_token") == "" {
			fmt.Fprint(w, yearsPage("t1", "s1",
				[3]string{"2021-10-01", "2022-09-30", "1"},
				[3]string{"2021-10-01", "2022-09-30", "2"}))
			return
		}
		fmt.Fprint(w, yearsPage("", "s1",
			[3]string{"2021-10-01", "2022-09-30", "3"},
			[3]string{"2022-10-01", "2023-09-30", "4"}))
	})
	got, err := c.WaterYears(ctx, "a", "00060")
	if err != nil || len(got) != 1 || len(got[0].Years) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if y := got[0].Years; y[0].WaterYear != 2022 || y[0].Value != 3 || y[1].WaterYear != 2023 || y[1].Value != 4 {
		t.Errorf("years = %+v", y)
	}
}
