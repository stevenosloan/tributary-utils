package gauges

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

var ctx = context.Background()

func nwissite(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/nwissite.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSite(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		fmt.Fprint(w, nwissite(t))
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL})
	for _, in := range []string{"02390000", "USGS-02390000", " 02390000 "} {
		s, err := c.Site(ctx, in)
		if err != nil {
			t.Fatalf("Site(%q): %v", in, err)
		}
		want := Site{ID: "USGS-02390000", SiteNo: "02390000", Name: "AMICALOLA CREEK NEAR DAWSONVILLE, GA.",
			Lat: 34.42627778, Lon: -84.2125278, COMID: 6495864, ReachCode: "03150104000306",
			URL: "https://waterdata.usgs.gov/monitoring-location/USGS-02390000"}
		if *s != want {
			t.Errorf("Site(%q) = %+v, want %+v", in, *s, want)
		}
		if path != "/nwissite/USGS-02390000" {
			t.Errorf("requested %s", path)
		}
	}
}

func TestSiteStringCOMID(t *testing.T) {
	body := strings.Replace(nwissite(t), `"comid": 6495864`, `"comid": "6495864"`, 1)
	if body == nwissite(t) {
		t.Fatal("fixture has no numeric comid to replace")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	defer srv.Close()
	s, err := NewClient(&Options{BaseURL: srv.URL}).Site(ctx, "02390000")
	if err != nil || s.COMID != 6495864 {
		t.Errorf("got %+v, %v", s, err)
	}
}

func TestSiteMissingFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"features":[{"geometry":null,"properties":{"name":"X","comid":null}}]}`)
	}))
	defer srv.Close()
	s, err := NewClient(&Options{BaseURL: srv.URL}).Site(ctx, "7")
	if err != nil || s.ID != "USGS-7" || s.SiteNo != "7" || s.COMID != 0 || s.Lat != 0 || s.URL == "" {
		t.Errorf("got %+v, %v", s, err)
	}
}

func TestSiteUnknown(t *testing.T) {
	notFound := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notFound {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"title":"Not Found","status":404}`)
			return
		}
		fmt.Fprint(w, `{"type":"FeatureCollection","features":[]}`)
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL})
	for _, nf := range []bool{true, false} {
		notFound = nf
		_, err := c.Site(ctx, "0239000")
		if !errors.Is(err, ErrUnknownSite) || errors.Is(err, ErrNoCatchment) {
			t.Errorf("404=%v: got %v, want ErrUnknownSite", nf, err)
		}
	}
}

func TestSiteErrors(t *testing.T) {
	status, body := http.StatusInternalServerError, "boom"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	c := NewClient(&Options{BaseURL: srv.URL})

	_, err := c.Site(ctx, "a")
	var ne *NLDIError
	if !errors.As(err, &ne) || ne.Status != 500 || ne.Op != "nwissite" || errors.Is(err, ErrUnknownSite) {
		t.Errorf("500: got %v", err)
	}

	status, body = 200, "{"
	_, err = c.Site(ctx, "a")
	if !errors.As(err, &ne) || !strings.Contains(err.Error(), "decoding response") {
		t.Errorf("decode: got %v", err)
	}

	body = `{"features":[{"properties":{"comid":"abc"}}]}`
	_, err = c.Site(ctx, "a")
	if !errors.As(err, &ne) || !strings.Contains(err.Error(), "comid") {
		t.Errorf("bad comid: got %v", err)
	}

	for _, s := range []string{"", "USGS-", "  "} {
		if _, err := c.Site(ctx, s); !errors.As(err, &ne) || ne.Status != 0 {
			t.Errorf("Site(%q) = %v", s, err)
		}
	}
}
