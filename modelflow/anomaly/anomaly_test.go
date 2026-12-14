package anomaly

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// askedFor returns the COMIDs in a request's where clause.
func askedFor(r *http.Request) []int {
	var ids []int
	for _, m := range regexp.MustCompile(`'(\d+)'`).FindAllStringSubmatch(r.URL.Query().Get("where"), -1) {
		n, _ := strconv.Atoi(m[1])
		ids = append(ids, n)
	}
	return ids
}

// rowFor is a minimal 7-day row for a COMID.
func rowFor(id int) string {
	return fmt.Sprintf(`{"attributes":{"feature_id":"%d","average_flow_7day":%d.5}}`, id, id)
}

// client returns a Client on srv whose retry pause is recorded, not waited.
func client(srv *httptest.Server, batch int) (*Client, *[]time.Duration) {
	c := NewClient(&Options{BaseURL: srv.URL, HTTPClient: srv.Client(), BatchSize: batch})
	var pauses []time.Duration
	c.pause = func(_ context.Context, d time.Duration) error {
		pauses = append(pauses, d)
		return nil
	}
	return c, &pauses
}

func TestQuery14Day(t *testing.T) {
	var reqs []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, r)
		fmt.Fprint(w, fixture(t, "layer14.json"))
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window14Day, []int{179, 101})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].COMID != 101 || rows[1].COMID != 179 {
		t.Fatalf("rows = %+v", rows)
	}
	r := rows[0]
	ref := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	want := Row{
		COMID: 101, Name: "Unnamed Stream", StreamOrder: 3, HUC6: "120200", NWMVersion: "3.1",
		ReferenceTime: ref, ValidTime: ref, UpdateTime: time.Date(2026, 12, 13, 0, 50, 35, 0, time.UTC),
		AverageFlow: 0.07363095, LatestFlow: 3.17832293, Category: "Below Normal (11th - 25th)",
		P5: 0.03, P10: 0.05, P25: 0.14, P75: 3.751, P90: 7.116, P95: 9.244,
	}
	r.Attributes = nil
	if !reflect.DeepEqual(r, want) {
		t.Errorf("row = %+v\nwant  %+v", r, want)
	}
	if rows[0].ReferenceTime.Location() != time.UTC {
		t.Errorf("location = %v", rows[0].ReferenceTime.Location())
	}
	if rows[1].LatestFlow != 0 || rows[1].Category != "Low (<= 5th)" {
		t.Errorf("second = %+v", rows[1])
	}

	if len(reqs) != 1 {
		t.Fatalf("got %d requests", len(reqs))
	}
	q := reqs[0].URL.Query()
	if reqs[0].URL.Path != "/1/query" || q.Get("where") != "feature_id IN ('179','101')" || q.Get("outFields") != "*" ||
		q.Get("returnGeometry") != "false" || q.Get("f") != "json" {
		t.Errorf("request = %s", reqs[0].URL)
	}
}

func TestQuery7Day(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		fmt.Fprint(w, fixture(t, "layer7.json"))
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, []int{101})
	if err != nil || len(rows) != 1 {
		t.Fatalf("got %+v, %v", rows, err)
	}
	if path != "/0/query" || rows[0].AverageFlow != 0.0123 || rows[0].Category != "Low (<= 5th)" || rows[0].P95 != 9.244 {
		t.Errorf("path %s, row %+v", path, rows[0])
	}
}

func TestQueryKeepsAttributes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, fixture(t, "layer14.json"))
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window14Day, []int{101})
	if err != nil {
		t.Fatal(err)
	}
	a := rows[0].Attributes
	// The row as returned: the service's own names and values, including
	// ones with no typed field.
	if a["feature_id"] != "101" || a["average_flow_14day"] != 0.07363095 || a["oid"] != 1.0 ||
		a["reference_time"] != "2026-12-13 00:00:00 UTC" || a["valid_time"] != "2026-12-13 00:00:00" || len(a) != 18 {
		t.Errorf("attributes = %v (%d fields)", a, len(a))
	}
	if _, ok := a["average_flow_7day"]; ok {
		t.Error("attributes gained a field")
	}
}

func TestQueryTolerantFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"features":[
			{"attributes":{"feature_id":"5","average_flow_7day":null,"valid_time":"soon","latest_flow":"2.5","prcntle_5":"nan"}},
			{"attributes":{"feature_id":7}}]}`)
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, []int{5, 7})
	if err != nil || len(rows) != 2 {
		t.Fatalf("got %+v, %v", rows, err)
	}
	if r := rows[0]; r.AverageFlow != 0 || !r.ValidTime.IsZero() || r.LatestFlow != 2.5 || r.P5 != 0 || r.Attributes["valid_time"] != "soon" {
		t.Errorf("row = %+v", r)
	}
	if rows[1].COMID != 7 {
		t.Errorf("numeric feature_id: %+v", rows[1])
	}
}

func TestQueryAbsentRows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, fixture(t, "layer7.json")) // only reach 101
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, []int{101, 999})
	if err != nil || len(rows) != 1 {
		t.Errorf("got %+v, %v", rows, err)
	}

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"features":[]}`) }))
	defer srv2.Close()
	c, _ = client(srv2, 0)
	rows, err = c.Query(ctx, Window7Day, []int{1})
	if err != nil || rows == nil || len(rows) != 0 {
		t.Errorf("empty: got %#v, %v", rows, err)
	}
}

func TestQueryNoComids(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("made a request") }))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, nil)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Errorf("got %#v, %v", rows, err)
	}
}

func TestQueryBatches(t *testing.T) {
	var (
		mu    sync.Mutex
		asked [][]int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := askedFor(r)
		mu.Lock()
		asked = append(asked, ids)
		mu.Unlock()
		var rows []string
		for _, id := range ids {
			if id != 40 { // 40 has no row
				rows = append(rows, rowFor(id))
			}
		}
		fmt.Fprintf(w, `{"features":[%s]}`, strings.Join(rows, ","))
	}))
	defer srv.Close()
	c, _ := client(srv, 2)
	// 60 and 10 are repeated.
	rows, err := c.Query(ctx, Window7Day, []int{60, 10, 50, 60, 40, 30, 10, 20})
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, r := range rows {
		got = append(got, r.COMID)
	}
	if want := []int{10, 20, 30, 50, 60}; !reflect.DeepEqual(got, want) {
		t.Errorf("COMIDs = %v, want %v (merged, sorted, without the absent 40)", got, want)
	}
	var all []int
	for _, a := range asked {
		all = append(all, a...)
	}
	if len(asked) != 3 || len(all) != 6 {
		t.Errorf("asked %v: want 6 distinct COMIDs in 3 batches of 2", asked)
	}
	seen := map[int]bool{}
	for _, id := range all {
		if seen[id] {
			t.Errorf("COMID %d asked for twice", id)
		}
		seen[id] = true
	}
}

func TestQueryMaxBatchURLIsShort(t *testing.T) {
	var urlLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		urlLen = len(r.URL.RequestURI())
		fmt.Fprint(w, `{"features":[]}`)
	}))
	defer srv.Close()
	c, _ := client(srv, 1<<20)
	ids := make([]int, maxBatchSize)
	for i := range ids {
		ids[i] = 9000000000 + i // ten digits, the longest in practice
	}
	if _, err := c.Query(ctx, Window14Day, ids); err != nil {
		t.Fatal(err)
	}
	if urlLen == 0 || urlLen >= 8<<10 {
		t.Errorf("full batch URL is %d bytes, want under 8 KB", urlLen)
	}
}

func TestQueryLargeCOMID(t *testing.T) {
	const big = 1 << 33
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"features":[{"attributes":{"feature_id":"%d"}}]}`, big)
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, []int{big})
	if err != nil || len(rows) != 1 || rows[0].COMID != big {
		t.Errorf("got %+v, %v", rows, err)
	}
}

func TestQueryBatchSizeLimits(t *testing.T) {
	if c := NewClient(nil); c.batch != DefaultBatchSize {
		t.Errorf("default batch = %d", c.batch)
	}
	if c := NewClient(&Options{BatchSize: 1 << 20}); c.batch != maxBatchSize {
		t.Errorf("capped batch = %d", c.batch)
	}
	if c := NewClient(&Options{BatchSize: -1}); c.batch != DefaultBatchSize {
		t.Errorf("negative batch = %d", c.batch)
	}
	if c := NewClient(nil); c.up.Base() != DefaultBaseURL {
		t.Errorf("base = %s", c.up.Base())
	}
}

func TestQueryBadArgs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("made a request") }))
	defer srv.Close()
	c, _ := client(srv, 0)
	for name, f := range map[string]func() error{
		"zero COMID":     func() error { _, err := c.Query(ctx, Window7Day, []int{1, 0}); return err },
		"negative COMID": func() error { _, err := c.Query(ctx, Window7Day, []int{-3}); return err },
		"bad window":     func() error { _, err := c.Query(ctx, Window(5), []int{1}); return err },
	} {
		var ae *Error
		if err := f(); !errors.As(err, &ae) || ae.Status != 0 {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestQueryServiceError(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		fmt.Fprint(w, fixture(t, "error.json")) // HTTP 200
	}))
	defer srv.Close()
	c, pauses := client(srv, 0)
	_, err := c.Query(ctx, Window7Day, []int{1})
	var (
		ae *Error
		se *ServiceError
	)
	if !errors.As(err, &ae) || !errors.As(err, &se) || ae.Op != "7day" || ae.Status != 200 {
		t.Fatalf("got %v", err)
	}
	if se.Code != 400 || se.Message != "Unable to complete operation." || !reflect.DeepEqual(se.Details, []string{"Invalid query parameters"}) {
		t.Errorf("service error = %+v", se)
	}
	if !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "Invalid query parameters") {
		t.Errorf("message = %q", err)
	}
	if hits != 1 || len(*pauses) != 0 {
		t.Errorf("a 400 was retried: %d requests", hits)
	}
}

func TestQueryExceededTransferLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"features":[`+rowFor(1)+`],"exceededTransferLimit":true}`)
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, []int{1, 2})
	var ae *Error
	if !errors.As(err, &ae) || rows != nil || !strings.Contains(err.Error(), "exceededTransferLimit") {
		t.Errorf("got %v, %v", rows, err)
	}
}

func TestQueryOneBatchFailsAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := askedFor(r)
		if slicesContain(ids, 3) {
			fmt.Fprint(w, fixture(t, "error.json"))
			return
		}
		fmt.Fprintf(w, `{"features":[%s]}`, rowFor(ids[0]))
	}))
	defer srv.Close()
	c, _ := client(srv, 1)
	rows, err := c.Query(ctx, Window7Day, []int{1, 2, 3})
	if err == nil || rows != nil {
		t.Errorf("got %v, %v; want no partial result", rows, err)
	}
}

func slicesContain(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestQueryNotRetried(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"400":               {400, "bad", "400"},
		"404":               {404, "none", "404"},
		"service error 400": {200, `{"error":{"code":400,"message":"bad query"}}`, "service error 400"},
		"decode":            {200, "{", "decoding response"},
		"exceeded":          {200, `{"features":[],"exceededTransferLimit":true}`, "exceededTransferLimit"},
	} {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		}))
		c, pauses := client(srv, 0)
		_, err := c.Query(ctx, Window14Day, []int{1})
		srv.Close()
		var ae *Error
		if !errors.As(err, &ae) || ae.Op != "14day" || !strings.Contains(err.Error(), tc.want) || hits != 1 || len(*pauses) != 0 {
			t.Errorf("%s: got %v after %d requests, pauses %v", name, err, hits, *pauses)
		}
	}
}

func TestQueryKeepsRowsWithoutUsableID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"features":[
			{"attributes":{"feature_id":"30","name":"ok"}},
			{"attributes":{"feature_id":"abc","name":"text","latest_flow":1.5}},
			{"attributes":{"feature_id":null,"name":"null"}},
			{"attributes":{"name":"missing"}},
			{"attributes":{"feature_id":"7.5","name":"fraction"}},
			{"attributes":{"feature_id":-4,"name":"negative"}},
			{"attributes":{"feature_id":"20","name":"ok2"}}]}`)
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	rows, err := c.Query(ctx, Window7Day, []int{20, 30})
	if err != nil || len(rows) != 7 {
		t.Fatalf("got %d rows, %v", len(rows), err)
	}
	var ids []int
	var names []string
	for _, r := range rows {
		ids = append(ids, r.COMID)
		names = append(names, r.Name)
	}
	if want := []int{0, 0, 0, 0, 0, 20, 30}; !reflect.DeepEqual(ids, want) {
		t.Errorf("COMIDs = %v, want %v (unusable first, order kept among them)", ids, want)
	}
	if want := []string{"text", "null", "missing", "fraction", "negative", "ok2", "ok"}; !reflect.DeepEqual(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if rows[0].LatestFlow != 1.5 || rows[0].Attributes["feature_id"] != "abc" {
		t.Errorf("first = %+v", rows[0])
	}
	if v, ok := rows[1].Attributes["feature_id"]; !ok || v != nil {
		t.Errorf("null feature_id not kept as returned: %v", rows[1].Attributes)
	}
	if _, ok := rows[2].Attributes["feature_id"]; ok {
		t.Error("missing feature_id appeared in Attributes")
	}
}

func TestQueryRetriesOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		first func(w http.ResponseWriter)
	}{
		"500": {func(w http.ResponseWriter) { http.Error(w, "oops", http.StatusInternalServerError) }},
		"service error 500": {func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"error":{"code":500,"message":"Unable to complete operation.","details":[]}}`)
		}},
		"connection closed": {func(w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		}},
		"503": {func(w http.ResponseWriter) { http.Error(w, "down", http.StatusServiceUnavailable) }},
		"502": {func(w http.ResponseWriter) { http.Error(w, "down", http.StatusBadGateway) }},
		"504": {func(w http.ResponseWriter) { http.Error(w, "down", http.StatusGatewayTimeout) }},
		"service error 503": {func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"error":{"code":503,"message":"Service unavailable","details":[]}}`)
		}},
	} {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			if hits == 1 {
				tc.first(w)
				return
			}
			fmt.Fprint(w, `{"features":[`+rowFor(1)+`]}`)
		}))
		c, pauses := client(srv, 0)
		rows, err := c.Query(ctx, Window7Day, []int{1})
		srv.Close()
		if err != nil || len(rows) != 1 || hits != 2 || !reflect.DeepEqual(*pauses, []time.Duration{retryPause}) {
			t.Errorf("%s: got %v, %v after %d requests, pauses %v", name, rows, err, hits, *pauses)
		}
	}
}

func TestQueryRetryGivesUpAfterOne(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	_, err := c.Query(ctx, Window7Day, []int{1})
	var ae *Error
	if !errors.As(err, &ae) || ae.Status != 503 || hits != 2 {
		t.Errorf("got %v after %d requests, want 503 after 2", err, hits)
	}
}

// timeoutOnce is a transport whose first request fails with a timeout.
type timeoutOnce struct {
	next http.RoundTripper
	n    int
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func (t *timeoutOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.n++; t.n == 1 {
		return nil, timeoutErr{}
	}
	return t.next.RoundTrip(r)
}

func TestQueryRetriesTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"features":[`+rowFor(1)+`]}`)
	}))
	defer srv.Close()
	tr := &timeoutOnce{next: http.DefaultTransport}
	c := NewClient(&Options{BaseURL: srv.URL, HTTPClient: &http.Client{Transport: tr}})
	c.pause = func(context.Context, time.Duration) error { return nil }
	rows, err := c.Query(ctx, Window7Day, []int{1})
	if err != nil || len(rows) != 1 || tr.n != 2 {
		t.Errorf("got %v, %v after %d requests", rows, err, tr.n)
	}
}

func TestQueryRetryPauseCanceled(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c, _ := client(srv, 0)
	c.pause = func(context.Context, time.Duration) error { return context.Canceled }
	_, err := c.Query(ctx, Window7Day, []int{1})
	var ae *Error
	if !errors.As(err, &ae) || ae.Status != 503 || hits != 1 {
		t.Errorf("got %v after %d requests", err, hits)
	}
}

func TestWindowString(t *testing.T) {
	if Window7Day.String() != "7day" || Window14Day.String() != "14day" || Window(9).String() != "Window(9)" {
		t.Error("Window.String")
	}
}
