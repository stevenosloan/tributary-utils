package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRecordUpstreams serves NLDI, NWPS and the anomaly MapServer. Gauges
// 11111111 (comid 1001) and 22222222 (comid 1002) have reaches; 33333333 is
// unknown to NLDI. Layers answer only for comid 1001: 1002 is "normal".
type fakeRecordUpstreams struct {
	nldi, nwps, anomaly *httptest.Server
	mu                  sync.Mutex
	nldiHits            int
	wheres              map[string]string // layer -> where clause
	anomalyBody         func(layer string) string
	nwpsFail            bool
}

func newFakeRecordUpstreams(t *testing.T) *fakeRecordUpstreams {
	t.Helper()
	anomalyRetryPause = 0
	f := &fakeRecordUpstreams{wheres: map[string]string{}}
	f.anomalyBody = func(layer string) string {
		avg := "average_flow_7day"
		if layer == "1" {
			avg = "average_flow_14day"
		}
		return fmt.Sprintf(`{"features":[{"attributes":{"feature_id":"1001","name":"Reach 1001",`+
			`"reference_time":"2026-12-10 00:00:00 UTC","update_time":"2026-12-10 00:50:06 UTC",%q:14.5,"latest_flow":717.2}}]}`, avg)
	}
	comids := map[string]int{"11111111": 1001, "22222222": 1002}
	f.nldi = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.nldiHits++
		f.mu.Unlock()
		no := strings.TrimPrefix(r.URL.Path, "/nwissite/USGS-")
		id, ok := comids[no]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"features":[{"properties":{"comid":%d,"name":"Gauge %s"}}]}`, id, no)
	}))
	f.nwps = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id int
		f.mu.Lock()
		fail := f.nwpsFail
		f.mu.Unlock()
		if _, err := fmt.Sscanf(r.URL.Path, "/reaches/%d/streamflow", &id); err != nil || fail {
			http.Error(w, `{"code":14,"message":"Data unavailable"}`, http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, `{"reach":{"reachId":"%d","name":"Reach %d"},"analysisAssimilation":{"series":{"referenceTime":"2026-12-10T06:00:00Z","units":"ft³/s","data":[`+
			`{"validTime":"2026-12-10T05:00:00Z","flow":10.5},{"validTime":"2026-12-10T06:00:00Z","flow":11}]}}}`, id, id)
	}))
	f.anomaly = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		layer := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[0]
		if !strings.HasSuffix(r.URL.Path, "/query") {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.wheres[layer] = r.URL.Query().Get("where")
		body := f.anomalyBody(layer)
		f.mu.Unlock()
		fmt.Fprint(w, body)
	}))
	t.Cleanup(func() { f.nldi.Close(); f.nwps.Close(); f.anomaly.Close() })
	return f
}

func (f *fakeRecordUpstreams) config(dir string, nos ...string) recordConfig {
	cfg := recordConfig{Dir: dir, NLDIURL: f.nldi.URL, NWPSURL: f.nwps.URL, AnomalyURL: f.anomaly.URL,
		Now: func() time.Time { return time.Date(2026, 12, 10, 6, 5, 0, 0, time.UTC) }}
	for _, n := range nos {
		cfg.Sites = append(cfg.Sites, site{No: n, Label: "lbl"})
	}
	return cfg
}

var ctx = context.Background()

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func TestRecord(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	dir := t.TempDir()
	var out bytes.Buffer
	if err := record(ctx, f.config(dir, "11111111", "22222222", "33333333"), &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"11111111", "2026-12-10T06:00:00Z (2 points)", "33333333       error: no COMID, skipped",
		"anomaly/7day", "anomaly/14day", "(1 rows, 1 absent)"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
	if strings.Count(s, "saved") != 4 {
		t.Errorf("want 4 saved:\n%s", s)
	}

	var a analysisFile
	readJSON(t, filepath.Join(dir, "nwm", "11111111", "20261210T0600Z.json"), &a)
	if a.COMID != 1001 || a.Reach != "Reach 1001" || a.Gauge != "Gauge 11111111" || len(a.Points) != 2 || a.Unit != "ft^3/s" {
		t.Errorf("analysis file: %+v", a)
	}

	// Both layers asked for exactly the two found COMIDs, quoted.
	for _, layer := range []string{"0", "1"} {
		if got, want := f.wheres[layer], "feature_id IN ('1001','1002')"; got != want {
			t.Errorf("layer %s where = %q, want %q", layer, got, want)
		}
	}
	var an anomalyFile
	readJSON(t, filepath.Join(dir, "anomaly", "14day", "2026-12-10.json"), &an)
	if an.Layer != "14day" || len(an.Rows) != 1 || an.Rows[0]["average_flow_14day"] != 14.5 {
		t.Errorf("anomaly file: %+v", an)
	}
	if len(an.Absent) != 1 || an.Absent[0] != 1002 || len(an.Requested) != 2 {
		t.Errorf("absent %v requested %v", an.Absent, an.Requested)
	}
	if an.UpdateTime == nil || an.UpdateTime.Format(time.RFC3339) != "2026-12-10T00:50:06Z" ||
		an.FetchedAt.Format(time.RFC3339) != "2026-12-10T06:05:00Z" {
		t.Errorf("times: update %v fetched %v", an.UpdateTime, an.FetchedAt)
	}

	// Second run: COMIDs come from sites.json (only the unknown gauge asks
	// NLDI again) and nothing new is written.
	before := f.nldiHits
	mtimes := fileTimes(t, dir)
	out.Reset()
	if err := record(ctx, f.config(dir, "11111111", "22222222"), &out); err != nil {
		t.Fatal(err)
	}
	if f.nldiHits != before {
		t.Errorf("NLDI asked again: %d -> %d", before, f.nldiHits)
	}
	if strings.Count(out.String(), "already had") != 4 || strings.Contains(out.String(), "saved") {
		t.Errorf("second run:\n%s", out.String())
	}
	if after := fileTimes(t, dir); fmt.Sprint(after) != fmt.Sprint(mtimes) {
		t.Errorf("files changed on second run:\n%v\n%v", mtimes, after)
	}
}

// fileTimes lists every file under dir with its mod time; it also fails on
// leftover temp files.
func fileTimes(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if strings.HasPrefix(info.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", p)
		}
		out = append(out, p+" "+info.ModTime().String())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRecordAnomalyErrorIn200(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	f.anomalyBody = func(string) string {
		return `{"error":{"code":400,"message":"Unable to complete operation.","details":["bad where"]}}`
	}
	dir := t.TempDir()
	var out bytes.Buffer
	if err := record(ctx, f.config(dir, "11111111"), &out); err != nil {
		t.Fatalf("partial failure should not be an error: %v", err)
	}
	if !strings.Contains(out.String(), "anomaly/7day") || !strings.Contains(out.String(), "service error 400") {
		t.Errorf("output:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "anomaly")); err == nil {
		t.Error("anomaly dir written despite error")
	}
	if _, err := os.Stat(filepath.Join(dir, "nwm", "11111111", "20261210T0600Z.json")); err != nil {
		t.Errorf("NWM not saved: %v", err)
	}
}

func TestRecordAnomalyRetriesOnce(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	good := f.anomalyBody
	calls := map[string]int{}
	f.anomalyBody = func(layer string) string { // called with f.mu held
		calls[layer]++
		if calls[layer] == 1 {
			return `{"error":{"code":500,"message":"boom"}}`
		}
		return good(layer)
	}
	var out bytes.Buffer
	if err := record(ctx, f.config(t.TempDir(), "11111111"), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "saved") != 3 {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRecordAnomalyOddResponses(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	f.anomalyBody = func(string) string {
		return `{"exceededTransferLimit":true,"features":[]}`
	}
	var out bytes.Buffer
	_ = record(ctx, f.config(t.TempDir(), "11111111"), &out)
	if !strings.Contains(out.String(), "exceededTransferLimit") {
		t.Errorf("output:\n%s", out.String())
	}

	// Mixed reference times are saved under the newest, with a note.
	f.anomalyBody = func(string) string {
		return `{"features":[{"attributes":{"feature_id":"1001","reference_time":"2026-12-09 00:00:00 UTC"}},` +
			`{"attributes":{"feature_id":"1002","reference_time":"2026-12-10 00:00:00 UTC"}}]}`
	}
	dir := t.TempDir()
	out.Reset()
	if err := record(ctx, f.config(dir, "11111111", "22222222"), &out); err != nil {
		t.Fatal(err)
	}
	var an anomalyFile
	readJSON(t, filepath.Join(dir, "anomaly", "7day", "2026-12-10.json"), &an)
	if !strings.Contains(an.Note, "2 different reference times") || len(an.Absent) != 0 {
		t.Errorf("note %q absent %v", an.Note, an.Absent)
	}

}

func TestRecordAllFailed(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	f.nwpsFail = true
	f.anomalyBody = func(string) string { return `{"error":{"code":500,"message":"down"}}` }
	dir := t.TempDir()
	var out bytes.Buffer
	if err := record(ctx, f.config(dir, "11111111", "22222222"), &out); err == nil {
		t.Errorf("want an error when everything failed:\n%s", out.String())
	}
	if strings.Count(out.String(), "error:") != 4 {
		t.Errorf("output:\n%s", out.String())
	}

	// Unknown gauges only: no COMIDs, so the layers fail too.
	out.Reset()
	if err := record(ctx, f.config(t.TempDir(), "33333333"), &out); err == nil {
		t.Errorf("want an error:\n%s", out.String())
	}
}

func TestRecordFlags(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	dir := t.TempDir()
	sites := filepath.Join(dir, "sites.txt")
	writeTestFile(t, sites, "11111111 a\n")
	var out, errb strings.Builder
	code := run([]string{"record", "-sites", sites, "-dir", filepath.Join(dir, "data"),
		"-nldi-url", f.nldi.URL, "-nwps-url", f.nwps.URL, "-anomaly-url", f.anomaly.URL}, &out, &errb)
	if code != 0 || strings.Count(out.String(), "saved") != 3 {
		t.Errorf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errb.String())
	}
	if code := run([]string{"record", "-sites", sites}, &out, &errb); code != 2 {
		t.Errorf("missing -dir: exit %d", code)
	}
	f.nwpsFail = true
	f.anomalyBody = func(string) string { return `{"error":{"code":500}}` }
	code = run([]string{"record", "-sites", sites, "-dir", filepath.Join(dir, "d2"),
		"-nldi-url", f.nldi.URL, "-nwps-url", f.nwps.URL, "-anomaly-url", f.anomaly.URL}, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "everything failed") {
		t.Errorf("exit %d stderr %q", code, errb.String())
	}
}

func TestRecordAnomalyNoRows(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	f.anomalyBody = func(string) string { return `{"features":[]}` }
	dir := t.TempDir()
	var out bytes.Buffer
	if err := record(ctx, f.config(dir, "11111111", "22222222"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "saved (0 rows, 2 absent)") {
		t.Errorf("output:\n%s", out.String())
	}
	var an anomalyFile
	readJSON(t, filepath.Join(dir, "anomaly", "7day", "2026-12-10.json"), &an)
	if an.ReferenceTime != nil || len(an.Rows) != 0 || len(an.Absent) != 2 || !strings.Contains(an.Note, "no rows; named by fetch date") {
		t.Errorf("file: %+v", an)
	}
}

func TestRecordAnomalyRequestedSetGrows(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	dir := t.TempDir()
	var out bytes.Buffer
	if err := record(ctx, f.config(dir, "11111111"), &out); err != nil {
		t.Fatal(err)
	}
	// Same set again: no anomaly request at all.
	f.mu.Lock()
	f.wheres = map[string]string{}
	f.mu.Unlock()
	out.Reset()
	if err := record(ctx, f.config(dir, "11111111"), &out); err != nil {
		t.Fatal(err)
	}
	if len(f.wheres) != 0 || strings.Count(out.String(), "already had") != 3 {
		t.Errorf("covered day asked again: %v\n%s", f.wheres, out.String())
	}
	// A new site: both layers are fetched again and merged.
	f.anomalyBody = func(layer string) string {
		return `{"features":[{"attributes":{"feature_id":"1002","reference_time":"2026-12-10 00:00:00 UTC"}},` +
			`{"attributes":{"feature_id":"1001","reference_time":"2026-12-10 00:00:00 UTC"}}]}`
	}
	out.Reset()
	if err := record(ctx, f.config(dir, "11111111", "22222222"), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "updated") != 2 || !strings.Contains(out.String(), "(+1 reaches)") || f.wheres["0"] != "feature_id IN ('1001','1002')" {
		t.Errorf("output:\n%s", out.String())
	}
	var an anomalyFile
	readJSON(t, filepath.Join(dir, "anomaly", "7day", "2026-12-10.json"), &an)
	// The old row is kept, only the new reach's row is added.
	if len(an.Rows) != 2 || an.Rows[0]["name"] != "Reach 1001" || an.Rows[1]["feature_id"] != "1002" ||
		len(an.Requested) != 2 || len(an.Absent) != 0 {
		t.Errorf("merged file: %+v", an)
	}
	fileTimes(t, dir) // no temp files
}

func TestRecordAnomalyRetryCancelled(t *testing.T) {
	f := newFakeRecordUpstreams(t)
	f.anomalyBody = func(string) string { return `{"error":{"code":500}}` }
	anomalyRetryPause = time.Hour
	t.Cleanup(func() { anomalyRetryPause = 0 })
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	var out bytes.Buffer
	_ = record(cctx, f.config(t.TempDir(), "11111111"), &out)
	if time.Since(start) > 5*time.Second || !strings.Contains(out.String(), "context deadline exceeded") {
		t.Errorf("retry pause ignored the context (%v):\n%s", time.Since(start), out.String())
	}
}
