package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/cache"
	"github.com/stevenosloan/tributary-utils/gauges"
	"github.com/stevenosloan/tributary-utils/internal/httpx"
	"github.com/stevenosloan/tributary-utils/modelflow"
)

// DefaultAnomalyURL is NOAA's NWM streamflow anomaly map service. Layer 0 is
// the 7-day average, layer 1 the 14-day.
const DefaultAnomalyURL = "https://maps.water.noaa.gov/server/rest/services/nwm/ana_anomaly/MapServer"

// recordConcurrency is how many sites record handles at once.
const recordConcurrency = 4

// refTimeLayout names analysis files after their reference time.
const refTimeLayout = "20060102T1504Z"

// anomalyTimeLayout is how the anomaly layer writes reference_time and
// update_time, e.g. "2026-12-10 00:00:00 UTC".
const anomalyTimeLayout = "2006-01-02 15:04:05 MST"

// anomalyRetryPause is the wait before the one retry of an anomaly query.
var anomalyRetryPause = 2 * time.Second

// anomalyLayer is one layer of the anomaly service.
type anomalyLayer struct {
	Name string // directory name, e.g. "7day"
	ID   int
}

var anomalyLayers = []anomalyLayer{{"7day", 0}, {"14day", 1}}

// analysisPoint is one analysis flow as saved.
type analysisPoint struct {
	Time time.Time `json:"time"`
	Flow float64   `json:"flow"`
}

// analysisFile is one saved NWM analysis window (about 48 hours, hourly) for
// one gauge's reach.
type analysisFile struct {
	Site          string          `json:"site"`
	Label         string          `json:"label,omitempty"`
	COMID         int             `json:"comid"`
	Reach         string          `json:"reach_name"`
	Gauge         string          `json:"gauge_name"`
	ReferenceTime time.Time       `json:"reference_time"`
	Unit          string          `json:"unit"`
	Points        []analysisPoint `json:"points"`
}

// anomalyFile is one saved anomaly layer for one reference date. Rows are the
// attributes as returned, in the service's units (see docs/normalcheck.md).
type anomalyFile struct {
	Layer         string           `json:"layer"`
	ReferenceTime *time.Time       `json:"reference_time,omitempty"` // absent if the response had no rows
	UpdateTime    *time.Time       `json:"update_time,omitempty"`
	FetchedAt     time.Time        `json:"fetched_at"`
	Requested     []int            `json:"requested_comids"`
	Rows          []map[string]any `json:"rows"`
	// Absent are the requested COMIDs the layer has no row for: reaches in
	// the normal band (26th to 75th percentile) are left out of it.
	Absent []int `json:"absent_comids"`
	// Note says anything odd about the response, such as mixed reference times.
	Note string `json:"note,omitempty"`
}

func analysisPath(dir, siteNo string, ref time.Time) string {
	return filepath.Join(dir, "nwm", siteNo, ref.UTC().Format(refTimeLayout)+".json")
}

func anomalyPath(dir, layer string, ref time.Time) string {
	return filepath.Join(dir, "anomaly", layer, ref.UTC().Format("2006-01-02")+".json")
}

type recordConfig struct {
	Sites      []site
	Dir        string
	NLDIURL    string // defaults to gauges.DefaultBaseURL
	NWPSURL    string // defaults to modelflow.DefaultBaseURL
	AnomalyURL string // defaults to DefaultAnomalyURL
	HTTP       *http.Client
	Now        func() time.Time // defaults to timeNow
}

// Outcomes of recording one site or layer.
const (
	statusSaved = "saved"
	statusHad   = "already had"
)

type recordResult struct {
	Label  string // site number, or "anomaly/7day"
	Status string // statusSaved or statusHad; "" on error
	Detail string
	Err    error
}

// record saves what can't be fetched later: each site's NWM analysis series
// and NOAA's current anomaly layers. It prints one status line per site and
// per layer to out, and returns an error only if everything failed (or the
// cache couldn't be read).
func record(ctx context.Context, cfg recordConfig, out io.Writer) error {
	if cfg.NLDIURL == "" {
		cfg.NLDIURL = gauges.DefaultBaseURL
	}
	if cfg.AnomalyURL == "" {
		cfg.AnomalyURL = DefaultAnomalyURL
	}
	if cfg.Now == nil {
		cfg.Now = timeNow
	}
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	ahc := cfg.HTTP
	if ahc == nil {
		ahc = &http.Client{Timeout: 60 * time.Second} // the all-reach query takes ~10s
	}
	cacheFile, err := loadSiteCache(filepath.Join(cfg.Dir, "sites.json"))
	if err != nil {
		return err
	}
	mf := modelflow.NewClient(&modelflow.Options{
		BaseURL: cfg.NWPSURL, HTTPClient: hc,
		Series: []modelflow.Series{modelflow.Analysis}, Cache: cache.None,
	})

	// Find every reach first: the anomaly query needs all the COMIDs.
	infos := make([]siteInfo, len(cfg.Sites))
	siteErrs := make([]error, len(cfg.Sites))
	fns := make([]func(context.Context) error, len(cfg.Sites))
	for i, s := range cfg.Sites {
		fns[i] = func(ctx context.Context) error {
			infos[i], siteErrs[i] = lookupSite(ctx, cfg, hc, cacheFile, s)
			return nil
		}
	}
	_ = httpx.Parallel(ctx, recordConcurrency, fns...)
	var comids []int
	for i := range cfg.Sites {
		if siteErrs[i] == nil && !slices.Contains(comids, infos[i].COMID) {
			comids = append(comids, infos[i].COMID)
		}
	}
	slices.Sort(comids)

	siteRes := make([]recordResult, len(cfg.Sites))
	layerRes := make([]recordResult, len(anomalyLayers))
	fns = fns[:0]
	for i, s := range cfg.Sites {
		fns = append(fns, func(ctx context.Context) error {
			siteRes[i] = recordResult{Label: s.No}
			if siteErrs[i] != nil {
				siteRes[i].Err = siteErrs[i]
				return nil
			}
			siteRes[i] = recordAnalysis(ctx, cfg, mf, cacheFile, s, infos[i])
			return nil
		})
	}
	for i, l := range anomalyLayers {
		fns = append(fns, func(ctx context.Context) error {
			layerRes[i] = recordAnomaly(ctx, cfg, ahc, l, comids)
			return nil
		})
	}
	_ = httpx.Parallel(ctx, recordConcurrency, fns...)

	var failed int
	for _, r := range append(siteRes, layerRes...) {
		if r.Err != nil {
			failed++
			fmt.Fprintf(out, "%-14s error: %v\n", r.Label, r.Err)
			continue
		}
		fmt.Fprintf(out, "%-14s %s %s\n", r.Label, r.Status, r.Detail)
	}
	if err := cacheFile.save(); err != nil {
		fmt.Fprintf(out, "warning: saving sites.json: %v\n", err)
	}
	if failed == len(siteRes)+len(layerRes) {
		return errors.New("everything failed")
	}
	return nil
}

// lookupSite returns the reach of a site, asking NLDI if it isn't cached.
func lookupSite(ctx context.Context, cfg recordConfig, hc *http.Client, sc *siteCache, s site) (siteInfo, error) {
	if info, ok := sc.get(s.No); ok && info.COMID > 0 {
		return info, nil
	}
	info, err := nldiLookup(ctx, hc, cfg.NLDIURL, s.No)
	if err != nil {
		return info, fmt.Errorf("no COMID, skipped: %w", err)
	}
	sc.set(s.No, info)
	return info, nil
}

func recordAnalysis(ctx context.Context, cfg recordConfig, mf *modelflow.Client, sc *siteCache, s site, info siteInfo) recordResult {
	res := recordResult{Label: s.No}
	flow, err := mf.Flow(ctx, info.COMID)
	if err != nil {
		res.Err = err
		return res
	}
	run := flow.Run(modelflow.Analysis)
	if run == nil {
		if err := flow.Errors[modelflow.Analysis]; err != nil {
			res.Err = err
			return res
		}
		res.Err = fmt.Errorf("no analysis for comid %d", info.COMID)
		return res
	}
	if flow.Reach.Name != "" && info.Reach != flow.Reach.Name {
		info.Reach = flow.Reach.Name
		sc.set(s.No, info)
	}
	if run.ReferenceTime.IsZero() {
		res.Err = errors.New("analysis has no reference time")
		return res
	}
	res.Detail = run.ReferenceTime.UTC().Format(time.RFC3339)
	path := analysisPath(cfg.Dir, s.No, run.ReferenceTime)
	if _, err := os.Stat(path); err == nil {
		res.Status = statusHad
		return res
	}
	f := analysisFile{
		Site: s.No, Label: s.Label, COMID: info.COMID, Reach: info.Reach, Gauge: info.Gauge,
		ReferenceTime: run.ReferenceTime.UTC(), Unit: run.Unit,
	}
	for _, p := range run.Points {
		f.Points = append(f.Points, analysisPoint{Time: p.Time.UTC(), Flow: p.Flow})
	}
	if err := writeJSONFile(path, f); err != nil {
		res.Err = err
		return res
	}
	res.Status = statusSaved
	res.Detail += fmt.Sprintf(" (%d points)", len(f.Points))
	return res
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

// anomalyQuery builds the query for the rows of comids; feature_id is a
// string field, so the IDs are quoted.
func anomalyQuery(base string, layer int, comids []int) string {
	ids := make([]string, len(comids))
	for i, id := range comids {
		ids[i] = fmt.Sprintf("'%d'", id)
	}
	q := url.Values{}
	q.Set("where", "feature_id IN ("+strings.Join(ids, ",")+")")
	q.Set("outFields", "*")
	q.Set("returnGeometry", "false")
	q.Set("f", "json")
	return fmt.Sprintf("%s/%d/query?%s", strings.TrimRight(base, "/"), layer, q.Encode())
}

func recordAnomaly(ctx context.Context, cfg recordConfig, hc *http.Client, l anomalyLayer, comids []int) recordResult {
	res := recordResult{Label: "anomaly/" + l.Name}
	if len(comids) == 0 {
		res.Err = errors.New("no COMIDs to ask for")
		return res
	}
	now := cfg.Now().UTC()
	// Today's file, if it covers every COMID asked for, means no request.
	if old := readAnomaly(anomalyPath(cfg.Dir, l.Name, now)); old != nil && len(missingComids(old, comids)) == 0 {
		res.Status = statusHad
		res.Detail = anomalyDetail(old)
		return res
	}
	u := anomalyQuery(cfg.AnomalyURL, l.ID, comids)
	rows, err := fetchAnomaly(ctx, hc, u)
	if err != nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(anomalyRetryPause):
			rows, err = fetchAnomaly(ctx, hc, u)
		}
	}
	if err != nil {
		res.Err = err
		return res
	}
	f := buildAnomaly(l, comids, rows, now)
	path := anomalyPath(cfg.Dir, l.Name, f.nameTime(now))
	if old := readAnomaly(path); old != nil {
		missing := missingComids(old, comids)
		if len(missing) == 0 {
			res.Status = statusHad
			res.Detail = anomalyDetail(old)
			return res
		}
		f = mergeAnomaly(old, f, missing)
		res.Status = "updated"
		res.Detail = strings.TrimSpace(anomalyDetail(f) + fmt.Sprintf(" (+%d reaches)", len(missing)))
	} else {
		res.Status = statusSaved
		res.Detail = strings.TrimSpace(anomalyDetail(f) + fmt.Sprintf(" (%d rows, %d absent)", len(f.Rows), len(f.Absent)))
	}
	if err := writeJSONFile(path, f); err != nil {
		res.Status = ""
		res.Err = err
	}
	return res
}

func anomalyDetail(f *anomalyFile) string {
	if f.ReferenceTime == nil {
		return ""
	}
	return f.ReferenceTime.Format(time.RFC3339)
}

// nameTime is the time whose UTC date names the file: the reference time, or
// the fetch time if the response had no rows.
func (f *anomalyFile) nameTime(fetched time.Time) time.Time {
	if f.ReferenceTime != nil {
		return *f.ReferenceTime
	}
	return fetched
}

// readAnomaly returns the saved file at path, or nil if there is none or it
// can't be read (it is then written again).
func readAnomaly(path string) *anomalyFile {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f anomalyFile
	if json.Unmarshal(b, &f) != nil {
		return nil
	}
	return &f
}

// missingComids are the COMIDs of comids that f didn't ask for.
func missingComids(f *anomalyFile, comids []int) []int {
	var out []int
	for _, id := range comids {
		if !slices.Contains(f.Requested, id) {
			out = append(out, id)
		}
	}
	return out
}

// mergeAnomaly adds to old the rows and absent COMIDs of fresh for the
// missing COMIDs, keeping old's rows.
func mergeAnomaly(old, fresh *anomalyFile, missing []int) *anomalyFile {
	out := *old
	for _, r := range fresh.Rows {
		if id, ok := r["feature_id"].(string); ok && slices.Contains(missing, atoiOr0(id)) {
			out.Rows = append(out.Rows, r)
		}
	}
	for _, id := range fresh.Absent {
		if slices.Contains(missing, id) {
			out.Absent = append(out.Absent, id)
		}
	}
	out.Requested = append(slices.Clone(old.Requested), missing...)
	slices.Sort(out.Requested)
	slices.Sort(out.Absent)
	out.FetchedAt = fresh.FetchedAt
	if out.ReferenceTime == nil {
		out.ReferenceTime, out.UpdateTime = fresh.ReferenceTime, fresh.UpdateTime
	}
	if fresh.Note != "" && !strings.Contains(out.Note, fresh.Note) {
		out.Note = strings.TrimSpace(out.Note + " " + fresh.Note)
	}
	return &out
}

func atoiOr0(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// fetchAnomaly runs one query and returns each feature's attributes.
func fetchAnomaly(ctx context.Context, hc *http.Client, u string) ([]map[string]any, error) {
	status, body, err := httpx.Get(ctx, hc, u, nil)
	if err != nil {
		return nil, fmt.Errorf("anomaly query: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("anomaly query: %w", httpx.StatusError(status, body))
	}
	var r struct {
		Error *struct {
			Code    int      `json:"code"`
			Message string   `json:"message"`
			Details []string `json:"details"`
		} `json:"error"`
		Exceeded bool `json:"exceededTransferLimit"`
		Features []struct {
			Attributes map[string]any `json:"attributes"`
		} `json:"features"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("anomaly query: decoding response: %w", err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("anomaly query: service error %d: %s %s", r.Error.Code, r.Error.Message, strings.Join(r.Error.Details, "; "))
	}
	if r.Exceeded {
		return nil, errors.New("anomaly query: exceededTransferLimit, rows were cut off")
	}
	rows := make([]map[string]any, len(r.Features))
	for i, f := range r.Features {
		rows[i] = f.Attributes
	}
	return rows, nil
}

func parseAnomalyTime(v any) (time.Time, bool) {
	s, _ := v.(string)
	t, err := time.Parse(anomalyTimeLayout, s)
	return t.UTC(), err == nil
}

// buildAnomaly makes the file for a response. If rows carry different
// reference times the newest names the file and the note says so. A response
// with no usable reference time has none in the file, and a note.
func buildAnomaly(l anomalyLayer, comids []int, rows []map[string]any, fetched time.Time) *anomalyFile {
	f := &anomalyFile{Layer: l.Name, FetchedAt: fetched, Requested: comids, Rows: rows, Absent: []int{}}
	if rows == nil {
		f.Rows = []map[string]any{}
	}
	seenRefs := map[time.Time]bool{}
	var newest, update time.Time
	have := map[string]bool{}
	for _, r := range rows {
		if id, ok := r["feature_id"].(string); ok {
			have[id] = true
		}
		if t, ok := parseAnomalyTime(r["reference_time"]); ok {
			seenRefs[t] = true
			if t.After(newest) {
				newest = t
			}
		}
		if t, ok := parseAnomalyTime(r["update_time"]); ok && t.After(update) {
			update = t
		}
	}
	if !newest.IsZero() {
		f.ReferenceTime = &newest
	} else {
		f.Note = "no rows; named by fetch date"
		if len(rows) > 0 {
			f.Note = "no row has a reference_time; named by fetch date"
		}
	}
	if !update.IsZero() {
		f.UpdateTime = &update
	}
	if len(seenRefs) > 1 {
		f.Note = fmt.Sprintf("rows carry %d different reference times; saved under the newest", len(seenRefs))
	}
	for _, id := range comids {
		if !have[fmt.Sprint(id)] {
			f.Absent = append(f.Absent, id)
		}
	}
	return f
}
