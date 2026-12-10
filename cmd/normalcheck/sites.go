package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

// site is one line of a sites file.
type site struct {
	No    string // USGS site number, e.g. "02390000"
	Label string // free text used to group the report; may be empty
}

// pair is one line of a pairs file: a gauge and the gauge downstream of it.
type pair struct {
	Up, Down string // USGS site numbers
	Label    string // free text used to group the report; may be empty
}

// lines calls fn with the fields of each non-blank line of r, comments
// stripped, and the line number.
func lines(r io.Reader, fn func(n int, f []string) error) error {
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if err := fn(n, f); err != nil {
			return err
		}
	}
	return sc.Err()
}

// parseSites reads a sites file: one gauge per line as "<siteNo> [label]".
// Everything from a '#' on is a comment, and blank lines are ignored. A bad
// line is an error naming its line number.
func parseSites(r io.Reader) ([]site, error) {
	var out []site
	seen := map[string]int{}
	err := lines(r, func(n int, f []string) error {
		if !validSiteNo(f[0]) {
			return fmt.Errorf("line %d: %q is not a USGS site number (8 to 15 digits)", n, f[0])
		}
		if prev, ok := seen[f[0]]; ok {
			return fmt.Errorf("line %d: site %s already listed on line %d", n, f[0], prev)
		}
		seen[f[0]] = n
		out = append(out, site{No: f[0], Label: strings.Join(f[1:], " ")})
		return nil
	})
	return out, err
}

// parsePairs reads a pairs file: one pair per line as
// "<upstreamSite> <downstreamSite> [label]", with comments and blank lines as
// in a sites file. A bad line is an error naming its line number.
func parsePairs(r io.Reader) ([]pair, error) {
	var out []pair
	seen := map[[2]string]int{}
	err := lines(r, func(n int, f []string) error {
		if len(f) < 2 {
			return fmt.Errorf("line %d: want \"<upstreamSite> <downstreamSite> [label]\"", n)
		}
		for _, s := range f[:2] {
			if !validSiteNo(s) {
				return fmt.Errorf("line %d: %q is not a USGS site number (8 to 15 digits)", n, s)
			}
		}
		if f[0] == f[1] {
			return fmt.Errorf("line %d: %s is paired with itself", n, f[0])
		}
		key := [2]string{f[0], f[1]}
		if prev, ok := seen[key]; ok {
			return fmt.Errorf("line %d: pair %s %s already listed on line %d", n, f[0], f[1], prev)
		}
		seen[key] = n
		out = append(out, pair{Up: f[0], Down: f[1], Label: strings.Join(f[2:], " ")})
		return nil
	})
	return out, err
}

func validSiteNo(s string) bool {
	if len(s) < 8 || len(s) > 15 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func loadFile[T any](path string, parse func(io.Reader) ([]T, error)) ([]T, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out, err := parse(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

func loadSites(path string) ([]site, error) { return loadFile(path, parseSites) }

func loadPairs(path string) ([]pair, error) { return loadFile(path, parsePairs) }
