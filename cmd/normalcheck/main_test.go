package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestRunUsage(t *testing.T) {
	dir := t.TempDir()
	good := dir + "/sites.txt"
	writeTestFile(t, good, "11111111 a\n")
	bad := dir + "/bad.txt"
	writeTestFile(t, bad, "11111111 a\nnope\n")
	badPairs := dir + "/badpairs.txt"
	writeTestFile(t, badPairs, "11111111\n")

	tests := []struct {
		name string
		args []string
		code int
		out  string // substring of stdout
		err  string // substring of stderr
	}{
		{"no args", nil, 2, "", "usage: normalcheck coverage"},
		{"unknown command", []string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
		{"help", []string{"help"}, 0, "usage: normalcheck", ""},
		{"-h", []string{"-h"}, 0, "normalcheck pairs", ""},
		{"coverage without sites", []string{"coverage"}, 2, "", "coverage needs -sites"},
		{"daymean without sites", []string{"daymean"}, 2, "", "daymean needs -sites"},
		{"daymean bad days", []string{"daymean", "-sites", good, "-days", "0"}, 2, "", "positive -days"},
		{"pairs without file", []string{"pairs"}, 2, "", "pairs needs -pairs"},
		{"pairs bad years", []string{"pairs", "-pairs", good, "-years", "0"}, 2, "", "positive -years"},
		{"extra argument", []string{"coverage", "-sites", good, "extra"}, 2, "", "needs -sites"},
		{"unknown flag", []string{"coverage", "-nope"}, 2, "", "flag provided but not defined"},
		{"missing file", []string{"coverage", "-sites", dir + "/none.txt"}, 2, "", "none.txt"},
		{"bad sites line", []string{"daymean", "-sites", bad}, 2, "", "bad.txt: line 2"},
		{"bad pairs line", []string{"pairs", "-pairs", badPairs}, 2, "", "badpairs.txt: line 1"},
	}
	for _, tt := range tests {
		var out, errb strings.Builder
		if code := run(tt.args, &out, &errb); code != tt.code {
			t.Errorf("%s: exit %d, want %d", tt.name, code, tt.code)
		}
		if !strings.Contains(out.String(), tt.out) {
			t.Errorf("%s: stdout %q lacks %q", tt.name, out.String(), tt.out)
		}
		if !strings.Contains(errb.String(), tt.err) {
			t.Errorf("%s: stderr %q lacks %q", tt.name, errb.String(), tt.err)
		}
	}
}

func TestPairsFlagsEndToEnd(t *testing.T) {
	f, _ := pairsFake(t)
	srv := f.start(t)
	setNow(t, pairsNow)
	path := t.TempDir() + "/pairs.txt"
	writeTestFile(t, path, "# c\n11111111 66666666 x\n")
	var out, errb strings.Builder
	// The unknown downstream site fails its pair, not the run. NLDI is never
	// reached (the location lookup fails first), so the URL is unused.
	code := run([]string{"pairs", "-pairs", path, "-years", "3", "-usgs-url", srv.URL, "-stats-url", srv.URL, "-nldi-url", srv.URL}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "2023-12-10 to 2026-12-10") || !strings.Contains(out.String(), "error: 66666666") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestUsageDoesNotPrintAPIKey(t *testing.T) {
	t.Setenv("USGS_API_KEY", "s3cret-key-value")
	var out, errb strings.Builder
	for _, args := range [][]string{{"coverage", "-h"}, {"daymean", "-nope"}, {"pairs", "-h"}} {
		run(args, &out, &errb)
	}
	if strings.Contains(out.String()+errb.String(), "s3cret-key-value") {
		t.Errorf("usage printed the key:\n%s", errb.String())
	}
	if !strings.Contains(errb.String(), "default $USGS_API_KEY") {
		t.Errorf("usage lacks the default note:\n%s", errb.String())
	}
}

func TestAPIKeyFromEnv(t *testing.T) {
	t.Setenv("USGS_API_KEY", "envkey")
	var got string
	srv := httpServerFunc(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Api-Key")
		w.Write([]byte(`{"features":[],"next":null}`))
	})
	path := t.TempDir() + "/sites.txt"
	writeTestFile(t, path, "11111111\n")
	var out, errb strings.Builder
	run([]string{"coverage", "-sites", path, "-usgs-url", srv, "-stats-url", srv}, &out, &errb)
	if got != "envkey" {
		t.Errorf("key sent = %q", got)
	}
	got = ""
	run([]string{"coverage", "-sites", path, "-api-key", "flagkey", "-usgs-url", srv, "-stats-url", srv}, &out, &errb)
	if got != "flagkey" {
		t.Errorf("key sent = %q, want the flag's", got)
	}
}
