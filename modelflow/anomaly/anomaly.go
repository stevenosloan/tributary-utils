// Package anomaly fetches how unusual the National Water Model's recent
// streamflow is for a river reach, compared with that reach's own history:
// the model's 7-day or 14-day average flow, the percentile bands for the time
// of year, and the category the average falls in ("Below Normal", "High",
// ...).
//
// It reads NOAA's analysis anomaly map service, which serves one row per
// reach. Reaches are NHDPlusV2 reaches identified by COMID, the same COMID the
// gauges and modelflow packages use. The values are model output, not
// measurements.
package anomaly

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/internal/httpx"
	"github.com/stevenosloan/tributary-utils/internal/upstream"
)

// DefaultBaseURL is NOAA's analysis anomaly map service.
const DefaultBaseURL = "https://maps.water.noaa.gov/server/rest/services/nwm/ana_anomaly/MapServer"

// DefaultBatchSize is how many COMIDs one query asks for when
// Options.BatchSize is not set.
const DefaultBatchSize = 200

// maxBatchSize caps Options.BatchSize so a query's URL stays well under 8 KB:
// each COMID adds about 16 bytes once encoded.
const maxBatchSize = 300

// defaultTimeout is the timeout of the HTTP client used when
// Options.HTTPClient is nil; the service can take about ten seconds to answer.
const defaultTimeout = 60 * time.Second

// maxConcurrent caps requests in flight at once for one Query call.
const maxConcurrent = 4

// retryPause is how long Query waits before retrying a failed request.
const retryPause = 500 * time.Millisecond

// Window is the span of days the average flow is taken over.
type Window int

const (
	Window7Day  Window = iota // the 7-day average (layer 0)
	Window14Day               // the 14-day average (layer 1)
)

func (w Window) String() string {
	switch w {
	case Window7Day:
		return "7day"
	case Window14Day:
		return "14day"
	}
	return "Window(" + strconv.Itoa(int(w)) + ")"
}

// valid reports whether w is one of the constants.
func (w Window) valid() bool { return w == Window7Day || w == Window14Day }

// ServiceError is an error the service reports in the body of an HTTP 200
// answer. It is wrapped inside an *Error.
type ServiceError struct {
	Code    int
	Message string
	Details []string
}

func (e *ServiceError) Error() string {
	s := fmt.Sprintf("service error %d: %s", e.Code, e.Message)
	if len(e.Details) > 0 {
		s += " (" + strings.Join(e.Details, "; ") + ")"
	}
	return s
}

// Error reports a failed query to the service.
type Error struct {
	Op     string // the window queried, e.g. "7day"; "query" if no request was made
	Status int    // HTTP status; 0 if no response arrived
	Err    error
}

func (e *Error) Error() string { return fmt.Sprintf("anomaly: %s: %v", e.Op, e.Err) }

func (e *Error) Unwrap() error { return e.Err }

// Timeout reports whether the call timed out, either waiting on the service or
// with the service answering 504 itself.
func (e *Error) Timeout() bool { return upstream.Timeout(e.Status, e.Err) }

// Row is the anomaly of one reach.
type Row struct {
	// COMID is the NHDPlusV2 reach; 0 when the row's feature_id isn't a usable
	// ID (missing, null, not a whole positive number). Attributes still has it.
	COMID       int
	Name        string
	StreamOrder int
	HUC6        string // USGS hydrologic unit
	NWMVersion  string // version of the model that made the values
	// ReferenceTime is the start of the model run the values come from;
	// ValidTime is the time they are for; UpdateTime is when the service
	// stored them. All are UTC; a time that can't be read is the zero Time.
	ReferenceTime, ValidTime, UpdateTime time.Time
	// AverageFlow is the flow averaged over the window and LatestFlow the
	// latest hourly flow. The service labels all its flows cubic feet per
	// second, but only LatestFlow is: AverageFlow and the percentiles below
	// appear to be in cubic meters per second. They are returned as given, not
	// converted; compare AverageFlow with the percentiles, not with LatestFlow.
	AverageFlow, LatestFlow float64
	// Category says where AverageFlow falls among the percentiles, as the
	// service words it, e.g. "Below Normal (11th - 25th)" or "Low (<= 5th)".
	Category string
	// P5 to P95 are the flows at the 5th to 95th percentile of the reach's
	// history for the time of year.
	P5, P10, P25, P75, P90, P95 float64
	// Attributes is the row exactly as the service returned it, with its
	// own field names (e.g. "average_flow_7day"), for keeping or for fields
	// this type doesn't map. Numbers are float64, as encoding/json decodes
	// them into an any.
	Attributes map[string]any
}

// Options configures a Client.
type Options struct {
	BaseURL    string       // defaults to DefaultBaseURL
	HTTPClient *http.Client // defaults to a client with a 60s timeout
	// BatchSize is how many COMIDs one query asks for, for the service's
	// limits on query length and rows; defaults to DefaultBatchSize and is
	// at most 300, to keep the URL short.
	BatchSize int
}

// Client queries the service. It is safe for concurrent use.
type Client struct {
	up    *upstream.Client
	batch int

	// pause waits d or until ctx is done, returning ctx's error then. Tests
	// replace it.
	pause func(ctx context.Context, d time.Duration) error
}

// NewClient returns a Client; a nil opts uses defaults.
func NewClient(opts *Options) *Client {
	var o Options
	if opts != nil {
		o = *opts
	}
	hc := o.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultTimeout}
	}
	batch := o.BatchSize
	if batch <= 0 {
		batch = DefaultBatchSize
	}
	return &Client{
		up:    upstream.New(upstream.Config{Base: cmp.Or(o.BaseURL, DefaultBaseURL), HTTP: hc}),
		batch: min(batch, maxBatchSize),
		pause: wait,
	}
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Query returns the anomaly rows of the reaches with the given COMIDs, sorted
// by COMID. Repeated COMIDs are asked for once.
//
// A reach with no row is absent from the result, which isn't an error. The
// 7-day layer leaves out reaches whose average is in the normal band (between
// the 25th and 75th percentiles), so absence there can mean "normal" as well
// as "unknown reach"; the 14-day layer includes the normal band.
//
// The COMIDs are asked for in batches, a few at a time, and the rows merged.
// A request that fails with 500, 502, 503 or 504, times out, gets no response,
// or whose answer carries a service error with one of those codes, is retried
// once after a short pause. Any other failure, including a batch the service cut short
// (exceededTransferLimit), fails the whole call with an *Error: no partial
// result is returned. A COMID that isn't positive, or a Window that isn't one
// of the constants, is an *Error without a request.
func (c *Client) Query(ctx context.Context, w Window, comids []int) ([]Row, error) {
	if !w.valid() {
		return nil, &Error{Op: "query", Err: fmt.Errorf("invalid window %v", w)}
	}
	var ids []int
	seen := map[int]bool{}
	for _, id := range comids {
		if id <= 0 {
			return nil, &Error{Op: w.String(), Err: fmt.Errorf("invalid COMID %d", id)}
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	rows := make([][]Row, (len(ids)+c.batch-1)/c.batch)
	var fns []func(context.Context) error
	for i := range rows {
		batch := ids[i*c.batch : min((i+1)*c.batch, len(ids))]
		fns = append(fns, func(ctx context.Context) (err error) {
			rows[i], err = c.fetch(ctx, w, batch)
			return err
		})
	}
	if err := httpx.Parallel(ctx, maxConcurrent, fns...); err != nil {
		return nil, err
	}
	out := []Row{}
	for _, r := range rows {
		out = append(out, r...)
	}
	slices.SortStableFunc(out, func(a, b Row) int { return cmp.Compare(a.COMID, b.COMID) })
	return out, nil
}

// fetch asks for one batch, retrying once if the failure may be passing.
func (c *Client) fetch(ctx context.Context, w Window, comids []int) ([]Row, error) {
	rows, err := c.fetchOnce(ctx, w, comids)
	var ae *Error
	if err == nil || !errors.As(err, &ae) || !retryable(ae) {
		return rows, err
	}
	if c.pause(ctx, retryPause) != nil {
		return nil, err
	}
	return c.fetchOnce(ctx, w, comids)
}

// retryable reports whether a failure may be passing: a timeout, no response
// at all (a dropped connection), or a 500, 502, 503 or 504, whether as the
// HTTP status or as the code in a service error. Other statuses, other
// service codes and decode errors are not.
func retryable(e *Error) bool {
	code := e.Status
	var se *ServiceError
	switch {
	case errors.As(e.Err, &se):
		code = se.Code
	case code == 0:
		return true
	}
	switch code {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return e.Timeout()
}

type response struct {
	Error    *ServiceError `json:"error"`
	Exceeded bool          `json:"exceededTransferLimit"`
	Features []struct {
		Attributes map[string]any `json:"attributes"`
	} `json:"features"`
}

func (c *Client) fetchOnce(ctx context.Context, w Window, comids []int) ([]Row, error) {
	op := w.String()
	quoted := make([]string, len(comids))
	for i, id := range comids {
		quoted[i] = "'" + strconv.Itoa(id) + "'" // feature_id is a string field
	}
	q := url.Values{
		"where":          {"feature_id IN (" + strings.Join(quoted, ",") + ")"},
		"outFields":      {"*"},
		"returnGeometry": {"false"},
		"f":              {"json"},
	}
	var r response
	status, err := c.up.GetJSON(ctx, "/"+strconv.Itoa(int(w))+"/query?"+q.Encode(), &r)
	if err != nil {
		return nil, &Error{Op: op, Status: status, Err: err}
	}
	if r.Error != nil {
		return nil, &Error{Op: op, Status: status, Err: r.Error}
	}
	if r.Exceeded {
		return nil, &Error{Op: op, Status: status, Err: fmt.Errorf("exceededTransferLimit: the service cut the %d COMIDs' rows short", len(comids))}
	}
	rows := make([]Row, 0, len(r.Features))
	for _, f := range r.Features {
		rows = append(rows, newRow(w, f.Attributes))
	}
	return rows, nil
}
