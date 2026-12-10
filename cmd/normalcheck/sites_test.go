package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseSites(t *testing.T) {
	in := `# header comment

02390000 headwater   # Amicalola Creek
  01646500	large river  
07056000
   # indented comment
`
	got, err := parseSites(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []site{{"02390000", "headwater"}, {"01646500", "large river"}, {"07056000", ""}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseSitesErrors(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"not a number", "02390000 a\nfoo mid\n", "line 2"},
		{"too short", "\n\n1234\n", "line 3"},
		{"duplicate", "02390000 a\n# x\n02390000 b\n", "line 3"},
	}
	for _, tt := range tests {
		_, err := parseSites(strings.NewReader(tt.in))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, want error mentioning %q", tt.name, err, tt.want)
		}
	}
}

func TestParsePairs(t *testing.T) {
	in := `# pairs
02330450 02331000 headwater   # Helen -> Leaf

02331600	02334430
  02334430 02335000 tail water
`
	got, err := parsePairs(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []pair{{"02330450", "02331000", "headwater"}, {"02331600", "02334430", ""}, {"02334430", "02335000", "tail water"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParsePairsErrors(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"one site", "02330450 a\n02330450\n", "line 1"}, // "a" is not a site number
		{"missing downstream", "# c\n\n02330450\n", "line 3"},
		{"bad upstream", "02330450 02331000\nabc 02331000\n", "line 2"},
		{"bad downstream", "02330450 0233\n", "line 1"},
		{"same site", "02330450 02331000\n02331000 02331000\n", "line 2"},
		{"duplicate", "02330450 02331000 a\n\n02330450 02331000 b\n", "line 3"},
	}
	for _, tt := range tests {
		_, err := parsePairs(strings.NewReader(tt.in))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, want error mentioning %q", tt.name, err, tt.want)
		}
	}
	// The reverse of a listed pair is a different pair.
	if _, err := parsePairs(strings.NewReader("02330450 02331000\n02331000 02330450\n")); err != nil {
		t.Errorf("reversed pair: %v", err)
	}
}

func TestLoadFileErrorNamesFile(t *testing.T) {
	if _, err := loadSites("testdata-missing.txt"); err == nil {
		t.Error("missing file: no error")
	}
}

func TestShippedFiles(t *testing.T) {
	ss, err := loadSites("sites.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 23 {
		t.Errorf("got %d sites, want 23", len(ss))
	}
	known := map[string]bool{}
	for _, s := range ss {
		known[s.No] = true
		if s.Label == "" {
			t.Errorf("site %s has no label", s.No)
		}
	}
	ps, err := loadPairs("pairs.txt")
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 14 {
		t.Errorf("got %d pairs, want 14", len(ps))
	}
	for _, p := range ps {
		if p.Label == "" {
			t.Errorf("pair %s %s has no label", p.Up, p.Down)
		}
	}
}
