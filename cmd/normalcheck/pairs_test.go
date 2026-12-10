package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stevenosloan/tributary-utils/gauges"
)

// fakeFinder answers Find from canned results keyed by the query latitude.
type fakeFinder struct {
	res   map[float64]*gauges.Result
	err   error
	calls atomic.Int32
	caps  []float64
}

func (f *fakeFinder) Find(ctx context.Context, lat, lon, km float64) (*gauges.Result, error) {
	f.calls.Add(1)
	f.caps = append(f.caps, km)
	if f.err != nil {
		return nil, f.err
	}
	return f.res[lat], nil
}

func g(site string, dir gauges.Direction, km float64) gauges.Gauge {
	return gauges.Gauge{SiteNo: site, ID: "USGS-" + site, Direction: dir, NetworkKm: km, Mainstem: km >= 0}
}

var pairsNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// pairsFake has upstream gauge U (11111111, lat 34.1) at 40 every day from 1
// to 10 Nov 2026, and downstream gauge D (22222222) at the values below. All
// days have the stdValues percentiles (edges 10, 20, 30, 50, 70, 80), except
// that D lacks p5 on 10 Nov.
func pairsFake(t *testing.T) (*fakeUSGS, *fakeFinder) {
	t.Helper()
	dvals := []string{"40", "40", "40", "60", "60", "75", "5", "40", "40", "15"}
	var up, down []fakeDaily
	for i, v := range dvals {
		date := fmt.Sprintf("2026-11-%02d", i+1)
		up = append(up, fakeDaily{"s", date, "40"})
		down = append(down, fakeDaily{"s", date, v})
	}
	up = append(up, fakeDaily{"s", "2026-11-12", "40"})     // D has no value
	down = append(down, fakeDaily{"s", "2026-11-11", "40"}) // U has no value
	down = append(down, fakeDaily{"s", "2021-01-01", "40"}) // before the window
	up = append(up, fakeDaily{"s", "2021-01-01", "40"})
	std := func(site string, days map[string]string) []string {
		return []string{normalsPage(site, "", fakeSeries{Stat: "Mean", ID: "m", Samples: 30, Values: stdValues, Days: days})}
	}
	f := &fakeUSGS{
		Normals: map[string][]string{
			"11111111": std("11111111", nil),
			"22222222": std("22222222", map[string]string{"11-10": `["nan","20","30","40","50","70","80"]`}),
			"33333333": std("33333333", map[string]string{"11-10": `["nan","20","30","40","50","70","80"]`}),
			"44444444": std("44444444", nil),
		},
		Locations: map[string]string{
			"11111111": locationJSON("UP", "100", "EST", "Y", -84, 34.1),
			"22222222": locationJSON("DOWN", "250", "EST", "Y", -84, 34.2),
			"33333333": locationJSON("TRIB", "30", "EST", "Y", -84, 34.3),
			"44444444": locationJSON("NOAREA", "", "EST", "Y", -84, 34.4),
			"55555555": locationJSON("LOST", "10", "EST", "Y", -84, 34.5),
		},
		Daily: map[string][]fakeDaily{"11111111": up, "22222222": down, "33333333": down, "44444444": down},
		Hits: map[string]*atomic.Int32{
			"location/11111111": {}, "normals/11111111": {}, "daily/11111111": {},
		},
	}
	ff := &fakeFinder{res: map[float64]*gauges.Result{
		34.1: {Gauges: []gauges.Gauge{
			g("22222222", gauges.Downstream, 12.5),
			g("33333333", gauges.Downstream, -1),
			g("99999999", gauges.Upstream, 3),
			g("44444444", gauges.Upstream, 7),
		}},
	}}
	return f, ff
}

func TestPairs(t *testing.T) {
	f, ff := pairsFake(t)
	srv := f.start(t)
	cfg := pairsConfig{
		common: common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Finder: ff, Now: func() time.Time { return pairsNow }},
		Years:  5,
		Pairs: []pair{
			{"11111111", "33333333", "a"}, // not on the mainstem path
			{"11111111", "55555555", "b"}, // no data at all for the second gauge
			{"11111111", "22222222", "a"}, // distance known: sorts first in a
			{"11111111", "44444444", "b"}, // upstream of the gauge, no area
			{"11111111", "66666666", "c"}, // unknown location
			{"11111111", "99999999", "b"}, // in the result, but upstream
		},
	}
	rep, err := pairs(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.From != "2021-12-10" || rep.To != "2026-12-10" || rep.Years != 5 {
		t.Errorf("window %s to %s", rep.From, rep.To)
	}
	if len(rep.Pairs) != 6 {
		t.Fatalf("%d pairs", len(rep.Pairs))
	}
	// Sorted by label, then known distance before unknown.
	order := []string{}
	for _, p := range rep.Pairs {
		order = append(order, p.Label+":"+p.Down)
	}
	if got := strings.Join(order, " "); !strings.HasPrefix(got, "a:22222222 a:33333333 b:") || !strings.HasSuffix(got, "c:66666666") {
		t.Errorf("order = %s", got)
	}

	p := rep.Pairs[0]
	if p.Up != "11111111" || p.Down != "22222222" || p.UpName != "UP" {
		t.Fatalf("first = %+v", p)
	}
	if p.DistanceKm == nil || *p.DistanceKm != 12.5 || p.DistanceNote != "" {
		t.Errorf("distance = %v %q", p.DistanceKm, p.DistanceNote)
	}
	if p.DARatio == nil || *p.DARatio != 2.5 {
		t.Errorf("DA ratio = %v", p.DARatio)
	}
	// 10 shared days; 10 Nov is coarse for D (p5 missing, value at p10).
	if p.Days != 10 || p.Coarse != 1 || p.N != 9 || p.Same != 5 || p.WithinOne != 7 {
		t.Errorf("counts = days %d coarse %d n %d same %d within %d", p.Days, p.Coarse, p.N, p.Same, p.WithinOne)
	}
	if p.SameShare < 0.555 || p.SameShare > 0.556 || p.WithinOneShare < 0.777 || p.WithinOneShare > 0.778 {
		t.Errorf("shares = %g %g", p.SameShare, p.WithinOneShare)
	}
	var want [7][7]int
	want[3][3], want[3][4], want[3][5], want[3][0] = 5, 2, 1, 1
	if p.Confusion != want {
		t.Errorf("confusion = %v", p.Confusion)
	}

	trib := rep.Pairs[1]
	if trib.Down != "33333333" || trib.DistanceKm != nil || !strings.Contains(trib.DistanceNote, "mainstem") || trib.N != 9 {
		t.Errorf("tributary = %+v", trib)
	}
	byDown := map[string]PairResult{}
	for _, r := range rep.Pairs {
		byDown[r.Down] = r
	}
	if r := byDown["44444444"]; r.DARatio != nil || r.UpDA == nil || r.DownDA != nil ||
		r.DistanceKm != nil || !strings.Contains(r.DistanceNote, "upstream") {
		t.Errorf("no-area pair = %+v", r)
	}
	if r := byDown["55555555"]; r.DistanceKm != nil || !strings.Contains(r.DistanceNote, "not found within 150 km") ||
		r.Note != "no normals for 55555555" {
		t.Errorf("lost pair = %+v", r)
	}
	if r := byDown["66666666"]; !strings.Contains(r.Error, "66666666") || r.N != 0 {
		t.Errorf("unknown-location pair = %+v", r)
	}

	// The upstream gauge is fetched and looked up once for all six pairs.
	for k, c := range f.Hits {
		if c.Load() != 1 {
			t.Errorf("%s fetched %d times", k, c.Load())
		}
	}
	if ff.calls.Load() != 1 || ff.caps[0] != 150 {
		t.Errorf("Find calls %d caps %v", ff.calls.Load(), ff.caps)
	}

	if len(rep.ByLabel) != 3 || rep.ByLabel[0].Label != "a" || rep.ByLabel[0].Pairs != 2 || rep.ByLabel[0].N != 18 {
		t.Errorf("labels = %+v", rep.ByLabel)
	}
	if s := rep.ByLabel[0].SameShare; s < 0.555 || s > 0.556 {
		t.Errorf("label same share %g", s)
	}

	var sb strings.Builder
	printPairs(&sb, rep)
	for _, w := range []string{"12.5", "2.50", "55.6%", "77.8%", "distance unknown: not on the mainstem path", "1 coarse days left out", "By label"} {
		if !strings.Contains(sb.String(), w) {
			t.Errorf("text output lacks %q:\n%s", w, sb.String())
		}
	}
}

func TestPairsJSONShape(t *testing.T) {
	f, ff := pairsFake(t)
	srv := f.start(t)
	rep, err := pairs(context.Background(), pairsConfig{
		common: common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Finder: ff, Now: func() time.Time { return pairsNow }},
		Years:  5, Pairs: []pair{{"11111111", "22222222", "a"}, {"11111111", "44444444", "a"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Years int      `json:"years"`
		Bands []string `json:"bands"`
		Pairs []struct {
			Up        string     `json:"upstream"`
			Down      string     `json:"downstream"`
			DistKm    *float64   `json:"distance_km"`
			DARatio   *float64   `json:"drainage_area_ratio"`
			N         int        `json:"n"`
			Confusion [][]int    `json:"confusion"`
			Note      string     `json:"distance_note"`
			SameShare float64    `json:"same_share"`
			DownDA    *float64   `json:"downstream_drainage_area_mi2"`
			Extra     [][]string `json:"-"`
		} `json:"pairs"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Years != 5 || len(got.Bands) != 7 || got.Bands[0] != "<=5" || got.Bands[6] != ">95" || len(got.Pairs) != 2 {
		t.Fatalf("shape: %s", b)
	}
	p := got.Pairs[0]
	if len(p.Confusion) != 7 || len(p.Confusion[0]) != 7 || p.Confusion[3][3] != 5 || p.DistKm == nil || *p.DistKm != 12.5 || p.N != 9 {
		t.Errorf("pair 0: %s", b)
	}
	// Unknown values are null, not zero.
	if q := got.Pairs[1]; q.DistKm != nil || q.DARatio != nil || q.DownDA != nil || q.Note == "" {
		t.Errorf("pair 1: %+v", q)
	}
}

func TestRiverDistance(t *testing.T) {
	up := &Location{Lat: 34.1, Lon: -84}
	tests := []struct {
		name string
		ff   *fakeFinder
		loc  *Location
		down string
		km   float64 // -1 for unknown
		note string
	}{
		{"found", &fakeFinder{res: map[float64]*gauges.Result{34.1: {Gauges: []gauges.Gauge{g("2", gauges.Downstream, 0)}}}}, up, "2", 0, ""},
		{"tributary", &fakeFinder{res: map[float64]*gauges.Result{34.1: {Gauges: []gauges.Gauge{g("2", gauges.Downstream, -1)}}}}, up, "2", -1, "mainstem"},
		{"not found", &fakeFinder{res: map[float64]*gauges.Result{34.1: {Gauges: []gauges.Gauge{g("3", gauges.Downstream, 5)}}}}, up, "2", -1, "not found within 150 km"},
		{"upstream gauge", &fakeFinder{res: map[float64]*gauges.Result{34.1: {Gauges: []gauges.Gauge{g("2", gauges.Upstream, 5)}}}}, up, "2", -1, "upstream of the upstream gauge"},
		{"NLDI error", &fakeFinder{err: errors.New("slow")}, up, "2", -1, "NLDI: slow"},
		{"no coordinates", &fakeFinder{}, &Location{}, "2", -1, "no coordinates"},
	}
	for _, tt := range tests {
		e := newEnv(common{Finder: tt.ff})
		km, note := riverDistance(context.Background(), e, pair{Up: "1", Down: tt.down}, tt.loc)
		switch {
		case tt.km < 0 && km != nil:
			t.Errorf("%s: distance %v, want unknown", tt.name, *km)
		case tt.km >= 0 && (km == nil || *km != tt.km):
			t.Errorf("%s: distance %v, want %v", tt.name, km, tt.km)
		}
		if !strings.Contains(note, tt.note) {
			t.Errorf("%s: note %q, want %q", tt.name, note, tt.note)
		}
	}
}

func TestDARatio(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	if r := daRatio(f(100), f(250)); r == nil || *r != 2.5 {
		t.Errorf("ratio = %v", r)
	}
	if r := daRatio(f(100), f(25)); r == nil || *r != 0.25 {
		t.Errorf("ratio = %v", r)
	}
	for _, c := range [][2]*float64{{nil, f(1)}, {f(1), nil}, {nil, nil}, {f(0), f(1)}} {
		if r := daRatio(c[0], c[1]); r != nil {
			t.Errorf("daRatio(%v, %v) = %v, want nil", c[0], c[1], *r)
		}
	}
}

func TestPairsMergedSeriesCounted(t *testing.T) {
	f, ff := pairsFake(t)
	// Upstream's series ID changed: "old" has 3 of the days, "s" the rest.
	var up []fakeDaily
	for _, d := range f.Daily["11111111"] {
		if d.Date <= "2026-11-03" && d.Date >= "2026-11-01" {
			d.Series = "old"
		}
		up = append(up, d)
	}
	up = append(up, fakeDaily{"old", "2026-11-20", "40"})
	f.Daily["11111111"] = up
	srv := f.start(t)
	rep, err := pairs(context.Background(), pairsConfig{
		common: common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Finder: ff, Now: func() time.Time { return pairsNow }},
		Years:  5, Pairs: []pair{{"11111111", "22222222", "a"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := rep.Pairs[0]
	if p.UpSeries != 2 || p.DownSeries != 1 || p.N != 9 {
		t.Errorf("series %d/%d, N %d", p.UpSeries, p.DownSeries, p.N)
	}
	var sb strings.Builder
	printPairs(&sb, rep)
	if !strings.Contains(sb.String(), "daily series merged (2 upstream, 1 downstream)") {
		t.Errorf("text lacks the series note:\n%s", sb.String())
	}
	b, _ := json.Marshal(rep)
	if !strings.Contains(string(b), `"upstream_series":2`) {
		t.Errorf("json: %s", b)
	}
}
