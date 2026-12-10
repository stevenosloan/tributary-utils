package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/stevenosloan/tributary-utils/internal/httpx"
)

type coverageConfig struct {
	common
	Sites []site
}

// SiteCoverage is what the Statistics API holds for one gauge.
type SiteCoverage struct {
	Site            string         `json:"site"`
	Label           string         `json:"label,omitempty"`
	Name            string         `json:"name,omitempty"`
	DrainageAreaMi2 *float64       `json:"drainage_area_mi2"`
	Series          map[string]int `json:"series"` // discharge percentile series by statistic name
	ChosenSeries    string         `json:"chosen_series,omitempty"`
	Days            int            `json:"days"`
	MinYears        int            `json:"min_years"`
	MedianYears     int            `json:"median_years"`
	// CoarseDays counts days of the year missing the 5th or 95th percentile.
	CoarseDays int    `json:"days_missing_p5_or_p95"`
	Note       string `json:"note,omitempty"`  // e.g. "no normals"
	Error      string `json:"error,omitempty"` // why the site couldn't be read
}

// LabelCoverage groups sites by label.
type LabelCoverage struct {
	Label string         `json:"label"`
	Sites []SiteCoverage `json:"sites"`
}

// CoverageReport is the result of the coverage subcommand.
type CoverageReport struct {
	GeneratedAt time.Time       `json:"generated_at"`
	ByLabel     []LabelCoverage `json:"by_label"`
}

// coverage looks up the percentiles and location of every site. A site that
// can't be read is listed with its error. If the context ends first, it returns
// the report of the sites that finished with the rest marked, and the error.
func coverage(ctx context.Context, cfg coverageConfig) (*CoverageReport, error) {
	e := newEnv(cfg.common)
	res := make([]SiteCoverage, len(cfg.Sites))
	fns := make([]func(context.Context) error, len(cfg.Sites))
	for i, s := range cfg.Sites {
		fns[i] = func(ctx context.Context) error {
			res[i] = siteCoverage(ctx, e, s)
			if ctx.Err() != nil && res[i].Error != "" {
				res[i] = SiteCoverage{Site: s.No, Label: s.Label, Error: errTimedOut}
			}
			return nil // one site failing doesn't stop the others
		}
	}
	_ = httpx.Parallel(ctx, concurrency, fns...)
	if err := e.limited(); err != nil {
		return nil, err
	}
	partial := timedOut(ctx)
	rep := &CoverageReport{GeneratedAt: e.now().UTC()}
	idx := map[string]int{}
	for _, r := range res {
		i, ok := idx[r.Label]
		if !ok {
			i = len(rep.ByLabel)
			idx[r.Label] = i
			rep.ByLabel = append(rep.ByLabel, LabelCoverage{Label: r.Label})
		}
		rep.ByLabel[i].Sites = append(rep.ByLabel[i].Sites, r)
	}
	return rep, partial
}

func siteCoverage(ctx context.Context, e *env, s site) SiteCoverage {
	c := SiteCoverage{Site: s.No, Label: s.Label}
	if loc, err := e.Location(ctx, s.No); err == nil {
		c.Name, c.DrainageAreaMi2 = loc.Name, loc.DrainageAreaMi2
	} else {
		c.Error = err.Error()
	}
	n, err := e.Normals(ctx, s.No)
	if err != nil {
		if c.Error != "" {
			c.Error += "; "
		}
		c.Error += err.Error()
		return c
	}
	c.Series = n.Series
	c.ChosenSeries = n.Chosen
	c.Days = len(n.Days)
	c.MinYears, c.MedianYears, c.CoarseDays = n.SampleMin, n.SampleMedian, n.CoarseDays
	switch {
	case len(n.Series) == 0:
		c.Note = "no normals"
	case n.Chosen == "":
		c.Note = "no Mean percentile series"
	}
	return c
}

func printCoverage(w io.Writer, r *CoverageReport) {
	fmt.Fprintln(w, "Years are the record behind each day's percentiles (min and median over the days")
	fmt.Fprintln(w, "of the year); few years make the 5th and 95th percentiles missing (\"coarse\").")
	for _, l := range r.ByLabel {
		name := l.Label
		if name == "" {
			name = "(none)"
		}
		fmt.Fprintf(w, "\n%s\n", name)
		t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(t, "SITE\tNAME\tDA MI2\tYEARS MIN\tYEARS MED\tDAYS\tNO P5/P95\tSERIES\tNOTE")
		for _, s := range l.Sites {
			if s.Days == 0 {
				fmt.Fprintf(t, "%s\t%s\t%s\t-\t-\t0\t-\t%s\t%s\n", s.Site, s.Name, area(s.DrainageAreaMi2), seriesList(s.Series), note(s.Note, s.Error))
				continue
			}
			fmt.Fprintf(t, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\t%s\n", s.Site, s.Name, area(s.DrainageAreaMi2),
				s.MinYears, s.MedianYears, s.Days, s.CoarseDays, seriesList(s.Series), note(s.Note, s.Error))
		}
		t.Flush()
	}
}

func note(n, err string) string {
	if err != "" {
		return "error: " + err
	}
	return n
}

func area(a *float64) string {
	if a == nil {
		return "-"
	}
	return fmt.Sprintf("%g", *a)
}

// seriesList formats series counts like "Mean 2, Max 1".
func seriesList(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	var names []string
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	s := ""
	for i, n := range names {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprintf("%s %d", n, m[n])
	}
	return s
}
