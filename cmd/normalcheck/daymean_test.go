package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var daymeanNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// quarterHours returns a reading every 15 minutes from start to daymeanNow;
// value picks each one's flow.
func quarterHours(series string, start time.Time, value func(time.Time) float64) []fakeReading {
	var out []fakeReading
	for tm := start; !tm.After(daymeanNow); tm = tm.Add(15 * time.Minute) {
		out = append(out, fakeReading{series, tm, value(tm)})
	}
	return out
}

// daymeanFake serves two gauges with the stdValues percentiles every day
// (edges 10, 20, 30, 50, 70, 80). Gauge 1 sits at 40 (26-75) all day except
// 16 readings of local 8 Dec at 75 (91-95): the day's mean stays 26-75, so 16
// readings are two bands off. Gauge 2 is steady. Gauge 3 has no normals.
func daymeanFake(t *testing.T) *fakeUSGS {
	t.Helper()
	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	spike := func(tm time.Time) float64 {
		// Local 8 Dec 12:00 to 16:00 eastern is 17:00 to 21:00 UTC.
		if tm.After(time.Date(2026, 12, 8, 16, 59, 0, 0, time.UTC)) && tm.Before(time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)) {
			return 75
		}
		return 40
	}
	steady := func(time.Time) float64 { return 40 }
	f := &fakeUSGS{
		Normals: map[string][]string{
			"11111111": {normalsPage("11111111", "", fakeSeries{Stat: "Mean", ID: "m", Samples: 30, Values: stdValues})},
			"22222222": {normalsPage("22222222", "", fakeSeries{Stat: "Mean", ID: "m", Samples: 30, Values: stdValues})},
		},
		Locations: map[string]string{
			"11111111": locationJSON("GAUGE ONE", "10", "EST", "Y", -84, 34),
			"22222222": locationJSON("GAUGE TWO", "20", "", "", -84, 34),
			"33333333": locationJSON("GAUGE THREE", "30", "EST", "Y", -84, 34),
		},
		Readings: map[string][]fakeReading{
			"11111111": quarterHours("main", start, spike),
			"22222222": quarterHours("main", start, steady),
			"33333333": quarterHours("main", start, steady),
		},
	}
	// A short second series at gauge 1 must be ignored.
	f.Readings["11111111"] = append(f.Readings["11111111"], fakeReading{"minor", time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), 5000})
	return f
}

func TestDaymean(t *testing.T) {
	srv := daymeanFake(t).start(t)
	cfg := daymeanConfig{
		common: common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return daymeanNow }},
		Sites:  []site{{"11111111", "tailwater"}, {"22222222", "tailwater"}, {"33333333", "mid"}},
		Days:   2,
	}
	rep, err := daymean(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.BySite) != 3 {
		t.Fatalf("%d sites", len(rep.BySite))
	}

	one := rep.BySite[0]
	if one.TimeZone != "America/New_York" || one.ZoneNote != "" || one.Name != "GAUGE ONE" {
		t.Errorf("zone %q note %q name %q", one.TimeZone, one.ZoneNote, one.Name)
	}
	// The window covers local 6 to 10 Dec; 6 and 10 Dec are partial, so the
	// last two full days are 8 and 9 Dec.
	if len(one.Days) != 2 || one.Days[0].Date != "2026-12-08" || one.Days[1].Date != "2026-12-09" {
		t.Fatalf("days = %+v", one.Days)
	}
	d := one.Days[0]
	if d.Readings != 96 || d.Band != "26-75" || d.Coarse || d.Compared != 96 || d.Different != 16 || d.Far != 16 {
		t.Errorf("8 Dec = %+v", d)
	}
	if one.Totals.Readings != 192 || one.Totals.Different != 16 || one.Totals.Far != 16 {
		t.Errorf("totals = %+v", one.Totals)
	}
	if got := one.Totals.DifferentShare; got < 0.083 || got > 0.084 {
		t.Errorf("different share %g, want 1/12", got)
	}
	if one.Worst == nil || one.Worst.Date != "2026-12-08" {
		t.Errorf("worst = %+v", one.Worst)
	}
	if one.Series != "main" {
		t.Errorf("series %q", one.Series)
	}

	// No zone given: UTC, and it says so.
	two := rep.BySite[1]
	if two.TimeZone != "UTC" || !strings.Contains(two.ZoneNote, "days are UTC") {
		t.Errorf("zone %q note %q", two.TimeZone, two.ZoneNote)
	}
	if two.Totals.Different != 0 || two.Totals.Readings != 192 || two.Worst == nil || two.Worst.Different != 0 {
		t.Errorf("steady gauge: %+v", two.Totals)
	}

	three := rep.BySite[2]
	if three.Note != "no normals" || len(three.Days) != 0 {
		t.Errorf("no-normals gauge: %+v", three)
	}

	if len(rep.ByLabel) != 2 || rep.ByLabel[0].Label != "tailwater" || rep.ByLabel[0].Sites != 2 {
		t.Fatalf("labels = %+v", rep.ByLabel)
	}
	tw := rep.ByLabel[0]
	if tw.Totals.Readings != 384 || tw.Totals.Different != 16 || tw.WorstSite != "11111111" || tw.Worst.Date != "2026-12-08" {
		t.Errorf("tailwater = %+v", tw)
	}
	if rep.ByLabel[1].Totals.Readings != 0 {
		t.Errorf("mid = %+v", rep.ByLabel[1])
	}

	var sb strings.Builder
	printDaymean(&sb, rep)
	for _, want := range []string{"By label", "tailwater", "11111111 2026-12-08 (16 of 96 off)", "days are UTC", "no normals", "8.3%"} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("text output lacks %q:\n%s", want, sb.String())
		}
	}
}

func TestScoreDayCoarse(t *testing.T) {
	// With p5 missing, readings at or below p10 are coarse and left out, as
	// are all of a day whose mean is coarse.
	pct := fullDay()
	pct.Has[0] = false
	r, ok := scoreDay("2026-01-01", []float64{15, 40, 40, 60}, pct)
	if !ok || r.Band != "26-75" || r.Coarse || r.CoarseReadings != 1 || r.Compared != 3 || r.Different != 1 || r.Far != 0 {
		t.Errorf("got %+v", r)
	}
	r, _ = scoreDay("2026-01-01", []float64{5, 15, 18}, pct)
	if !r.Coarse || r.Compared != 0 || r.CoarseReadings != 3 {
		t.Errorf("coarse mean: %+v", r)
	}
	if _, ok := scoreDay("2026-01-01", []float64{1}, dayPct{}); ok {
		t.Error("day without percentiles scored")
	}
}

func TestDaymeanJSONShape(t *testing.T) {
	srv := daymeanFake(t).start(t)
	setNow(t, daymeanNow)
	var out, errb strings.Builder
	dir := t.TempDir()
	path := dir + "/sites.txt"
	writeTestFile(t, path, "11111111 tailwater # one\n")
	code := run([]string{"daymean", "-json", "-days", "2", "-sites", path, "-usgs-url", srv.URL, "-stats-url", srv.URL}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var rep struct {
		DaysAsked int `json:"days_requested"`
		ByLabel   []struct {
			Label  string `json:"label"`
			Totals struct {
				Readings       int     `json:"readings"`
				DifferentShare float64 `json:"different_share"`
			} `json:"totals"`
		} `json:"by_label"`
		BySite []struct {
			Site     string `json:"site"`
			TimeZone string `json:"time_zone"`
			Days     []struct {
				Date string `json:"date"`
				Band string `json:"band"`
			} `json:"days"`
			Worst struct {
				Date string `json:"date"`
			} `json:"worst_day"`
		} `json:"by_site"`
	}
	if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if rep.DaysAsked != 2 || len(rep.ByLabel) != 1 || rep.ByLabel[0].Totals.Readings == 0 || len(rep.BySite) != 1 ||
		rep.BySite[0].Site != "11111111" || rep.BySite[0].TimeZone == "" || len(rep.BySite[0].Days) == 0 || rep.BySite[0].Worst.Date == "" {
		t.Errorf("unexpected shape: %s", out.String())
	}
}

func TestHistoryRetriedOn429(t *testing.T) {
	f := daymeanFake(t)
	f.RateLimit429 = 2
	srv := f.start(t)
	e := newEnv(common{USGSURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond})
	vals, err := e.history(context.Background(), "22222222", daymeanNow.AddDate(0, 0, -1), daymeanNow)
	if err != nil || len(vals) == 0 {
		t.Fatalf("got %d values, %v", len(vals), err)
	}
	if f.Calls.Load() != 3 {
		t.Errorf("%d calls, want 3", f.Calls.Load())
	}
}

func TestHistoryRateLimitTrips(t *testing.T) {
	f := &fakeUSGS{RateLimit429: 1 << 30}
	srv := f.start(t)
	e := newEnv(common{USGSURL: srv.URL, HTTP: srv.Client(), Backoff: time.Millisecond})
	if _, err := e.history(context.Background(), "1", daymeanNow.AddDate(0, 0, -1), daymeanNow); err == nil || e.limited() == nil {
		t.Fatalf("err %v, limited %v", err, e.limited())
	}
	calls := f.Calls.Load()
	if _, err := e.Location(context.Background(), "2"); err == nil || f.Calls.Load() != calls {
		t.Errorf("after trip: err %v, %d new calls", err, f.Calls.Load()-calls)
	}
}

func TestDaymeanNotesKept(t *testing.T) {
	// A failed location lookup and a missing percentile record both show.
	f := &fakeUSGS{}
	srv := f.start(t)
	e := newEnv(common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return daymeanNow }})
	r := daymeanSite(context.Background(), e, site{"11111111", ""}, 2)
	if !strings.Contains(r.Note, "no such site") || !strings.Contains(r.Note, "; no normals") {
		t.Errorf("note = %q", r.Note)
	}
}

func TestDaymeanDropsTodayAtNight(t *testing.T) {
	// 21:30 eastern on 10 Dec: today has 86 readings, over the minimum, but
	// is still partial and must not be scored.
	now := time.Date(2026, 12, 11, 2, 30, 0, 0, time.UTC)
	var rs []fakeReading
	for tm := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC); !tm.After(now); tm = tm.Add(15 * time.Minute) {
		rs = append(rs, fakeReading{"main", tm, 40})
	}
	f := daymeanFake(t)
	f.Readings["11111111"] = rs
	srv := f.start(t)
	e := newEnv(common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return now }})
	r := daymeanSite(context.Background(), e, site{"11111111", ""}, 3)
	if len(r.Days) != 3 || r.Days[0].Date != "2026-12-07" || r.Days[2].Date != "2026-12-09" {
		t.Errorf("days = %+v", r.Days)
	}
}

func TestDaymeanMergesSeries(t *testing.T) {
	// The series ID changes at 8 Dec 12:15 UTC; neither has the whole of 8 Dec.
	f := daymeanFake(t)
	var rs []fakeReading
	for _, v := range f.Readings["22222222"] {
		series := "old"
		if v.Time.After(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)) {
			series = "new"
		}
		rs = append(rs, fakeReading{series, v.Time, v.Value})
	}
	f.Readings["22222222"] = rs
	srv := f.start(t)
	e := newEnv(common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return daymeanNow }})
	r := daymeanSite(context.Background(), e, site{"22222222", ""}, 2)
	if r.SeriesCount != 2 || len(r.Days) != 2 || r.Days[0].Readings != 96 {
		t.Errorf("series %d, days %+v", r.SeriesCount, r.Days)
	}
	if !strings.Contains(siteNote(r), "2 series merged") {
		t.Errorf("note %q", siteNote(r))
	}
	// A second series that only repeats a timestamp does not count.
	one := daymeanSite(context.Background(), e, site{"11111111", ""}, 2)
	if one.SeriesCount != 1 {
		t.Errorf("series count %d", one.SeriesCount)
	}
}
