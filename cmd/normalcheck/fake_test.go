package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSeries is one percentile series of a fake site: the same percentiles
// every day of the year (366 days, 02-29 included) unless Days overrides one.
type fakeSeries struct {
	Stat, ID string
	Samples  int
	Pcts     []string          // defaults to the seven NOAA percentiles
	Values   []string          // "null" and "nan" are written as such
	Days     map[string]string // "MM-DD" -> JSON array of values, replacing Values
	// DaySamples overrides Samples for some days ("MM-DD").
	DaySamples map[string]int
}

var sevenPcts = []string{"5", "10", "25", "50", "75", "90", "95"}

// stdValues are the percentile values most tests use: p5..p95 of 10, 20, 30,
// 40, 50, 70, 80.
var stdValues = []string{"10", "20", "30", "40", "50", "70", "80"}

func jsonArray(vals []string) string {
	out := make([]string, len(vals))
	for i, v := range vals {
		switch v {
		case "null":
			out[i] = "null"
		default:
			out[i] = strconv.Quote(v)
		}
	}
	return "[" + strings.Join(out, ",") + "]"
}

func (s fakeSeries) json() string {
	pcts := s.Pcts
	if pcts == nil {
		pcts = sevenPcts
	}
	var days []string
	for d := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC); d.Year() == 2024; d = d.AddDate(0, 0, 1) {
		key := d.Format("01-02")
		vals := jsonArray(s.Values)
		if o, ok := s.Days[key]; ok {
			vals = o
		}
		n := s.Samples
		if o, ok := s.DaySamples[key]; ok {
			n = o
		}
		days = append(days, fmt.Sprintf(`{"time_of_year":%q,"time_of_year_type":"day_of_year","values":%s,"percentiles":%s,"sample_count":%d,"approval_status":"approved","computation":"percentile"}`,
			key, vals, jsonArray(pcts), n))
	}
	// A month-of-year entry, which must be ignored.
	days = append(days, `{"time_of_year":"12","time_of_year_type":"month_of_year","values":["1","2","3","4","5","6","7"],"percentiles":["5","10","25","50","75","90","95"],"sample_count":999,"computation":"percentile"}`)
	return fmt.Sprintf(`{"parameter_code":"00060","unit_of_measure":"ft^3/s","parent_time_series_id":%q,"parent_statistic_id":"00003","parent_statistic_name":%q,"values":[%s]}`,
		s.ID, s.Stat, strings.Join(days, ","))
}

// normalsPage is the JSON of a statistics response with one feature.
func normalsPage(site string, next string, series ...fakeSeries) string {
	data := make([]string, len(series))
	for i, s := range series {
		data[i] = s.json()
	}
	n := "null"
	if next != "" {
		n = strconv.Quote(next)
	}
	return fmt.Sprintf(`{"type":"FeatureCollection","features":[{"type":"Feature","properties":{"monitoring_location_id":"USGS-%s","data":[%s]}}],"next":%s}`,
		site, strings.Join(data, ","), n)
}

type fakeDaily struct {
	Series string
	Date   string
	Value  string // "" is null
}

type fakeReading struct {
	Series string
	Time   time.Time
	Value  float64
}

// fakeUSGS serves the three USGS APIs and the 15-minute readings from canned
// data. It counts requests per path.
type fakeUSGS struct {
	// Normals maps a site to the statistics pages, served in order by
	// next_token ("" first, then "p1", "p2", ...).
	Normals map[string][]string
	// Locations maps a site to the JSON of its properties and coordinates;
	// others are 404.
	Locations map[string]string
	Daily     map[string][]fakeDaily
	Readings  map[string][]fakeReading
	PageSize  int // daily rows per page; 0 is all
	// Block lists sites whose statistics requests hang until the client gives up.
	Block map[string]bool
	// RateLimit429 answers the first n requests with 429.
	RateLimit429 int32

	Hits  map[string]*atomic.Int32
	hits  atomic.Int32
	Calls atomic.Int32
}

func (f *fakeUSGS) hit(key string) {
	if f.Hits == nil {
		return
	}
	if c := f.Hits[key]; c != nil {
		c.Add(1)
	}
}

func (f *fakeUSGS) start(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Calls.Add(1)
		if f.hits.Add(1) <= f.RateLimit429 {
			http.Error(w, `{"error":"OVER_RATE_LIMIT"}`, http.StatusTooManyRequests)
			return
		}
		q := r.URL.Query()
		site := strings.TrimPrefix(q.Get("monitoring_location_id"), "USGS-")
		switch {
		case strings.HasSuffix(r.URL.Path, "/observationNormals"):
			if q.Get("parameter_code") != "00060" || q.Get("computation_type") != "percentile" || q.Get("normal_type") != "DOY" {
				t.Errorf("unexpected statistics query %q", r.URL.RawQuery)
			}
			if f.Block[site] {
				<-r.Context().Done()
				return
			}
			pages := f.Normals[site]
			i := 0
			if tok := q.Get("next_token"); tok != "" {
				i, _ = strconv.Atoi(strings.TrimPrefix(tok, "p"))
			}
			f.hit("normals/" + site)
			if i >= len(pages) {
				fmt.Fprint(w, `{"type":"FeatureCollection","features":[],"next":null}`)
				return
			}
			fmt.Fprint(w, pages[i])
		case strings.Contains(r.URL.Path, "/monitoring-locations/items/"):
			id := strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], "USGS-")
			f.hit("location/" + id)
			body, ok := f.Locations[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, body)
		case strings.HasSuffix(r.URL.Path, "/collections/daily/items"):
			if q.Get("statistic_id") != "00003" || q.Get("parameter_code") != "00060" {
				t.Errorf("unexpected daily query %q", r.URL.RawQuery)
			}
			f.hit("daily/" + site)
			f.serveDaily(w, srv.URL, q, site)
		case strings.HasSuffix(r.URL.Path, "/collections/continuous/items"):
			f.hit("continuous/" + site)
			parts := strings.Split(q.Get("time"), "/")
			start, _ := time.Parse(time.RFC3339, parts[0])
			end, _ := time.Parse(time.RFC3339, parts[1])
			var feats []string
			for _, v := range f.Readings[site] {
				if v.Time.Before(start) || v.Time.After(end) {
					continue
				}
				feats = append(feats, fmt.Sprintf(`{"properties":{"time_series_id":%q,"monitoring_location_id":"USGS-%s","parameter_code":"00060","time":%q,"value":"%g","unit_of_measure":"ft^3/s","approval_status":"Provisional","qualifier":null}}`,
					v.Series, site, v.Time.Format(time.RFC3339), v.Value))
			}
			fmt.Fprintf(w, `{"features":[%s],"links":[]}`, strings.Join(feats, ","))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeUSGS) serveDaily(w http.ResponseWriter, base string, q url.Values, site string) {
	parts := strings.Split(q.Get("time"), "/")
	var rows []fakeDaily
	for _, d := range f.Daily[site] {
		if d.Date >= parts[0] && d.Date <= parts[1] {
			rows = append(rows, d)
		}
	}
	off := 0
	if c := q.Get("cursor"); c != "" {
		off, _ = strconv.Atoi(c)
	}
	end := len(rows)
	if f.PageSize > 0 && off+f.PageSize < end {
		end = off + f.PageSize
	}
	var feats []string
	for _, d := range rows[off:end] {
		v := "null"
		if d.Value != "" {
			v = strconv.Quote(d.Value)
		}
		feats = append(feats, fmt.Sprintf(`{"properties":{"time_series_id":%q,"monitoring_location_id":"USGS-%s","parameter_code":"00060","statistic_id":"00003","time":%q,"value":%s,"approval_status":"Approved"}}`,
			d.Series, site, d.Date, v))
	}
	links := `[]`
	if end < len(rows) {
		nq := url.Values{}
		for k, v := range q {
			nq[k] = v
		}
		nq.Set("cursor", strconv.Itoa(end))
		links = fmt.Sprintf(`[{"rel":"self","href":"x"},{"rel":"next","href":%q}]`, base+"/collections/daily/items?"+nq.Encode())
	}
	fmt.Fprintf(w, `{"features":[%s],"links":%s}`, strings.Join(feats, ","), links)
}

// locationJSON is a monitoring location; da "" is null, tz "" omits the zone.
func locationJSON(name, da, tz, dst string, lon, lat float64) string {
	if da == "" {
		da = "null"
	}
	zone := "null"
	if tz != "" {
		zone = strconv.Quote(tz)
	}
	return fmt.Sprintf(`{"type":"Feature","properties":{"monitoring_location_name":%q,"drainage_area":%s,"time_zone_abbreviation":%s,"uses_daylight_savings":%q},"geometry":{"type":"Point","coordinates":[%g,%g]}}`,
		name, da, zone, dst, lon, lat)
}

// httpServer serves body to every request.
func httpServer(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// setNow replaces the clock of run for the test.
func setNow(t *testing.T, now time.Time) {
	t.Helper()
	old := timeNow
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = old })
}

// httpServerFunc serves every request with h.
func httpServerFunc(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}
