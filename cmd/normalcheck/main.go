// Command normalcheck measures how well "is the flow high or low for this
// date" works when it is based on USGS day-of-year discharge percentiles. Each
// subcommand answers one question:
//
//	coverage  how much percentile data each gauge has
//	daymean   how far 15-minute readings stray from their day's mean band
//	pairs     how closely a downstream gauge's band follows an upstream one's
//	record    saves the National Water Model data that is only available live
//
// Usage:
//
//	go run ./cmd/normalcheck coverage -sites cmd/normalcheck/sites.txt
//	go run ./cmd/normalcheck daymean -sites cmd/normalcheck/sites.txt
//	go run ./cmd/normalcheck pairs -pairs cmd/normalcheck/pairs.txt -json
//	go run ./cmd/normalcheck record -sites cmd/normalcheck/sites.txt -dir data
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// timeNow is the clock; tests replace it.
var timeNow = time.Now

// retryBackoff is the first wait after a 429; 0 is the default. Tests shorten it.
var retryBackoff time.Duration

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: normalcheck coverage -sites FILE [flags]")
	fmt.Fprintln(w, "       normalcheck daymean -sites FILE [-days 90] [flags]")
	fmt.Fprintln(w, "       normalcheck pairs -pairs FILE [-years 5] [flags]")
	fmt.Fprintln(w, "       normalcheck record -sites FILE -dir DIR [-timeout 10m] [flags]")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "coverage":
		return runCoverage(args[1:], stdout, stderr)
	case "daymean":
		return runDaymean(args[1:], stdout, stderr)
	case "pairs":
		return runPairs(args[1:], stdout, stderr)
	case "record":
		return runRecord(args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		usage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "normalcheck: unknown command %q\n", args[0])
	usage(stderr)
	return 2
}

// flags are the flags every subcommand has.
type flags struct {
	json    *bool
	timeout *time.Duration
	stats   *string
	usgs    *string
	nldi    *string
	key     *string
}

func newFlags(fs *flag.FlagSet, timeout time.Duration, nldi bool) flags {
	f := flags{
		json:    fs.Bool("json", false, "output JSON with full detail"),
		timeout: fs.Duration("timeout", timeout, "overall timeout"),
		stats:   fs.String("stats-url", "", "override USGS Statistics API base URL"),
		usgs:    fs.String("usgs-url", "", "override USGS Water Data API base URL"),
		key:     fs.String("api-key", "", "api.data.gov key (default $USGS_API_KEY)"),
	}
	if nldi {
		f.nldi = fs.String("nldi-url", "", "override NLDI base URL")
	}
	return f
}

func (f flags) common() common {
	key := *f.key
	if key == "" {
		key = os.Getenv("USGS_API_KEY") // read here so usage never prints it
	}
	c := common{StatsURL: *f.stats, USGSURL: *f.usgs, APIKey: key,
		HTTP: &http.Client{Timeout: 60 * time.Second}, Now: timeNow, Backoff: retryBackoff}
	if f.nldi != nil {
		c.NLDIURL = *f.nldi
	}
	return c
}

// finish prints a report, then the error that made it partial, if any.
func finish(stdout, stderr io.Writer, asJSON bool, rep any, err error, print func()) int {
	code := 0
	if asJSON {
		code = writeJSON(stdout, stderr, rep)
	} else {
		print()
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return code
}

func writeJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func runCoverage(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("coverage", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sites := fs.String("sites", "", "sites file: one `<siteNo> [label]` per line (required)")
	f := newFlags(fs, 5*time.Minute, false)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *sites == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "error: coverage needs -sites")
		return 2
	}
	ss, err := loadSites(*sites)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *f.timeout)
	defer cancel()
	rep, err := coverage(ctx, coverageConfig{common: f.common(), Sites: ss})
	if rep == nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return finish(stdout, stderr, *f.json, rep, err, func() { printCoverage(stdout, rep) })
}

func runDaymean(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daymean", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sites := fs.String("sites", "", "sites file: one `<siteNo> [label]` per line (required)")
	days := fs.Int("days", 90, "local days of 15-minute data per gauge")
	f := newFlags(fs, 10*time.Minute, false)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *sites == "" || fs.NArg() != 0 || *days < 1 {
		fmt.Fprintln(stderr, "error: daymean needs -sites and a positive -days")
		return 2
	}
	ss, err := loadSites(*sites)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *f.timeout)
	defer cancel()
	rep, err := daymean(ctx, daymeanConfig{common: f.common(), Sites: ss, Days: *days})
	if rep == nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return finish(stdout, stderr, *f.json, rep, err, func() { printDaymean(stdout, rep) })
}

func runPairs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pairs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("pairs", "", "pairs file: one `<upstreamSite> <downstreamSite> [label]` per line (required)")
	years := fs.Int("years", 5, "years of daily means to compare")
	f := newFlags(fs, 20*time.Minute, true)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *file == "" || fs.NArg() != 0 || *years < 1 {
		fmt.Fprintln(stderr, "error: pairs needs -pairs and a positive -years")
		return 2
	}
	ps, err := loadPairs(*file)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *f.timeout)
	defer cancel()
	rep, err := pairs(ctx, pairsConfig{common: f.common(), Pairs: ps, Years: *years})
	if rep == nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return finish(stdout, stderr, *f.json, rep, err, func() { printPairs(stdout, rep) })
}

func runRecord(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sites := fs.String("sites", "", "sites file: one `<siteNo> [label]` per line (required)")
	dir := fs.String("dir", "", "data directory, created as needed (required)")
	timeout := fs.Duration("timeout", 10*time.Minute, "overall timeout")
	nldi := fs.String("nldi-url", "", "override NLDI base URL")
	nwps := fs.String("nwps-url", "", "override NWPS base URL")
	anomaly := fs.String("anomaly-url", "", "override NOAA anomaly MapServer base URL")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *sites == "" || *dir == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "error: record needs -sites and -dir")
		return 2
	}
	ss, err := loadSites(*sites)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	err = record(ctx, recordConfig{Sites: ss, Dir: *dir, NLDIURL: *nldi, NWPSURL: *nwps, AnomalyURL: *anomaly}, stdout)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}
