package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func coverageFake() *fakeUSGS {
	return &fakeUSGS{
		Normals: map[string][]string{
			"11111111": {normalsPage("11111111", "",
				fakeSeries{Stat: "Mean", ID: "m", Samples: 40, Values: stdValues,
					Days: map[string]string{
						"01-01": `["nan","20","30","40","50","70","nan"]`,
						"01-02": `["10","20","30","40","50","70","null"]`,
					}},
				fakeSeries{Stat: "Max", ID: "x", Samples: 5, Values: stdValues})},
			"33333333": {normalsPage("33333333", "", fakeSeries{Stat: "Mean", ID: "m", Samples: 12, Values: stdValues})},
		},
		Locations: map[string]string{
			"11111111": locationJSON("ONE", "44.7", "EST", "Y", -84, 34),
			"22222222": locationJSON("TWO", "", "EST", "Y", -84, 34),
		},
	}
}

func TestCoverage(t *testing.T) {
	srv := coverageFake().start(t)
	rep, err := coverage(context.Background(), coverageConfig{
		common: common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client()},
		Sites:  []site{{"11111111", "a"}, {"22222222", "b"}, {"33333333", "a"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ByLabel) != 2 || rep.ByLabel[0].Label != "a" || len(rep.ByLabel[0].Sites) != 2 {
		t.Fatalf("labels = %+v", rep.ByLabel)
	}
	one := rep.ByLabel[0].Sites[0]
	if one.Name != "ONE" || one.DrainageAreaMi2 == nil || *one.DrainageAreaMi2 != 44.7 ||
		one.Series["Mean"] != 1 || one.Series["Max"] != 1 || one.Days != 366 ||
		one.MinYears != 40 || one.MedianYears != 40 || one.CoarseDays != 2 || one.Note != "" {
		t.Errorf("site one = %+v", one)
	}
	// No normals is a note, not an error; the location still shows.
	two := rep.ByLabel[1].Sites[0]
	if two.Note != "no normals" || two.Error != "" || two.Name != "TWO" || two.DrainageAreaMi2 != nil || two.Days != 0 {
		t.Errorf("site two = %+v", two)
	}
	// A failed location lookup is an error on the site; its normals still count.
	three := rep.ByLabel[0].Sites[1]
	if !strings.Contains(three.Error, "no such site") || three.MedianYears != 12 {
		t.Errorf("site three = %+v", three)
	}

	var sb strings.Builder
	printCoverage(&sb, rep)
	for _, w := range []string{"44.7", "Max 1, Mean 1", "no normals", "error: monitoring location: no such site"} {
		if !strings.Contains(sb.String(), w) {
			t.Errorf("text output lacks %q:\n%s", w, sb.String())
		}
	}
}

func TestCoverageJSONShape(t *testing.T) {
	srv := coverageFake().start(t)
	path := t.TempDir() + "/sites.txt"
	writeTestFile(t, path, "11111111 a\n22222222 b\n")
	var out, errb strings.Builder
	code := run([]string{"coverage", "-sites", path, "-json", "-usgs-url", srv.URL, "-stats-url", srv.URL}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var got struct {
		ByLabel []struct {
			Label string `json:"label"`
			Sites []struct {
				Site        string         `json:"site"`
				DA          *float64       `json:"drainage_area_mi2"`
				Series      map[string]int `json:"series"`
				MinYears    int            `json:"min_years"`
				MedianYears int            `json:"median_years"`
				CoarseDays  int            `json:"days_missing_p5_or_p95"`
				Note        string         `json:"note"`
			} `json:"sites"`
		} `json:"by_label"`
	}
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(got.ByLabel) != 2 {
		t.Fatalf("shape: %s", out.String())
	}
	s := got.ByLabel[0].Sites[0]
	if s.Site != "11111111" || s.DA == nil || s.Series["Mean"] != 1 || s.MinYears != 40 || s.MedianYears != 40 || s.CoarseDays != 2 {
		t.Errorf("site: %s", out.String())
	}
	if n := got.ByLabel[1].Sites[0]; n.Note != "no normals" || n.DA != nil {
		t.Errorf("no-normals site: %s", out.String())
	}
}

func TestCoveragePartialOnTimeout(t *testing.T) {
	f := coverageFake()
	f.Block = map[string]bool{"33333333": true}
	srv := f.start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	rep, err := coverage(ctx, coverageConfig{
		common: common{USGSURL: srv.URL, StatsURL: srv.URL, HTTP: srv.Client()},
		Sites:  []site{{"11111111", "a"}, {"33333333", "a"}},
	})
	if err == nil || !strings.Contains(err.Error(), "partial") || rep == nil {
		t.Fatalf("rep %v, err %v", rep, err)
	}
	ss := rep.ByLabel[0].Sites
	if ss[0].Days != 366 || ss[0].Error != "" {
		t.Errorf("finished site = %+v", ss[0])
	}
	if ss[1].Error != "timed out" || ss[1].Days != 0 {
		t.Errorf("unfinished site = %+v", ss[1])
	}
}

func TestRunPartialOnTimeout(t *testing.T) {
	f := coverageFake()
	f.Block = map[string]bool{"33333333": true}
	srv := f.start(t)
	path := t.TempDir() + "/sites.txt"
	writeTestFile(t, path, "11111111 a\n33333333 a\n")
	var out, errb strings.Builder
	code := run([]string{"coverage", "-sites", path, "-json", "-timeout", "300ms", "-usgs-url", srv.URL, "-stats-url", srv.URL}, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "partial") {
		t.Errorf("exit %d, stderr %q", code, errb.String())
	}
	if !strings.Contains(out.String(), `"timed out"`) || !strings.Contains(out.String(), `"11111111"`) {
		t.Errorf("stdout lacks the partial report: %s", out.String())
	}
}
