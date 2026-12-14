package readings

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/internal/upstream"
)

// dailyMean is the USGS statistic code of a daily mean.
const dailyMean = "00003"

// dateLayout is how Daily takes its start and end.
const dateLayout = "2006-01-02"

// DailyValue is one day's value of a gauge's time series.
type DailyValue struct {
	SeriesID string // time series ID, to tell sensors apart
	Date     string // the day, "YYYY-MM-DD", in the gauge's local time
	Value    float64
	Approval string // "Provisional" or "Approved"
}

// Daily returns the daily mean values a gauge reported for one parameter
// (e.g. "00060", discharge) from start to end, both "YYYY-MM-DD" dates and
// both included, sorted by date then series ID. siteNo is as for Latest.
//
// Days with no value, and values that are NaN or infinite or equal to the
// -999999 sentinel, are left out, so a gauge with no daily values in the
// window gives an empty result, not an error. A row whose time is shorter than
// a date is left out, and a longer one (a timestamp) is cut to its date. If
// the gauge has several series for the parameter, the values of all of them
// are returned, each with its SeriesID. An empty site or parameter code, a date that isn't
// "YYYY-MM-DD", or a start after end is an *Error without a request.
func (c *Client) Daily(ctx context.Context, siteNo, parameterCode, start, end string) ([]DailyValue, error) {
	const op = "daily"
	site := strings.TrimPrefix(strings.TrimSpace(siteNo), "USGS-")
	code := strings.TrimSpace(parameterCode)
	from, errFrom := time.Parse(dateLayout, start)
	to, errTo := time.Parse(dateLayout, end)
	switch {
	case site == "":
		return nil, &Error{Op: op, Err: fmt.Errorf("empty site number")}
	case code == "":
		return nil, &Error{Op: op, Err: fmt.Errorf("empty parameter code")}
	case errFrom != nil:
		return nil, &Error{Op: op, Err: fmt.Errorf("start %q is not a YYYY-MM-DD date", start)}
	case errTo != nil:
		return nil, &Error{Op: op, Err: fmt.Errorf("end %q is not a YYYY-MM-DD date", end)}
	case from.After(to):
		return nil, &Error{Op: op, Err: fmt.Errorf("start %s is after end %s", start, end)}
	}
	q := url.Values{
		"monitoring_location_id": {"USGS-" + site},
		"parameter_code":         {code},
		"statistic_id":           {dailyMean},
		"time":                   {start + "/" + end},
	}
	var props []dailyProps
	if err := fetch(ctx, c, op, q, &props); err != nil {
		return nil, err
	}
	out := []DailyValue{}
	for _, p := range props {
		if p.Value == nil || len(p.Time) < len(dateLayout) {
			continue
		}
		v, err := strconv.ParseFloat(*p.Value, 64)
		if err != nil || v == sentinel || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		out = append(out, DailyValue{SeriesID: p.SeriesID, Date: p.Time[:len(dateLayout)], Value: v, Approval: p.Approval})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].SeriesID < out[j].SeriesID
	})
	return out, nil
}

type dailyProps struct {
	SeriesID string  `json:"time_series_id"`
	Time     string  `json:"time"`
	Value    *string `json:"value"`
	Approval string  `json:"approval_status"`
}

// Location describes a gauge's monitoring location.
type Location struct {
	Name string // e.g. "AMICALOLA CREEK NEAR DAWSONVILLE, GA."
	// DrainageAreaMi2 is the area draining to the gauge in square miles; nil
	// when USGS has none on record.
	DrainageAreaMi2 *float64
	Lat, Lon        float64
	// TimeZone is the gauge's time zone abbreviation, e.g. "EST"; "" if not
	// given. Daily dates are days in this zone.
	TimeZone string
	// UsesDST is whether the gauge's zone observes daylight saving time; nil
	// when USGS doesn't say.
	UsesDST *bool
}

// Location returns a gauge's name, position, drainage area and time zone.
// siteNo is as for Latest. A site number the API doesn't know gives
// ErrUnknownSite; an empty one is an *Error without a request.
func (c *Client) Location(ctx context.Context, siteNo string) (*Location, error) {
	const op = "monitoring-locations"
	site := strings.TrimPrefix(strings.TrimSpace(siteNo), "USGS-")
	if site == "" {
		return nil, &Error{Op: op, Err: fmt.Errorf("empty site number")}
	}
	var f struct {
		Geometry struct {
			Coordinates []float64 `json:"coordinates"`
		} `json:"geometry"`
		Properties struct {
			Name     string   `json:"monitoring_location_name"`
			Area     *float64 `json:"drainage_area"`
			TimeZone string   `json:"time_zone_abbreviation"`
			DST      string   `json:"uses_daylight_savings"`
		} `json:"properties"`
	}
	u := "/collections/monitoring-locations/items/" + url.PathEscape("USGS-"+site) + "?f=json"
	status, err := c.up.GetJSON(ctx, u, &f)
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil, ErrUnknownSite
	}
	if err != nil {
		return nil, &Error{Op: op, Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
	}
	loc := &Location{Name: f.Properties.Name, DrainageAreaMi2: f.Properties.Area, TimeZone: f.Properties.TimeZone}
	if len(f.Geometry.Coordinates) >= 2 {
		loc.Lon, loc.Lat = f.Geometry.Coordinates[0], f.Geometry.Coordinates[1]
	}
	switch strings.ToUpper(strings.TrimSpace(f.Properties.DST)) {
	case "Y":
		loc.UsesDST = ptr(true)
	case "N":
		loc.UsesDST = ptr(false)
	}
	return loc, nil
}

func ptr[T any](v T) *T { return &v }
