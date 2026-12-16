// Package normals fetches the day-of-year percentiles USGS computes for a
// gauge's record: for each calendar day, the values a parameter such as
// discharge has fallen below 5%, 10%, ... 95% of the time over the years the
// gauge has reported. They say what is normal for a gauge on a given date.
//
// It uses the USGS Water Data Statistics API. Each gauge has one series per
// parameter and statistic (daily mean, daily maximum, daily minimum), so
// results list every series found. WaterYears returns a gauge's mean for each
// water year instead, from which a long-term mean annual flow follows.
package normals

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/internal/upstream"
)

// DefaultBaseURL is the USGS Water Data Statistics API.
const DefaultBaseURL = "https://api.waterdata.usgs.gov/statistics/v0"

// dayOfYear is the time_of_year_type of the values DayOfYear keeps.
const dayOfYear = "day_of_year"

// maxPages caps the pages one call follows, as a guard against a server that
// never stops handing out new tokens; reaching it is an error.
const maxPages = 100

// Error reports a failed request to the Statistics API.
type Error struct {
	Op     string // the endpoint queried, "observationNormals" or "observationIntervals"
	Status int    // HTTP status; 0 if no response arrived
	// RetryAfter is the wait a 429 response asked for; 0 if it asked for none
	// or the response wasn't a 429.
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string { return fmt.Sprintf("normals: %s: %v", e.Op, e.Err) }

func (e *Error) Unwrap() error { return e.Err }

// Timeout reports whether the call timed out, either waiting on the API or
// with the API answering 504 itself.
func (e *Error) Timeout() bool { return upstream.Timeout(e.Status, e.Err) }

// Point is one percentile of a day's values.
type Point struct {
	Percentile float64 // e.g. 25 for the 25th percentile
	Value      float64 // in the series' unit
}

// Day is the percentiles for one calendar day.
type Day struct {
	// Samples is how many years of values the percentiles are drawn from.
	Samples int
	// Percentiles are sorted by percentile. Percentiles the API couldn't
	// compute (it sends "nan") are left out, so a day can have fewer than the
	// usual seven (5, 10, 25, 50, 75, 90, 95).
	Percentiles []Point
}

// Series is the percentiles of one statistic of one time series.
type Series struct {
	ID        string // the time series identifier, as in readings.DailyValue.SeriesID
	Statistic string // "Mean", "Max" or "Min": which daily statistic the percentiles describe
	Unit      string // e.g. "ft^3/s"
	// Days is keyed by "MM-DD", including "02-29". A day the API has nothing
	// usable for is absent.
	Days map[string]Day
}

// Options configures a Client.
type Options struct {
	BaseURL    string       // defaults to DefaultBaseURL
	HTTPClient *http.Client // defaults to a client with a 30s timeout
	// APIKey is an optional api.data.gov key; requests without one get lower
	// rate limits.
	APIKey string
	// RateLimitRetries is how many times a request the API answers with 429
	// (rate limit hit) is repeated after a wait. 0, the default, never
	// retries and reports the 429 at once.
	RateLimitRetries int
	// RateLimitBackoff is the first wait before a repeat, doubled for each
	// later one, or the response's Retry-After if that is longer; defaults to
	// 2s. A Retry-After longer than all the waits together gives up at once.
	// Ignored unless RateLimitRetries is positive.
	RateLimitBackoff time.Duration
}

// Client queries the Statistics API. It is safe for concurrent use.
type Client struct {
	up *upstream.Client
}

// NewClient returns a Client; a nil opts uses defaults.
func NewClient(opts *Options) *Client {
	var o Options
	if opts != nil {
		o = *opts
	}
	var header http.Header
	if o.APIKey != "" {
		header = http.Header{"X-Api-Key": {o.APIKey}}
	}
	return &Client{up: upstream.New(upstream.Config{
		Base:   cmp.Or(o.BaseURL, DefaultBaseURL),
		HTTP:   o.HTTPClient,
		Header: header,
		Retry:  upstream.NewRetryPolicy(o.RateLimitRetries, o.RateLimitBackoff),
	})}
}

// DayOfYear returns the day-of-year percentiles of one parameter (e.g.
// "00060", discharge) at a gauge, sorted by series ID, then statistic. siteNo is as for
// readings.Client.Latest: "02390000", or with a "USGS-" prefix.
//
// A gauge with no percentiles for the parameter, including a site number the
// API doesn't know, gives an empty result, not an error. An empty site or
// parameter code is an *Error without a request.
//
// Percentile sets that are not by day of year (for example by month) are
// left out. The API pages its answer with a token; DayOfYear follows it until
// it ends or repeats, and joins pieces of the same series.
func (c *Client) DayOfYear(ctx context.Context, siteNo, parameterCode string) ([]Series, error) {
	const op = "observationNormals"
	site := strings.TrimPrefix(strings.TrimSpace(siteNo), "USGS-")
	code := strings.TrimSpace(parameterCode)
	switch {
	case site == "":
		return nil, &Error{Op: op, Err: fmt.Errorf("empty site number")}
	case code == "":
		return nil, &Error{Op: op, Err: fmt.Errorf("empty parameter code")}
	}
	q := url.Values{
		"monitoring_location_id": {"USGS-" + site},
		"parameter_code":         {code},
		"computation_type":       {"percentile"},
		"normal_type":            {"DOY"},
	}

	// A series is its ID and statistic: pieces on later pages join the same one,
	// while an empty or shared ID never mixes Mean, Max and Min days.
	type key struct{ id, statistic string }
	byKey := map[key]*Series{}
	seen := map[string]bool{}
	token := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, &Error{Op: op, Err: fmt.Errorf("more than %d pages", maxPages)}
		}
		if token != "" {
			q.Set("next_token", token)
		}
		var p response
		status, err := c.up.GetJSON(ctx, "/observationNormals?"+q.Encode(), &p)
		if err != nil {
			return nil, &Error{Op: op, Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
		}
		for _, f := range p.Features {
			for _, d := range f.Properties.Data {
				if d.ParameterCode != "" && d.ParameterCode != code {
					continue
				}
				k := key{d.SeriesID, d.Statistic}
				s := byKey[k]
				if s == nil {
					s = &Series{ID: d.SeriesID, Statistic: d.Statistic, Unit: d.Unit, Days: map[string]Day{}}
					byKey[k] = s
				}
				for _, v := range d.Values {
					if day, ok := v.day(); ok {
						s.Days[v.TimeOfYear] = day
					}
				}
			}
		}
		token = ""
		if p.Next != nil {
			token = *p.Next
		}
		if token == "" || seen[token] {
			break
		}
		seen[token] = true
	}

	out := []Series{}
	for _, s := range byKey {
		if len(s.Days) > 0 {
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID || out[i].ID == out[j].ID && out[i].Statistic < out[j].Statistic
	})
	return out, nil
}

// Year is one water year's value. A water year runs from October 1 to
// September 30 and is named by the year it ends in.
type Year struct {
	WaterYear int // e.g. 2025 for October 2024 to September 2025
	// Start and End are the first and last day behind Value, as YYYY-MM-DD. A
	// partial year ends early (the current year, or one whose approved data
	// stops) or starts late (the first year of a record).
	Start, End string
	// Samples is how many days of approved values Value is drawn from; a full
	// year has 365 or 366.
	Samples  int
	Value    float64 // in the series' unit
	Approval string  // as reported, e.g. "approved"
}

// YearSeries is the yearly values of one statistic of one time series.
type YearSeries struct {
	ID        string // the time series identifier, as in Series.ID
	Statistic string // "Mean" for a mean of daily means
	Unit      string // e.g. "ft^3/s"
	Years     []Year // sorted by WaterYear
}

// WaterYears returns the arithmetic mean of one parameter (e.g. "00060",
// discharge) at a gauge for each water year of its record, sorted by series
// ID, then statistic. siteNo is as for DayOfYear.
//
// The means come from approved daily values only, and partial years are kept
// with their Samples so callers can choose to leave them out. A year whose
// value the API couldn't compute (it sends "nan") is left out. A water year
// repeated in the response, or on another page, counts once, the later value
// replacing the earlier. The mean of the
// yearly values of the complete years is the gauge's mean annual flow.
//
// A gauge with no yearly values for the parameter, including a site number the
// API doesn't know, gives an empty result, not an error. An empty site or
// parameter code is an *Error without a request. Paging is followed as for
// DayOfYear.
func (c *Client) WaterYears(ctx context.Context, siteNo, parameterCode string) ([]YearSeries, error) {
	const op = "observationIntervals"
	site := strings.TrimPrefix(strings.TrimSpace(siteNo), "USGS-")
	code := strings.TrimSpace(parameterCode)
	switch {
	case site == "":
		return nil, &Error{Op: op, Err: fmt.Errorf("empty site number")}
	case code == "":
		return nil, &Error{Op: op, Err: fmt.Errorf("empty parameter code")}
	}
	q := url.Values{
		"monitoring_location_id": {"USGS-" + site},
		"parameter_code":         {code},
		"interval_type":          {"WY"},
		"computation_type":       {"arithmetic_mean"},
	}

	type key struct{ id, statistic string }
	// Years are keyed by water year, so one repeated in the response or on a
	// later page replaces the earlier value instead of counting twice.
	byKey := map[key]*YearSeries{}
	byYear := map[key]map[int]Year{}
	seen := map[string]bool{}
	token := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, &Error{Op: op, Err: fmt.Errorf("more than %d pages", maxPages)}
		}
		if token != "" {
			q.Set("next_token", token)
		}
		var p intervalResponse
		status, err := c.up.GetJSON(ctx, "/observationIntervals?"+q.Encode(), &p)
		if err != nil {
			return nil, &Error{Op: op, Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
		}
		for _, f := range p.Features {
			for _, d := range f.Properties.Data {
				if d.ParameterCode != "" && d.ParameterCode != code {
					continue
				}
				k := key{d.SeriesID, d.Statistic}
				s := byKey[k]
				if s == nil {
					s = &YearSeries{ID: d.SeriesID, Statistic: d.Statistic, Unit: d.Unit}
					byKey[k] = s
					byYear[k] = map[int]Year{}
				}
				for _, v := range d.Values {
					if y, ok := v.year(); ok {
						byYear[k][y.WaterYear] = y
					}
				}
			}
		}
		token = ""
		if p.Next != nil {
			token = *p.Next
		}
		if token == "" || seen[token] {
			break
		}
		seen[token] = true
	}

	out := []YearSeries{}
	for k, s := range byKey {
		for _, y := range byYear[k] {
			s.Years = append(s.Years, y)
		}
		if len(s.Years) > 0 {
			slices.SortFunc(s.Years, func(a, b Year) int { return cmp.Compare(a.WaterYear, b.WaterYear) })
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID || out[i].ID == out[j].ID && out[i].Statistic < out[j].Statistic
	})
	return out, nil
}

type intervalResponse struct {
	Features []struct {
		Properties struct {
			Data []intervalSeriesProps `json:"data"`
		} `json:"properties"`
	} `json:"features"`
	Next *string `json:"next"`
}

type intervalSeriesProps struct {
	ParameterCode string          `json:"parameter_code"`
	Unit          string          `json:"unit_of_measure"`
	SeriesID      string          `json:"parent_time_series_id"`
	Statistic     string          `json:"parent_statistic_name"`
	Values        []intervalProps `json:"values"`
}

type intervalProps struct {
	Start       string `json:"start_date"`
	End         string `json:"end_date"`
	Type        string `json:"interval_type"`
	Value       number `json:"value"`
	SampleCount int    `json:"sample_count"`
	Approval    string `json:"approval_status"`
}

// year returns the water year. ok is false for a value that is missing, isn't
// a water year, or whose start date can't be read.
func (v intervalProps) year() (y Year, ok bool) {
	if !v.Value.ok || (v.Type != "" && v.Type != "water_year") {
		return y, false
	}
	t, err := time.Parse(time.DateOnly, v.Start)
	if err != nil {
		return y, false
	}
	wy := t.Year()
	if t.Month() >= time.October {
		wy++
	}
	return Year{WaterYear: wy, Start: v.Start, End: v.End, Samples: v.SampleCount, Value: v.Value.v, Approval: v.Approval}, true
}

type response struct {
	Features []struct {
		Properties struct {
			Data []seriesProps `json:"data"`
		} `json:"properties"`
	} `json:"features"`
	Next *string `json:"next"`
}

type seriesProps struct {
	ParameterCode string     `json:"parameter_code"`
	Unit          string     `json:"unit_of_measure"`
	SeriesID      string     `json:"parent_time_series_id"`
	Statistic     string     `json:"parent_statistic_name"`
	Values        []dayProps `json:"values"`
}

type dayProps struct {
	TimeOfYear  string   `json:"time_of_year"`
	Type        string   `json:"time_of_year_type"`
	Values      []number `json:"values"`
	Percentiles []number `json:"percentiles"`
	SampleCount int      `json:"sample_count"`
}

// day returns the day's percentiles. ok is false for a day that isn't by day
// of year. A day whose values are all missing is kept, with its sample count
// and no percentiles: the API listed it, and callers may count such days.
func (d dayProps) day() (day Day, ok bool) {
	if d.Type != dayOfYear || d.TimeOfYear == "" {
		return day, false
	}
	for i, p := range d.Percentiles {
		if i >= len(d.Values) || !p.ok || !d.Values[i].ok {
			continue
		}
		day.Percentiles = append(day.Percentiles, Point{Percentile: p.v, Value: d.Values[i].v})
	}
	slices.SortStableFunc(day.Percentiles, func(a, b Point) int { return cmp.Compare(a.Percentile, b.Percentile) })
	day.Samples = d.SampleCount
	return day, true
}

// number is a JSON value the API sends as a string ("38.48"), a number, or a
// word for a missing one ("nan", or null). ok is false for a missing or
// non-finite value.
type number struct {
	v  float64
	ok bool
}

func (n *number) UnmarshalJSON(b []byte) error {
	*n = number{}
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil // null, "nan", "" and the like are missing values
	}
	*n = number{v, true}
	return nil
}
