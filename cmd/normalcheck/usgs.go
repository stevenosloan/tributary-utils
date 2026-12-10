package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stevenosloan/tributary-utils/internal/httpx"
	"github.com/stevenosloan/tributary-utils/readings"
)

// DefaultStatsURL is the USGS Statistics API (beta).
const DefaultStatsURL = "https://api.waterdata.usgs.gov/statistics/v0"

// dischargeCode is the USGS parameter code for discharge.
const dischargeCode = "00060"

// dailyPageLimit is the page size requested for daily values.
const dailyPageLimit = 10000

// sentinel marks a missing value in USGS data.
const sentinel = -999999

// api is the plumbing the three USGS clients share.
type api struct {
	hc  *http.Client
	key string // optional api.data.gov key
	// backoff is the first wait after a 429, doubling each time; 0 is 2s.
	backoff time.Duration
	lim     *rateLimit // shared by the run; may be nil
}

// retries is how many times a request is repeated after a rate-limit answer.
const retries = 4

// rateLimit is the run-wide record that USGS is refusing requests. Once
// tripped, every later request fails at once. A nil *rateLimit never trips.
type rateLimit struct {
	mu  sync.Mutex
	err error
}

// rateLimitMsg is the error of a tripped rateLimit.
const rateLimitMsg = "USGS rate limit reached (the keyless limit is 4,000 requests an hour); rerun later or pass -api-key"

func (l *rateLimit) tripped() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// trip records the limit being hit; wait is how long USGS asked to wait, or 0.
func (l *rateLimit) trip(wait time.Duration) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return
	}
	msg := rateLimitMsg
	if wait > 0 {
		msg += fmt.Sprintf("; try again in about %d minutes", int((wait+time.Minute-1)/time.Minute))
	}
	l.err = errors.New(msg)
}

// retryAfter reads a Retry-After header (seconds or an HTTP date); 0 if
// absent or unreadable.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// retryBudget is the total wait of all retries with first wait.
func retryBudget(first time.Duration) time.Duration { return first * (1<<retries - 1) }

func (a api) firstWait() time.Duration {
	if a.backoff == 0 {
		return 2 * time.Second
	}
	return a.backoff
}

// get fetches u, with the response headers.
func (a api) get(ctx context.Context, u string) (status int, body []byte, h http.Header, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if a.key != "" {
		req.Header.Set("X-Api-Key", a.key)
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, httpx.MaxBody))
	return resp.StatusCode, body, resp.Header, err
}

// getJSON fetches u and decodes it into dst. A 429 is retried with a growing
// wait, up to retries times, unless USGS asks for a wait longer than all the
// retries would take. Giving up on a 429 trips the run's rateLimit, which
// fails this and every later request at once.
func (a api) getJSON(ctx context.Context, u string, dst any) (status int, err error) {
	wait := a.firstWait()
	for try := 0; ; try++ {
		if err := a.lim.tripped(); err != nil {
			return 0, err
		}
		status, body, h, err := a.get(ctx, u)
		if err != nil {
			return status, err
		}
		if status == http.StatusTooManyRequests {
			ra := retryAfter(h, time.Now())
			if ra > retryBudget(a.firstWait()) || try >= retries {
				a.lim.trip(ra)
				if err := a.lim.tripped(); err != nil {
					return status, err
				}
				return status, errors.New(rateLimitMsg)
			}
			d := wait << try
			if ra > d {
				d = ra
			}
			select {
			case <-ctx.Done():
				return status, ctx.Err()
			case <-time.After(d):
			}
			continue
		}
		if status != http.StatusOK {
			return status, httpx.StatusError(status, oneLine(body))
		}
		if err := json.Unmarshal(body, dst); err != nil {
			return status, fmt.Errorf("decoding response: %w", err)
		}
		return status, nil
	}
}

// oneLine collapses the whitespace of an error body.
func oneLine(b []byte) []byte { return []byte(strings.Join(strings.Fields(string(b)), " ")) }

// Normals are a gauge's day-of-year discharge percentiles, from the Mean
// series with the longest record.
type Normals struct {
	// Series counts the site's discharge percentile series by statistic name
	// ("Mean", "Max", "Min").
	Series map[string]int
	// Chosen is the ID of the Mean series used; "" if the site has none.
	Chosen string
	// Days is keyed by "MM-DD" and includes "02-29".
	Days map[string]dayPct
	// SampleMin and SampleMedian are over the days, the years of record
	// behind the percentiles. 02-29 is left out: it has a sample only every
	// fourth year, so it would always be the minimum.
	SampleMin, SampleMedian int
	// CoarseDays counts days missing the 5th or 95th percentile.
	CoarseDays int
}

// statsClient reads USGS day-of-year percentiles.
type statsClient struct {
	api
	base string
}

type statsPage struct {
	Next     *string `json:"next"`
	Features []struct {
		Properties struct {
			Data []struct {
				ParameterCode string `json:"parameter_code"`
				SeriesID      string `json:"parent_time_series_id"`
				Statistic     string `json:"parent_statistic_name"`
				Values        []struct {
					TimeOfYear string `json:"time_of_year"`
					Type       string `json:"time_of_year_type"`
					Values     []any  `json:"values"`
					Percentile []any  `json:"percentiles"`
					Samples    int    `json:"sample_count"`
				} `json:"values"`
			} `json:"data"`
		} `json:"properties"`
	} `json:"features"`
}

// Normals fetches the day-of-year discharge percentiles of a site. A site
// with none gives empty Normals, not an error.
func (c *statsClient) Normals(ctx context.Context, siteNo string) (*Normals, error) {
	type series struct {
		stat string
		days map[string]dayPct
	}
	all := map[string]*series{} // by series ID
	var order []string
	seenTok := map[string]bool{}
	token := ""
	for {
		q := url.Values{
			"monitoring_location_id": {"USGS-" + siteNo},
			"parameter_code":         {dischargeCode},
			"computation_type":       {"percentile"},
			"normal_type":            {"DOY"},
		}
		if token != "" {
			q.Set("next_token", token)
		}
		var p statsPage
		if _, err := c.getJSON(ctx, c.base+"/observationNormals?"+q.Encode(), &p); err != nil {
			return nil, fmt.Errorf("statistics: %w", err)
		}
		for _, f := range p.Features {
			for _, d := range f.Properties.Data {
				if d.ParameterCode != "" && d.ParameterCode != dischargeCode {
					continue
				}
				key := d.SeriesID + "|" + d.Statistic
				s := all[key]
				for _, v := range d.Values {
					if v.Type != "day_of_year" {
						continue
					}
					if s == nil {
						s = &series{stat: d.Statistic, days: map[string]dayPct{}}
						all[key] = s
						order = append(order, key)
					}
					s.days[v.TimeOfYear] = newDayPct(v.Percentile, v.Values, v.Samples)
				}
			}
		}
		if p.Next == nil || *p.Next == "" || seenTok[*p.Next] {
			break
		}
		token = *p.Next
		seenTok[token] = true
	}

	n := &Normals{Series: map[string]int{}, Days: map[string]dayPct{}}
	best := -1
	sort.Strings(order)
	for _, key := range order {
		s := all[key]
		n.Series[s.stat]++
		if !strings.EqualFold(s.stat, "Mean") {
			continue
		}
		var counts []int
		for _, d := range s.days {
			counts = append(counts, d.Samples)
		}
		if m := medianInt(counts); m > best {
			best = m
			n.Chosen = strings.SplitN(key, "|", 2)[0]
			n.Days = s.days
		}
	}
	first := true
	var counts []int
	for day, d := range n.Days {
		if !d.Has[0] || !d.Has[5] {
			n.CoarseDays++
		}
		if day == "02-29" {
			continue
		}
		counts = append(counts, d.Samples)
		if first || d.Samples < n.SampleMin {
			n.SampleMin = d.Samples
			first = false
		}
	}
	n.SampleMedian = medianInt(counts)
	return n, nil
}

// newDayPct maps values to band edges by their percentiles, so the order of
// the arrays doesn't matter. A "nan" string or a null is a missing value.
func newDayPct(pcts, vals []any, samples int) dayPct {
	d := dayPct{Samples: samples}
	for i := 0; i < len(pcts) && i < len(vals); i++ {
		pc, ok := parsePct(pcts[i])
		if !ok {
			continue
		}
		for e, want := range edgePercentiles {
			if pc != want {
				continue
			}
			if v, ok := parsePct(vals[i]); ok {
				d.Edges[e], d.Has[e] = v, true
			}
		}
	}
	return d
}

// dayValue is one daily mean discharge.
type dayValue struct {
	Date  string // "YYYY-MM-DD", the site's local day
	Value float64
}

// ogcClient reads the USGS Water Data OGC API.
type ogcClient struct {
	api
	base string
}

type ogcLinks struct {
	Links []struct {
		Rel  string `json:"rel"`
		Href string `json:"href"`
	} `json:"links"`
}

func (l ogcLinks) next() string {
	for _, x := range l.Links {
		if x.Rel == "next" {
			return x.Href
		}
	}
	return ""
}

// dailySet is a site's daily means and how many series they came from.
type dailySet struct {
	Values []dayValue
	// Series is how many series contributed a value; more than one means the
	// site's series ID changed, or it has several sensors.
	Series int
}

// mergeSeries merges the values of several series by key. For each key the
// value comes from the series with the most values overall if it has one,
// else from the next largest. contributed counts the series that supplied at
// least one value, and primary is the largest series' ID. The result is in no
// particular order.
func mergeSeries[K comparable, T any](bySeries map[string][]T, key func(T) K) (merged []T, contributed int, primary string) {
	var ids []string
	for id := range bySeries {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := bySeries[ids[i]], bySeries[ids[j]]
		return len(a) > len(b) || (len(a) == len(b) && ids[i] < ids[j])
	})
	seen := map[K]bool{}
	for _, id := range ids {
		added := 0
		for _, v := range bySeries[id] {
			if k := key(v); !seen[k] {
				seen[k] = true
				merged = append(merged, v)
				added++
			}
		}
		if added > 0 {
			contributed++
		}
	}
	if len(ids) > 0 {
		primary = ids[0]
	}
	return merged, contributed, primary
}

// Daily returns the daily mean discharge of a site for the dates start to end
// (both "YYYY-MM-DD"), sorted by date. Rows come back unsorted and, if the
// site has several series, with a series ID each; the series are merged by
// date, preferring the one with the most values, so a change of series ID
// within the window loses no days. Missing values are left out.
func (c *ogcClient) Daily(ctx context.Context, siteNo, start, end string) (*dailySet, error) {
	q := url.Values{
		"monitoring_location_id": {"USGS-" + siteNo},
		"parameter_code":         {dischargeCode},
		"statistic_id":           {"00003"},
		"time":                   {start + "/" + end},
		"f":                      {"json"},
		"limit":                  {strconv.Itoa(dailyPageLimit)},
	}
	u := c.base + "/collections/daily/items?" + q.Encode()
	bySeries := map[string][]dayValue{}
	seen := map[string]bool{}
	for u != "" && !seen[u] {
		seen[u] = true
		var p struct {
			ogcLinks
			Features []struct {
				Properties struct {
					SeriesID string  `json:"time_series_id"`
					Time     string  `json:"time"`
					Value    *string `json:"value"`
				} `json:"properties"`
			} `json:"features"`
		}
		if _, err := c.getJSON(ctx, u, &p); err != nil {
			return nil, fmt.Errorf("daily values: %w", err)
		}
		for _, f := range p.Features {
			pr := f.Properties
			if pr.Value == nil || len(pr.Time) < 10 {
				continue
			}
			v, err := strconv.ParseFloat(*pr.Value, 64)
			if err != nil || v == sentinel || math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			bySeries[pr.SeriesID] = append(bySeries[pr.SeriesID], dayValue{pr.Time[:10], v})
		}
		u = p.next()
		if u != "" && !onBase(u, c.base) {
			return nil, fmt.Errorf("daily values: next link %q is not on %s", httpx.Truncate(u, 200), c.base)
		}
	}
	out, n, _ := mergeSeries(bySeries, func(v dayValue) string { return v.Date })
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return &dailySet{Values: out, Series: n}, nil
}

// onBase reports whether u has the scheme and host of base. Each request
// carries the API key, so next links elsewhere are not followed.
func onBase(u, base string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	b, err := url.Parse(base)
	return err == nil && pu.Scheme == b.Scheme && strings.EqualFold(pu.Host, b.Host)
}

// Location is what the monitoring-locations collection says about a gauge.
type Location struct {
	Name string
	// DrainageAreaMi2 is nil if USGS has none.
	DrainageAreaMi2 *float64
	Lat, Lon        float64
	// TimeZoneAbbr is e.g. "EST"; UsesDST is "Y" or "N". Either may be "".
	TimeZoneAbbr, UsesDST string
}

// Location fetches a gauge's monitoring location.
func (c *ogcClient) Location(ctx context.Context, siteNo string) (*Location, error) {
	u := c.base + "/collections/monitoring-locations/items/USGS-" + siteNo + "?f=json"
	var f struct {
		Properties struct {
			Name string   `json:"monitoring_location_name"`
			DA   *float64 `json:"drainage_area"`
			TZ   string   `json:"time_zone_abbreviation"`
			DST  string   `json:"uses_daylight_savings"`
		} `json:"properties"`
		Geometry struct {
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
	}
	status, err := c.getJSON(ctx, u, &f)
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("monitoring location: no such site")
	}
	if err != nil {
		return nil, fmt.Errorf("monitoring location: %w", err)
	}
	l := &Location{Name: f.Properties.Name, DrainageAreaMi2: f.Properties.DA,
		TimeZoneAbbr: f.Properties.TZ, UsesDST: f.Properties.DST}
	if len(f.Geometry.Coordinates) >= 2 {
		l.Lon, l.Lat = f.Geometry.Coordinates[0], f.Geometry.Coordinates[1]
	}
	return l, nil
}

// historyFetcher is the part of readings.Client that daymean uses.
type historyFetcher interface {
	History(ctx context.Context, siteNo, parameterCode string, start, end time.Time) ([]readings.Value, error)
}

// memo caches the result of a call per key, running it once even when
// several goroutines ask.
type memo[T any] struct {
	mu sync.Mutex
	m  map[string]*memoEntry[T]
}

type memoEntry[T any] struct {
	once sync.Once
	val  T
	err  error
}

func (m *memo[T]) do(key string, fn func() (T, error)) (T, error) {
	m.mu.Lock()
	if m.m == nil {
		m.m = map[string]*memoEntry[T]{}
	}
	e := m.m[key]
	if e == nil {
		e = &memoEntry[T]{}
		m.m[key] = e
	}
	m.mu.Unlock()
	e.once.Do(func() { e.val, e.err = fn() })
	return e.val, e.err
}
