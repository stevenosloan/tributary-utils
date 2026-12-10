package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/gauges"
	"github.com/stevenosloan/tributary-utils/readings"

	// The zone database, so local days work where the system has none.
	_ "time/tzdata"
)

// concurrency is how many sites or pairs are handled at once.
const concurrency = 4

// gaugeFinder is the part of gauges.Client that pairs uses.
type gaugeFinder interface {
	Find(ctx context.Context, lat, lon, distanceKm float64) (*gauges.Result, error)
}

// common is the configuration every subcommand shares.
type common struct {
	StatsURL string // defaults to DefaultStatsURL
	USGSURL  string // Water Data OGC API; defaults to readings.DefaultBaseURL
	NLDIURL  string // defaults to gauges.DefaultBaseURL
	APIKey   string
	HTTP     *http.Client
	Now      func() time.Time // defaults to time.Now

	// Finder and History replace the NLDI and readings clients, for tests.
	Finder  gaugeFinder
	History historyFetcher
	Backoff time.Duration // first wait after a rate-limit answer; 0 is 2s
}

// env is the clients of one run, with per-site results cached so a site in
// several pairs is fetched once.
type env struct {
	stats  *statsClient
	ogc    *ogcClient
	hist   historyFetcher
	finder gaugeFinder
	now    func() time.Time
	api    api

	normals memo[*Normals]
	locs    memo[*Location]
	dailies memo[*dailySet]
	finds   memo[*gauges.Result]
}

func newEnv(c common) *env {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	stats, ogc := c.StatsURL, c.USGSURL
	if stats == "" {
		stats = DefaultStatsURL
	}
	if ogc == "" {
		ogc = readings.DefaultBaseURL
	}
	lim := &rateLimit{}
	a := api{hc: hc, key: c.APIKey, backoff: c.Backoff, lim: lim}
	e := &env{
		stats: &statsClient{a, strings.TrimRight(stats, "/")},
		ogc:   &ogcClient{a, strings.TrimRight(ogc, "/")},
		hist:  c.History, finder: c.Finder, now: c.Now, api: a,
	}
	if e.hist == nil {
		e.hist = readings.NewClient(&readings.Options{BaseURL: ogc, HTTPClient: hc, APIKey: c.APIKey})
	}
	if e.finder == nil {
		e.finder = gauges.NewClient(&gauges.Options{BaseURL: c.NLDIURL, HTTPClient: hc})
	}
	if e.now == nil {
		e.now = time.Now
	}
	return e
}

// history fetches 15-minute discharge, repeating the request after a 429 like
// the other clients do. readings gives no headers, so there is no Retry-After:
// giving up on a 429 trips the run's rate limit.
func (e *env) history(ctx context.Context, no string, start, end time.Time) ([]readings.Value, error) {
	wait := e.api.firstWait()
	for try := 0; ; try++ {
		if err := e.api.lim.tripped(); err != nil {
			return nil, err
		}
		vals, err := e.hist.History(ctx, no, dischargeCode, start, end)
		var re *readings.Error
		if err == nil || !errors.As(err, &re) || re.Status != http.StatusTooManyRequests {
			return vals, err
		}
		if try >= retries {
			e.api.lim.trip(0)
			return nil, e.api.lim.tripped()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait << try):
		}
	}
}

// limited is the error of a run that hit the USGS rate limit, or nil.
func (e *env) limited() error { return e.api.lim.tripped() }

func (e *env) Normals(ctx context.Context, no string) (*Normals, error) {
	return e.normals.do(no, func() (*Normals, error) { return e.stats.Normals(ctx, no) })
}

func (e *env) Location(ctx context.Context, no string) (*Location, error) {
	return e.locs.do(no, func() (*Location, error) { return e.ogc.Location(ctx, no) })
}

// Daily is the daily means of a site from start to end, cached by site (a
// run uses one window).
func (e *env) Daily(ctx context.Context, no, start, end string) (*dailySet, error) {
	return e.dailies.do(no, func() (*dailySet, error) { return e.ogc.Daily(ctx, no, start, end) })
}

// zoneByAbbr maps the standard-time abbreviations USGS uses to a zone that
// observes daylight saving time.
var zoneByAbbr = map[string]string{
	"EST": "America/New_York", "EDT": "America/New_York",
	"CST": "America/Chicago", "CDT": "America/Chicago",
	"MST": "America/Denver", "MDT": "America/Denver",
	"PST": "America/Los_Angeles", "PDT": "America/Los_Angeles",
	"AKST": "America/Anchorage", "AKDT": "America/Anchorage",
	"HST": "Pacific/Honolulu", "HDT": "Pacific/Honolulu",
	"AST": "America/Puerto_Rico",
}

// standardOffset is the offset of the abbreviations in seconds, for sites
// that don't use daylight saving time (Arizona, Hawaii, Puerto Rico, ...).
var standardOffset = map[string]int{
	"EST": -5 * 3600, "CST": -6 * 3600, "MST": -7 * 3600, "PST": -8 * 3600,
	"AKST": -9 * 3600, "HST": -10 * 3600, "AST": -4 * 3600,
}

// siteZone returns the time zone of a monitoring location from its
// abbreviation and daylight-saving flag. If it can't be determined it returns
// UTC and a note saying why.
func siteZone(l *Location) (loc *time.Location, note string) {
	if l == nil {
		return time.UTC, "time zone unknown (no monitoring location); days are UTC"
	}
	abbr := strings.ToUpper(strings.TrimSpace(l.TimeZoneAbbr))
	switch {
	case abbr == "":
		return time.UTC, "time zone unknown (none given); days are UTC"
	case strings.EqualFold(l.UsesDST, "Y"):
		if name, ok := zoneByAbbr[abbr]; ok {
			if z, err := time.LoadLocation(name); err == nil {
				return z, ""
			}
		}
	case strings.EqualFold(l.UsesDST, "N"):
		if off, ok := standardOffset[abbr]; ok {
			return time.FixedZone(abbr, off), ""
		}
	}
	return time.UTC, fmt.Sprintf("time zone %q (daylight saving %q) not recognised; days are UTC", l.TimeZoneAbbr, l.UsesDST)
}

// dayKey is the "MM-DD" of a "YYYY-MM-DD" date, the key of Normals.Days.
func dayKey(date string) string { return date[5:] }

// bandLabel names band i.
func bandLabel(i int) string { return bandLabels[i] }

// errTimedOut marks a site or pair the overall timeout cut short.
const errTimedOut = "timed out"

// timedOut is the error of a run whose context ended: its report holds only
// what finished. nil if the context is still live.
func timedOut(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped early, the report is partial: %w", err)
	}
	return nil
}
