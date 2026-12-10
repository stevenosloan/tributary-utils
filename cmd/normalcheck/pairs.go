package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/stevenosloan/tributary-utils/gauges"
	"github.com/stevenosloan/tributary-utils/internal/httpx"
)

const (
	// pairDistanceCapKm is how far from the upstream gauge gauges.Find looks.
	pairDistanceCapKm = 150
	// findTimeout bounds one gauges.Find call; NLDI is slow, 20s or more.
	findTimeout = 3 * time.Minute
)

type pairsConfig struct {
	common
	Pairs []pair
	Years int // years of daily means to compare
}

// PairResult is how well the downstream gauge's band follows the upstream
// gauge's, day by day.
type PairResult struct {
	Up       string `json:"upstream"`
	Down     string `json:"downstream"`
	Label    string `json:"label,omitempty"`
	UpName   string `json:"upstream_name,omitempty"`
	DownName string `json:"downstream_name,omitempty"`
	// DAs are drainage areas in square miles; nil if USGS has none.
	UpDA   *float64 `json:"upstream_drainage_area_mi2"`
	DownDA *float64 `json:"downstream_drainage_area_mi2"`
	// DARatio is downstream over upstream; nil if either area is unknown.
	DARatio *float64 `json:"drainage_area_ratio"`
	// DistanceKm is the river distance along the mainstem from the upstream
	// gauge; nil if unknown, and DistanceNote then says why.
	DistanceKm   *float64 `json:"distance_km"`
	DistanceNote string   `json:"distance_note,omitempty"`
	// Days is how many days both gauges had a daily mean; Coarse of those had
	// a coarse band on either side and are left out of N.
	Days   int `json:"days"`
	Coarse int `json:"coarse"`
	N      int `json:"n"`
	// Same and WithinOne count days with the same band, or bands at most one
	// apart.
	Same           int     `json:"same"`
	WithinOne      int     `json:"within_one"`
	SameShare      float64 `json:"same_share"`
	WithinOneShare float64 `json:"within_one_share"`
	// Confusion counts days by upstream band (row) and downstream band
	// (column), in Report.Bands order.
	Confusion [7][7]int `json:"confusion"`
	// UpSeries and DownSeries are how many daily series each gauge's values
	// were merged from; more than one is noted in the text report.
	UpSeries   int    `json:"upstream_series"`
	DownSeries int    `json:"downstream_series"`
	Note       string `json:"note,omitempty"`
	Error      string `json:"error,omitempty"`
}

// PairLabel pools the pairs with one label.
type PairLabel struct {
	Label          string  `json:"label"`
	Pairs          int     `json:"pairs"`
	N              int     `json:"n"`
	SameShare      float64 `json:"same_share"`
	WithinOneShare float64 `json:"within_one_share"`
}

// PairsReport is the result of the pairs subcommand.
type PairsReport struct {
	GeneratedAt time.Time    `json:"generated_at"`
	Years       int          `json:"years"`
	From        string       `json:"from"`
	To          string       `json:"to"`
	Bands       [7]string    `json:"bands"`
	ByLabel     []PairLabel  `json:"by_label"`
	Pairs       []PairResult `json:"pairs"`
}

// pairs compares the band of each pair's gauges on every day both reported.
// A pair that can't be scored is listed with its error.
func pairs(ctx context.Context, cfg pairsConfig) (*PairsReport, error) {
	e := newEnv(cfg.common)
	now := e.now().UTC()
	to := now.Format("2006-01-02")
	from := now.AddDate(-cfg.Years, 0, 0).Format("2006-01-02")
	rep := &PairsReport{GeneratedAt: now, Years: cfg.Years, From: from, To: to, Bands: bandLabels}

	res := make([]PairResult, len(cfg.Pairs))
	fns := make([]func(context.Context) error, len(cfg.Pairs))
	for i, p := range cfg.Pairs {
		fns[i] = func(ctx context.Context) error {
			res[i] = scorePair(ctx, e, p, from, to)
			if ctx.Err() != nil && res[i].Error != "" {
				res[i] = PairResult{Up: p.Up, Down: p.Down, Label: p.Label, Error: errTimedOut}
			}
			return nil // one pair failing doesn't stop the others
		}
	}
	_ = httpx.Parallel(ctx, concurrency, fns...)
	if err := e.limited(); err != nil {
		return nil, err
	}
	partial := timedOut(ctx)

	sort.SliceStable(res, func(i, j int) bool {
		a, b := res[i], res[j]
		switch {
		case a.Label != b.Label:
			return a.Label < b.Label
		case (a.DistanceKm == nil) != (b.DistanceKm == nil):
			return a.DistanceKm != nil
		case a.DistanceKm != nil && *a.DistanceKm != *b.DistanceKm:
			return *a.DistanceKm < *b.DistanceKm
		}
		return false
	})
	rep.Pairs = res

	idx := map[string]int{}
	same, within := map[string]int{}, map[string]int{}
	for _, r := range res {
		i, ok := idx[r.Label]
		if !ok {
			i = len(rep.ByLabel)
			idx[r.Label] = i
			rep.ByLabel = append(rep.ByLabel, PairLabel{Label: r.Label})
		}
		l := &rep.ByLabel[i]
		l.Pairs++
		l.N += r.N
		same[r.Label] += r.Same
		within[r.Label] += r.WithinOne
	}
	for i := range rep.ByLabel {
		l := &rep.ByLabel[i]
		l.SameShare, l.WithinOneShare = share(same[l.Label], l.N), share(within[l.Label], l.N)
	}
	return rep, partial
}

func scorePair(ctx context.Context, e *env, p pair, from, to string) PairResult {
	r := PairResult{Up: p.Up, Down: p.Down, Label: p.Label}
	up, err := e.Location(ctx, p.Up)
	if err != nil {
		r.Error = fmt.Sprintf("%s: %v", p.Up, err)
		return r
	}
	down, err := e.Location(ctx, p.Down)
	if err != nil {
		r.Error = fmt.Sprintf("%s: %v", p.Down, err)
		return r
	}
	r.UpName, r.DownName = up.Name, down.Name
	r.UpDA, r.DownDA = up.DrainageAreaMi2, down.DrainageAreaMi2
	r.DARatio = daRatio(up.DrainageAreaMi2, down.DrainageAreaMi2)
	r.DistanceKm, r.DistanceNote = riverDistance(ctx, e, p, up)

	upN, err := e.Normals(ctx, p.Up)
	if err != nil {
		r.Error = fmt.Sprintf("%s: %v", p.Up, err)
		return r
	}
	downN, err := e.Normals(ctx, p.Down)
	if err != nil {
		r.Error = fmt.Sprintf("%s: %v", p.Down, err)
		return r
	}
	for _, c := range []struct {
		no string
		n  *Normals
	}{{p.Up, upN}, {p.Down, downN}} {
		if len(c.n.Days) == 0 {
			r.Note = "no normals for " + c.no
			return r
		}
	}
	upD, err := e.Daily(ctx, p.Up, from, to)
	if err != nil {
		r.Error = fmt.Sprintf("%s: %v", p.Up, err)
		return r
	}
	downD, err := e.Daily(ctx, p.Down, from, to)
	if err != nil {
		r.Error = fmt.Sprintf("%s: %v", p.Down, err)
		return r
	}
	r.UpSeries, r.DownSeries = upD.Series, downD.Series
	comparePair(&r, upD.Values, downD.Values, upN, downN)
	if r.Days == 0 {
		r.Note = "no days with both gauges"
	}
	return r
}

// comparePair fills r's counts from two gauges' daily means.
func comparePair(r *PairResult, upD, downD []dayValue, upN, downN *Normals) {
	upBy := make(map[string]float64, len(upD))
	for _, v := range upD {
		upBy[v.Date] = v.Value
	}
	for _, d := range downD {
		uv, ok := upBy[d.Date]
		if !ok {
			continue
		}
		ub, uc, ok1 := upN.Days[dayKey(d.Date)].band(uv)
		db, dc, ok2 := downN.Days[dayKey(d.Date)].band(d.Value)
		if !ok1 || !ok2 {
			continue // no percentiles for the day
		}
		r.Days++
		if uc || dc {
			r.Coarse++
			continue
		}
		r.N++
		r.Confusion[ub][db]++
		if ub == db {
			r.Same++
		}
		if bandDistance(ub, db) <= 1 {
			r.WithinOne++
		}
	}
	r.SameShare, r.WithinOneShare = share(r.Same, r.N), share(r.WithinOne, r.N)
}

// daRatio is down over up, nil if either is unknown.
func daRatio(up, down *float64) *float64 {
	if up == nil || down == nil || *up <= 0 {
		return nil
	}
	v := *down / *up
	return &v
}

// riverDistance finds the downstream gauge of p among the gauges within
// pairDistanceCapKm of the upstream gauge, and returns its distance along the
// mainstem. If there is none, it returns nil and the reason.
func riverDistance(ctx context.Context, e *env, p pair, up *Location) (*float64, string) {
	if up.Lat == 0 && up.Lon == 0 {
		return nil, "upstream gauge has no coordinates"
	}
	res, err := e.finds.do(p.Up, func() (*gauges.Result, error) {
		ctx, cancel := context.WithTimeout(ctx, findTimeout)
		defer cancel()
		return e.finder.Find(ctx, up.Lat, up.Lon, pairDistanceCapKm)
	})
	if err != nil {
		return nil, "NLDI: " + err.Error()
	}
	for _, g := range res.Gauges {
		if g.SiteNo != p.Down {
			continue
		}
		switch {
		case g.Direction != gauges.Downstream:
			return nil, fmt.Sprintf("gauge is %s of the upstream gauge, not downstream", g.Direction)
		case g.NetworkKm < 0:
			return nil, "not on the mainstem path (tributary or diversion)"
		}
		km := g.NetworkKm
		return &km, ""
	}
	return nil, fmt.Sprintf("not found within %d km on the river network", pairDistanceCapKm)
}

func printPairs(w io.Writer, r *PairsReport) {
	fmt.Fprintf(w, "Daily means %s to %s, each banded against its own gauge's day-of-year percentiles.\n", r.From, r.To)
	fmt.Fprintln(w, "N is days both gauges have a clear band; SAME and WITHIN1 are the shares of those days")
	fmt.Fprintln(w, "in the same band, or at most one band apart. KM is river distance along the mainstem,")
	fmt.Fprintln(w, "DA is the downstream over upstream drainage area. The percentiles come from the same")
	fmt.Fprintln(w, "years, so the numbers flatter the method.")

	fmt.Fprintln(w, "\nPairs by label, then distance")
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "UP\tDOWN\tLABEL\tKM\tDA\tN\tSAME\tWITHIN1\tNOTE")
	for _, p := range r.Pairs {
		notes := ""
		add := func(s string) {
			if s == "" {
				return
			}
			if notes != "" {
				notes += "; "
			}
			notes += s
		}
		if p.DistanceKm == nil && p.DistanceNote != "" {
			add("distance unknown: " + p.DistanceNote)
		}
		add(p.Note)
		if p.UpSeries > 1 || p.DownSeries > 1 {
			add(fmt.Sprintf("daily series merged (%d upstream, %d downstream)", p.UpSeries, p.DownSeries))
		}
		if p.Coarse > 0 {
			add(fmt.Sprintf("%d coarse days left out", p.Coarse))
		}
		if p.Error != "" {
			add("error: " + p.Error)
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", p.Up, p.Down, p.Label, km(p.DistanceKm),
			ratio(p.DARatio), p.N, pctOf(p.SameShare, p.N), pctOf(p.WithinOneShare, p.N), notes)
	}
	t.Flush()

	fmt.Fprintln(w, "\nBy label")
	t = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "LABEL\tPAIRS\tN\tSAME\tWITHIN1")
	for _, l := range r.ByLabel {
		name := l.Label
		if name == "" {
			name = "(none)"
		}
		fmt.Fprintf(t, "%s\t%d\t%d\t%s\t%s\n", name, l.Pairs, l.N, pctOf(l.SameShare, l.N), pctOf(l.WithinOneShare, l.N))
	}
	t.Flush()
}

func km(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *v)
}

func ratio(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f", *v)
}
