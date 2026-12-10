package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stevenosloan/tributary-utils/readings"
)

func TestSiteZone(t *testing.T) {
	// 2026-12-09T03:00Z is 22:00 on the 8th in the eastern zone; in July the
	// same clock time is the 9th in UTC and still the 8th at -4.
	winter := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	summer := time.Date(2026, 7, 9, 3, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		loc          *Location
		winter, summ string // local day of the instants above
		note         string // substring of the note; "" for none
	}{
		{"eastern with DST", &Location{TimeZoneAbbr: "EST", UsesDST: "Y"}, "2026-12-08", "2026-07-08", ""},
		{"central with DST", &Location{TimeZoneAbbr: "CST", UsesDST: "Y"}, "2026-12-08", "2026-07-08", ""},
		{"arizona, no DST", &Location{TimeZoneAbbr: "MST", UsesDST: "N"}, "2026-12-08", "2026-07-08", ""},
		{"hawaii", &Location{TimeZoneAbbr: "HST", UsesDST: "N"}, "2026-12-08", "2026-07-08", ""},
		{"no zone", &Location{}, "2026-12-09", "2026-07-09", "none given"},
		{"unknown zone", &Location{TimeZoneAbbr: "XYZ", UsesDST: "Y"}, "2026-12-09", "2026-07-09", "not recognised"},
		{"no DST flag", &Location{TimeZoneAbbr: "EST"}, "2026-12-09", "2026-07-09", "not recognised"},
		{"no location", nil, "2026-12-09", "2026-07-09", "no monitoring location"},
	}
	for _, tt := range tests {
		z, note := siteZone(tt.loc)
		if got := winter.In(z).Format("2006-01-02"); got != tt.winter {
			t.Errorf("%s: winter day %s, want %s", tt.name, got, tt.winter)
		}
		if got := summer.In(z).Format("2006-01-02"); got != tt.summ {
			t.Errorf("%s: summer day %s, want %s", tt.name, got, tt.summ)
		}
		if (tt.note == "") != (note == "") || !strings.Contains(note, tt.note) {
			t.Errorf("%s: note %q, want it to mention %q", tt.name, note, tt.note)
		}
		if tt.note != "" && z != time.UTC {
			t.Errorf("%s: zone %v, want UTC", tt.name, z)
		}
	}
}

func TestGroupByLocalDay(t *testing.T) {
	vals := []readings.Value{
		{Time: time.Date(2026, 12, 9, 4, 45, 0, 0, time.UTC), Value: 1},  // 23:45 on the 8th, eastern
		{Time: time.Date(2026, 12, 9, 5, 0, 0, 0, time.UTC), Value: 2},   // 00:00 on the 9th
		{Time: time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC), Value: 3},  // 18:00 on the 9th
		{Time: time.Date(2026, 12, 10, 4, 59, 0, 0, time.UTC), Value: 4}, // 23:59 on the 9th
	}
	est, _ := siteZone(&Location{TimeZoneAbbr: "EST", UsesDST: "Y"})
	got := groupByLocalDay(vals, est)
	if len(got) != 2 || len(got["2026-12-08"]) != 1 || len(got["2026-12-09"]) != 3 {
		t.Errorf("eastern: %v", got)
	}
	got = groupByLocalDay(vals, time.UTC)
	if len(got) != 2 || len(got["2026-12-09"]) != 3 || len(got["2026-12-10"]) != 1 {
		t.Errorf("UTC: %v", got)
	}
}

func TestMergeReadings(t *testing.T) {
	at := func(min int) time.Time { return time.Date(2026, 12, 1, 0, min, 0, 0, time.UTC) }
	vals := []readings.Value{
		{SeriesID: "new", Time: at(45), Value: 4}, {SeriesID: "old", Time: at(0), Value: 1},
		{SeriesID: "old", Time: at(15), Value: 2}, {SeriesID: "old", Time: at(30), Value: 3},
		{SeriesID: "new", Time: at(30), Value: 99}, // the larger series wins a shared time
		{SeriesID: "old", Time: at(5), Value: 7},
	}
	got, id, n := mergeReadings(vals)
	if id != "old" || n != 2 || len(got) != 5 {
		t.Fatalf("got %d values, main %q, %d series", len(got), id, n)
	}
	want := []float64{1, 7, 2, 3, 4}
	for i, w := range want {
		if got[i].Value != w {
			t.Errorf("value %d = %v, want %v (sorted by time)", i, got[i].Value, w)
		}
	}
	// A second series that only repeats timestamps contributes nothing.
	_, _, n = mergeReadings([]readings.Value{{SeriesID: "a", Time: at(0)}, {SeriesID: "a", Time: at(15)}, {SeriesID: "b", Time: at(0)}})
	if n != 1 {
		t.Errorf("contributing series = %d, want 1", n)
	}
	// A tie goes to the lower ID, so results don't depend on map order.
	if _, id, _ := mergeReadings([]readings.Value{{SeriesID: "b", Time: at(0)}, {SeriesID: "a", Time: at(15)}}); id != "a" {
		t.Errorf("tie chose %q", id)
	}
}
