package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/stevenosloan/tributary-utils/internal/httpx"
	"github.com/stevenosloan/tributary-utils/readings"
)

// minDayReadings is how many 15-minute readings a local day needs to count
// (of 96). It drops the partial days at the ends of the window and days with
// gaps, whose mean would not be comparable with a full day's percentiles.
const minDayReadings = 80

type daymeanConfig struct {
	common
	Sites []site
	Days  int // local days of 15-minute data per site
}

// DayResult is one local day of a gauge: its mean, the mean's band, and how
// the day's readings fall against the same day's percentiles.
type DayResult struct {
	Date     string  `json:"date"` // local day
	Readings int     `json:"readings"`
	Mean     float64 `json:"mean"`
	Band     string  `json:"band"`
	// Coarse is set when the mean's band is coarse (a missing edge); the
	// day's readings are then not compared.
	Coarse bool `json:"coarse"`
	// Compared counts readings in a clear band; CoarseReadings those left
	// out because their band, or the mean's, was coarse.
	Compared       int `json:"compared"`
	CoarseReadings int `json:"coarse_readings"`
	// Different counts compared readings in another band than the mean's; Far
	// those more than one band away.
	Different int `json:"different"`
	Far       int `json:"far"`
}

// DaymeanSite is the instantaneous-versus-daily-mean result of one gauge.
type DaymeanSite struct {
	Site     string `json:"site"`
	Label    string `json:"label,omitempty"`
	Name     string `json:"name,omitempty"`
	TimeZone string `json:"time_zone"`
	// ZoneNote is set when the zone couldn't be determined and UTC was used.
	ZoneNote string `json:"time_zone_note,omitempty"`
	Series   string `json:"series,omitempty"` // main 15-minute series
	// SeriesCount is how many series contributed readings; more than one
	// means the gauge's series changed (or it has several sensors) and their
	// readings were merged by time.
	SeriesCount int `json:"series_count"`
	// SkippedDays are full days with no (usable) percentiles for their day of
	// the year.
	SkippedDays int          `json:"skipped_days"`
	Days        []DayResult  `json:"days"`
	Totals      DaymeanTotal `json:"totals"`
	Worst       *DayResult   `json:"worst_day,omitempty"`
	Note        string       `json:"note,omitempty"`
	Error       string       `json:"error,omitempty"`
}

// DaymeanTotal is the pooled readings of a site or label.
type DaymeanTotal struct {
	Days           int     `json:"days"`
	Readings       int     `json:"readings"` // compared
	CoarseReadings int     `json:"coarse_readings"`
	Different      int     `json:"different"`
	Far            int     `json:"far"`
	DifferentShare float64 `json:"different_share"`
	FarShare       float64 `json:"far_share"`
}

func (t *DaymeanTotal) add(o DaymeanTotal) {
	t.Days += o.Days
	t.Readings += o.Readings
	t.CoarseReadings += o.CoarseReadings
	t.Different += o.Different
	t.Far += o.Far
}

func (t *DaymeanTotal) shares() {
	t.DifferentShare = share(t.Different, t.Readings)
	t.FarShare = share(t.Far, t.Readings)
}

// DaymeanLabel pools the sites with one label.
type DaymeanLabel struct {
	Label     string       `json:"label"`
	Sites     int          `json:"sites"`
	Totals    DaymeanTotal `json:"totals"`
	WorstSite string       `json:"worst_site,omitempty"`
	Worst     *DayResult   `json:"worst_day,omitempty"`
}

// DaymeanReport is the result of the daymean subcommand.
type DaymeanReport struct {
	GeneratedAt time.Time      `json:"generated_at"`
	DaysAsked   int            `json:"days_requested"`
	ByLabel     []DaymeanLabel `json:"by_label"`
	BySite      []DaymeanSite  `json:"by_site"`
}

// daymean scores each site's last cfg.Days days of 15-minute discharge.
func daymean(ctx context.Context, cfg daymeanConfig) (*DaymeanReport, error) {
	e := newEnv(cfg.common)
	res := make([]DaymeanSite, len(cfg.Sites))
	fns := make([]func(context.Context) error, len(cfg.Sites))
	for i, s := range cfg.Sites {
		fns[i] = func(ctx context.Context) error {
			res[i] = daymeanSite(ctx, e, s, cfg.Days)
			if ctx.Err() != nil && res[i].Error != "" {
				res[i] = DaymeanSite{Site: s.No, Label: s.Label, Days: []DayResult{}, Error: errTimedOut}
			}
			return nil // one site failing doesn't stop the others
		}
	}
	_ = httpx.Parallel(ctx, concurrency, fns...)
	if err := e.limited(); err != nil {
		return nil, err
	}
	partial := timedOut(ctx)
	rep := &DaymeanReport{GeneratedAt: e.now().UTC(), DaysAsked: cfg.Days, BySite: res}
	idx := map[string]int{}
	for _, r := range res {
		j, ok := idx[r.Label]
		if !ok {
			j = len(rep.ByLabel)
			idx[r.Label] = j
			rep.ByLabel = append(rep.ByLabel, DaymeanLabel{Label: r.Label})
		}
		l := &rep.ByLabel[j]
		l.Sites++
		l.Totals.add(r.Totals)
		if r.Worst != nil && (l.Worst == nil || worse(*r.Worst, *l.Worst)) {
			l.Worst, l.WorstSite = r.Worst, r.Site
		}
	}
	for i := range rep.ByLabel {
		rep.ByLabel[i].Totals.shares()
	}
	return rep, partial
}

// worse reports whether day a has more readings off than b.
func worse(a, b DayResult) bool {
	if a.Different != b.Different {
		return a.Different > b.Different
	}
	return a.Far > b.Far
}

func daymeanSite(ctx context.Context, e *env, s site, days int) DaymeanSite {
	out := DaymeanSite{Site: s.No, Label: s.Label, Days: []DayResult{}}
	loc, err := e.Location(ctx, s.No)
	if err != nil {
		loc = nil
		addNote(&out.Note, err.Error())
	} else {
		out.Name = loc.Name
	}
	zone, zoneNote := siteZone(loc)
	out.TimeZone, out.ZoneNote = zone.String(), zoneNote

	n, err := e.Normals(ctx, s.No)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	if len(n.Days) == 0 {
		addNote(&out.Note, "no normals")
		return out
	}

	end := e.now()
	start := end.AddDate(0, 0, -(days + 1))
	vals, err := e.history(ctx, s.No, start, end)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	vals, out.Series, out.SeriesCount = mergeReadings(vals)
	if len(vals) == 0 {
		addNote(&out.Note, "no 15-minute discharge")
		return out
	}

	byDay := groupByLocalDay(vals, zone)
	// The first and last local days of the window are partial however many
	// readings they have (the clock may be late in the day).
	firstDay, lastDay := start.In(zone).Format("2006-01-02"), end.In(zone).Format("2006-01-02")
	var dates []string
	for d, vs := range byDay {
		if d != firstDay && d != lastDay && len(vs) >= minDayReadings {
			dates = append(dates, d)
		}
	}
	sort.Strings(dates)
	if len(dates) > days {
		dates = dates[len(dates)-days:]
	}
	for _, d := range dates {
		pct := n.Days[dayKey(d)]
		r, ok := scoreDay(d, byDay[d], pct)
		if !ok {
			out.SkippedDays++
			continue
		}
		out.Days = append(out.Days, r)
		out.Totals.Days++
		out.Totals.Readings += r.Compared
		out.Totals.CoarseReadings += r.CoarseReadings
		out.Totals.Different += r.Different
		out.Totals.Far += r.Far
		if out.Worst == nil || worse(r, *out.Worst) {
			w := r
			out.Worst = &w
		}
	}
	out.Totals.shares()
	return out
}

// groupByLocalDay groups values by the "YYYY-MM-DD" of their time in zone.
func groupByLocalDay(vals []readings.Value, zone *time.Location) map[string][]float64 {
	byDay := map[string][]float64{}
	for _, v := range vals {
		d := v.Time.In(zone).Format("2006-01-02")
		byDay[d] = append(byDay[d], v.Value)
	}
	return byDay
}

// mergeReadings merges the 15-minute values of a gauge's series by time,
// preferring the series with the most values. It returns the values sorted by
// time, the ID of the main series and how many series contributed.
func mergeReadings(vals []readings.Value) (merged []readings.Value, primary string, contributed int) {
	by := map[string][]readings.Value{}
	for _, v := range vals {
		by[v.SeriesID] = append(by[v.SeriesID], v)
	}
	merged, contributed, primary = mergeSeries(by, func(v readings.Value) int64 { return v.Time.UnixNano() })
	sort.Slice(merged, func(i, j int) bool { return merged[i].Time.Before(merged[j].Time) })
	return merged, primary, contributed
}

// scoreDay bands a day's mean and each reading against pct. ok is false if
// the day has no percentiles to band against.
func scoreDay(date string, vals []float64, pct dayPct) (DayResult, bool) {
	var sum float64
	for _, v := range vals {
		sum += v
	}
	mean := sum / float64(len(vals))
	mb, coarse, ok := pct.band(mean)
	if !ok {
		return DayResult{}, false
	}
	r := DayResult{Date: date, Readings: len(vals), Mean: mean, Band: bandLabel(mb), Coarse: coarse}
	for _, v := range vals {
		b, c, _ := pct.band(v)
		if coarse || c {
			r.CoarseReadings++
			continue
		}
		r.Compared++
		if b != mb {
			r.Different++
		}
		if bandDistance(b, mb) > 1 {
			r.Far++
		}
	}
	return r, true
}

func printDaymean(w io.Writer, r *DaymeanReport) {
	fmt.Fprintf(w, "Each reading's band against its day's percentiles, compared with the band of the day's mean\n")
	fmt.Fprintf(w, "(local days, last %d requested). DIFF is the share of readings in another band than the\n", r.DaysAsked)
	fmt.Fprintln(w, "mean's; FAR the share more than one band away. Readings with a coarse band are left out.")
	tw := func() *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0) }

	fmt.Fprintln(w, "\nBy label")
	t := tw()
	fmt.Fprintln(t, "LABEL\tSITES\tDAYS\tREADINGS\tCOARSE\tDIFF\tFAR\tWORST DAY")
	for _, l := range r.ByLabel {
		name := l.Label
		if name == "" {
			name = "(none)"
		}
		worst := "-"
		if l.Worst != nil {
			worst = fmt.Sprintf("%s %s (%d of %d off)", l.WorstSite, l.Worst.Date, l.Worst.Different, l.Worst.Compared)
		}
		fmt.Fprintf(t, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\n", name, l.Sites, l.Totals.Days, l.Totals.Readings,
			l.Totals.CoarseReadings, pctOf(l.Totals.DifferentShare, l.Totals.Readings),
			pctOf(l.Totals.FarShare, l.Totals.Readings), worst)
	}
	t.Flush()

	fmt.Fprintln(w, "\nBy gauge")
	t = tw()
	fmt.Fprintln(t, "GAUGE\tLABEL\tNAME\tZONE\tDAYS\tREADINGS\tCOARSE\tDIFF\tFAR\tWORST DAY\tNOTE")
	for _, s := range r.BySite {
		worst := "-"
		if s.Worst != nil {
			worst = fmt.Sprintf("%s (%d of %d off)", s.Worst.Date, s.Worst.Different, s.Worst.Compared)
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n", s.Site, s.Label, s.Name, s.TimeZone,
			s.Totals.Days, s.Totals.Readings, s.Totals.CoarseReadings,
			pctOf(s.Totals.DifferentShare, s.Totals.Readings), pctOf(s.Totals.FarShare, s.Totals.Readings),
			worst, siteNote(s))
	}
	t.Flush()
}

// addNote appends msg to *note, "; "-joined.
func addNote(note *string, msg string) {
	if *note != "" {
		*note += "; "
	}
	*note += msg
}

// siteNote joins the notes of a site for the text table.
func siteNote(s DaymeanSite) string {
	n := s.Note
	if s.ZoneNote != "" {
		if n != "" {
			n += "; "
		}
		n += s.ZoneNote
	}
	if s.SeriesCount > 1 {
		if n != "" {
			n += "; "
		}
		n += fmt.Sprintf("%d series merged", s.SeriesCount)
	}
	if s.SkippedDays > 0 {
		if n != "" {
			n += "; "
		}
		n += fmt.Sprintf("%d days without percentiles", s.SkippedDays)
	}
	if s.Error != "" {
		if n != "" {
			n += "; "
		}
		n += "error: " + s.Error
	}
	return n
}

// pctOf formats a share as a percent, or "-" if there is nothing behind it.
func pctOf(share float64, n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", 100*share)
}
