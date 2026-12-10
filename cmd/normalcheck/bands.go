package main

import (
	"math"
	"sort"
	"strconv"
)

// bandLabels name the seven bands, NOAA's anomaly categories, from lowest to
// highest flow. The labels are percentile ranges; 26-75 is "normal".
var bandLabels = [7]string{"<=5", "6-10", "11-25", "26-75", "76-90", "91-95", ">95"}

// edgePercentiles are the percentiles that separate the bands: edge i is the
// upper limit of band i.
var edgePercentiles = [6]float64{5, 10, 25, 75, 90, 95}

// dayPct is the discharge percentiles USGS publishes for one day of the year,
// reduced to the six band edges.
type dayPct struct {
	Edges   [6]float64 // value at each of edgePercentiles
	Has     [6]bool    // false where the percentile is missing ("nan" or null)
	Samples int        // years behind the day's percentiles
}

// complete reports whether every edge is present.
func (d dayPct) complete() bool {
	for _, h := range d.Has {
		if !h {
			return false
		}
	}
	return true
}

// band returns the band index (0 to 6) of v. A missing edge is skipped, so
// the bands either side of it merge for the day; coarse is true when that
// leaves v's band ambiguous (v could be one or more bands lower than reported). ok is
// false if the day has no edges at all.
func (d dayPct) band(v float64) (idx int, coarse, ok bool) {
	seen := false
	idx = len(d.Edges)
	for i, e := range d.Edges {
		if !d.Has[i] {
			continue
		}
		seen = true
		if v <= e {
			idx = i
			break
		}
	}
	if !seen {
		return 0, false, false
	}
	return idx, idx > 0 && !d.Has[idx-1], true
}

// bandDistance is how many bands apart two band indexes are.
func bandDistance(a, b int) int {
	if a > b {
		return a - b
	}
	return b - a
}

func parsePct(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case string:
		var err error
		if f, err = strconv.ParseFloat(x, 64); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// medianInt is the middle of xs (the mean of the two middle values, rounded
// down, for an even count); 0 for none.
func medianInt(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	s := append([]int(nil), xs...)
	sort.Ints(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// share is n/d, or 0 if d is 0.
func share(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}
