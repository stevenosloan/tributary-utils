package anomaly

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// newRow maps the service's fields for window w onto a Row. A field that is
// missing, null or unreadable is left zero (COMID included), and stays in
// Attributes.
func newRow(w Window, attrs map[string]any) Row {
	avg, cat := "average_flow_7day", "anom_cat_7day"
	if w == Window14Day {
		avg, cat = "average_flow_14day", "anom_cat_14day"
	}
	flow := func(k string) float64 { v, _ := number(attrs[k]); return v }
	order, _ := number(attrs["strm_order"])
	return Row{
		COMID:         comid(attrs["feature_id"]),
		Name:          text(attrs["name"]),
		StreamOrder:   int(order),
		HUC6:          text(attrs["huc6"]),
		NWMVersion:    text(attrs["nwm_vers"]),
		ReferenceTime: parseTime(attrs["reference_time"]),
		ValidTime:     parseTime(attrs["valid_time"]),
		UpdateTime:    parseTime(attrs["update_time"]),
		AverageFlow:   flow(avg),
		LatestFlow:    flow("latest_flow"),
		Category:      text(attrs[cat]),
		P5:            flow("prcntle_5"),
		P10:           flow("prcntle_10"),
		P25:           flow("prcntle_25"),
		P75:           flow("prcntle_75"),
		P90:           flow("prcntle_90"),
		P95:           flow("prcntle_95"),
		Attributes:    attrs,
	}
}

// comid reads a feature_id, a string or a number, as a positive whole number;
// anything else is 0.
func comid(v any) int {
	if s, ok := v.(string); ok {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n <= 0 {
			return 0
		}
		return n
	}
	f, ok := number(v)
	if !ok || f != math.Trunc(f) || f <= 0 || f > 1<<53 {
		return 0
	}
	return int(f)
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// number reads a JSON number, or a string holding one, as a finite float.
func number(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case string:
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(x), 64); err != nil {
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

// parseTime reads the service's times, "2026-12-13 00:00:00 UTC" or without
// the zone, as UTC. It returns the zero Time for anything else.
func parseTime(v any) time.Time {
	s, _ := v.(string)
	s = strings.TrimSuffix(strings.TrimSpace(s), " UTC")
	t, err := time.Parse("2006-01-02 15:04:05", s)
	if err != nil {
		return time.Time{}
	}
	return t
}
