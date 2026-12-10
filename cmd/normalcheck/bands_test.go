package main

import "testing"

func fullDay() dayPct {
	d := dayPct{Samples: 30}
	for i, v := range []float64{10, 20, 30, 50, 70, 80} {
		d.Edges[i], d.Has[i] = v, true
	}
	return d
}

func TestBandEdges(t *testing.T) {
	d := fullDay()
	tests := []struct {
		v    float64
		want int
	}{
		{0, 0}, {10, 0}, {10.01, 1}, {20, 1}, {20.5, 2}, {30, 2}, {30.1, 3},
		{50, 3}, {50.1, 4}, {70, 4}, {70.1, 5}, {80, 5}, {80.1, 6}, {1e9, 6},
	}
	for _, tt := range tests {
		got, coarse, ok := d.band(tt.v)
		if !ok || coarse || got != tt.want {
			t.Errorf("band(%g) = %d coarse=%v ok=%v, want %d clear", tt.v, got, coarse, ok, tt.want)
		}
	}
	if !d.complete() {
		t.Error("full day not complete")
	}
}

func TestBandCoarse(t *testing.T) {
	// Without p5 the two lowest bands merge: a value at or below p10 can't be
	// told apart. Without p95 the two highest do.
	d := fullDay()
	d.Has[0] = false
	d.Has[5] = false
	if d.complete() {
		t.Error("day missing edges is complete")
	}
	tests := []struct {
		v      float64
		want   int
		coarse bool
	}{
		{5, 1, true},   // <=p10: "<=5" or "6-10"
		{20, 1, true},  // same
		{25, 2, false}, // above p10, up to p25: clear
		{60, 4, false}, // clear
		{75, 6, true},  // above p90 with p95 missing: "91-95" or ">95"
		{1e6, 6, true}, // above every edge
	}
	for _, tt := range tests {
		got, coarse, ok := d.band(tt.v)
		if !ok || got != tt.want || coarse != tt.coarse {
			t.Errorf("band(%g) = %d coarse=%v ok=%v, want %d coarse=%v", tt.v, got, coarse, ok, tt.want, tt.coarse)
		}
	}
	// A value in the top band is clear while p95 is there.
	d = fullDay()
	d.Has[4] = false // p90 missing
	if got, coarse, _ := d.band(75); got != 5 || !coarse {
		// <=p95 with p90 missing: "76-90" or "91-95"
		t.Errorf("band(75) = %d coarse=%v, want 5 coarse", got, coarse)
	}
	if got, coarse, _ := d.band(90); got != 6 || coarse {
		t.Errorf("band(90) = %d coarse=%v, want 6 clear", got, coarse)
	}
}

func TestBandNoEdges(t *testing.T) {
	if _, _, ok := (dayPct{}).band(5); ok {
		t.Error("a day with no edges can be banded")
	}
}

func TestBandDistance(t *testing.T) {
	if bandDistance(1, 4) != 3 || bandDistance(4, 1) != 3 || bandDistance(2, 2) != 0 {
		t.Error("bandDistance wrong")
	}
}

func TestMedianInt(t *testing.T) {
	tests := []struct {
		in   []int
		want int
	}{{nil, 0}, {[]int{5}, 5}, {[]int{3, 1, 2}, 2}, {[]int{4, 1, 2, 9}, 3}}
	for _, tt := range tests {
		if got := medianInt(tt.in); got != tt.want {
			t.Errorf("medianInt(%v) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestNewDayPct(t *testing.T) {
	// Values map by their percentile, not position; nan, null and strings
	// that aren't numbers are missing; the median isn't an edge.
	pcts := []any{"95", "5", "50", "10", "25", "75", "90"}
	vals := []any{"nan", "1.5", "9", nil, "3", float64(7), "6"}
	d := newDayPct(pcts, vals, 12)
	want := [6]float64{1.5, 0, 3, 7, 6, 0}
	wantHas := [6]bool{true, false, true, true, true, false}
	if d.Edges != want || d.Has != wantHas || d.Samples != 12 {
		t.Errorf("got %+v", d)
	}
}
