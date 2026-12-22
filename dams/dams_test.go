package dams

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stevenosloan/tributary-utils/cache"
)

var ctx = context.Background()

func file(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fake serves the three upstream APIs from one server, each under its own
// prefix, from a map of path to body (status 200). Paths not in the map are
// 404, except those in status.
type fake struct {
	t      *testing.T
	bodies map[string]string
	status map[string]int
	hook   func(w http.ResponseWriter, r *http.Request) bool // answers a request itself, or returns false
	mu     sync.Mutex
	hits   []string
}

func (f *fake) client() *Client { return f.clientWith(Options{}) }

// clientWith is client with o's options, its base URLs replaced by the fake's.
func (f *fake) clientWith(o Options) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits = append(f.hits, r.URL.Path)
		f.mu.Unlock()
		if s, ok := f.status[r.URL.Path]; ok {
			http.Error(w, "boom", s)
			return
		}
		if f.hook != nil && f.hook(w, r) {
			return
		}
		b, ok := f.bodies[r.URL.Path]
		if !ok && r.URL.Path == "/geo/collections/dams/items" {
			b, ok = `{"features":[],"numberMatched":0,"numberReturned":0}`, true // location query: nothing nearby
		}
		if !ok {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		fmt.Fprint(w, b)
	}))
	f.t.Cleanup(srv.Close)
	o.NLDIBaseURL, o.GeoconnexBaseURL, o.NIDBaseURL = srv.URL+"/nldi", srv.URL+"/geo", srv.URL+"/nid"
	return NewClient(&o)
}

// requests is how many requests the fake has received.
func (f *fake) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hits)
}

func buford(t *testing.T) *fake {
	return &fake{t: t, bodies: map[string]string{
		"/nldi/comid/2045337/navigation/UM/ref_dams":  file(t, "ref_dams_um.json"),
		"/nldi/comid/2045337/navigation/UM/flowlines": file(t, "flowlines_um.json"),
		"/geo/collections/dams/items/1077199":         file(t, "geoconnex_1077199.json"),
		"/geo/collections/dams/items/1098409":         file(t, "geoconnex_1098409.json"),
		"/nid/dams/GA00824/inventory":                 file(t, "nid_GA00824.json"),
	}, status: map[string]int{}}
}

func TestUpstream(t *testing.T) {
	f := buford(t)
	got, err := f.client().Upstream(ctx, 2045337, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d dams, want 2: %+v", len(got), got)
	}
	a, b := got[0], got[1]
	if a.ID != "1077199" || b.ID != "1098409" {
		t.Fatalf("order = %s, %s; want 1077199, 1098409", a.ID, b.ID)
	}
	if a.NIDID != "GA00824" || a.Name != "Buford Dam - Lake Sidney Lanier" || a.COMID != 2045337 {
		t.Errorf("first dam = %+v", a)
	}
	if a.DrainageAreaKm2 == nil || *a.DrainageAreaKm2 != 2681.8704 {
		t.Errorf("DrainageAreaKm2 = %v, want 2681.8704 (the NHDPlus one)", a.DrainageAreaKm2)
	}
	if a.IndexType != "automatic_network_closest_drainage_area" {
		t.Errorf("IndexType = %q", a.IndexType)
	}
	if a.Measure == nil || *a.Measure != 62.9869 {
		t.Errorf("Measure = %v", a.Measure)
	}
	// The dam sits on the start reach, 62.99% of the way from its downstream end.
	if a.NetworkKm <= 0 || a.NetworkKm >= b.NetworkKm {
		t.Errorf("NetworkKm = %v then %v, want 0 < first < second", a.NetworkKm, b.NetworkKm)
	}
	// The saddle dike is at the upstream end (measure 100) of the third reach
	// of the path, so it is the length of the first two reaches plus that one.
	path, err := f.client().flowlines(ctx, 2045337, 30)
	if err != nil {
		t.Fatal(err)
	}
	var want float64
	for _, fl := range path {
		want += fl.Km
		if fl.COMID == 2051313 {
			break
		}
	}
	if math.Abs(b.NetworkKm-want) > 1e-9 {
		t.Errorf("second NetworkKm = %v, want %v", b.NetworkKm, want)
	}
	if want := *a.Measure / 100 * path[0].Km; math.Abs(a.NetworkKm-want) > 1e-9 {
		t.Errorf("first NetworkKm = %v, want %v", a.NetworkKm, want)
	}
}

func TestUpstreamDefaultDistance(t *testing.T) {
	var q []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = append(q, r.URL.RawQuery)
		fmt.Fprint(w, `{"features":[]}`)
	}))
	defer srv.Close()
	c := NewClient(&Options{NLDIBaseURL: srv.URL})
	if _, err := c.Upstream(ctx, 1, 0); err != nil {
		t.Fatal(err)
	}
	for _, s := range q {
		if s != "distance=150" {
			t.Errorf("query = %q, want distance=150", s)
		}
	}
	if len(q) != 2 {
		t.Errorf("%d NLDI requests, want 2", len(q))
	}
}

const (
	noNameDams = `{"features":[` +
		`{"geometry":{"type":"Point","coordinates":[-84.1,34.2]},"properties":{"identifier":"9","comid":20,"measure":50}},` +
		`{"geometry":{"type":"Point","coordinates":[-84.2,34.3]},"properties":{"identifier":"8","name":null,"comid":10,"measure":10}}]}`
	pathLines = `{"features":[` +
		`{"geometry":{"coordinates":[[-84,34],[-84,34.1]]},"properties":{"nhdplus_comid":10}},` +
		`{"geometry":{"coordinates":[[-84,34.1],[-84,34.2]]},"properties":{"nhdplus_comid":20}}]}`
)

func TestUpstreamMissingFields(t *testing.T) {
	f := &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/10/navigation/UM/ref_dams":  noNameDams,
		"/nldi/comid/10/navigation/UM/flowlines": pathLines,
		// no name anywhere, no drainage areas
		"/geo/collections/dams/items/9": `{"properties":{"name":null,"provider_id":"XX1","drainage_area_sqkm":null,"drainage_area_sqkm_nhdpv2":null,"index_type":"x"}}`,
		// geoconnex has never heard of 8: the NLDI's facts stay
	}}
	got, err := f.client().Upstream(ctx, 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	// 8 is on the start reach, so it comes first despite being listed second.
	if got[0].ID != "8" || got[1].ID != "9" {
		t.Fatalf("order = %s, %s", got[0].ID, got[1].ID)
	}
	if got[1].Name != "" || got[1].DrainageAreaKm2 != nil || got[1].NIDID != "XX1" {
		t.Errorf("dam 9 = %+v", got[1])
	}
	if got[0].NIDID != "" || got[0].Name != "" || got[0].NetworkKm < 0 {
		t.Errorf("dam 8 = %+v", got[0])
	}
}

func TestUpstreamOffPath(t *testing.T) {
	f := &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/10/navigation/UM/ref_dams": `{"features":[` +
			`{"geometry":{"coordinates":[0,0]},"properties":{"identifier":"1","comid":99,"measure":5}},` +
			`{"geometry":{"coordinates":[0,0]},"properties":{"identifier":"2","comid":20}},` +
			`{"geometry":{"coordinates":[0,0]},"properties":{"identifier":"3","comid":20,"measure":5}}]}`,
		"/nldi/comid/10/navigation/UM/flowlines": pathLines,
	}}
	got, err := f.client().Upstream(ctx, 10, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != "3" || got[1].NetworkKm != -1 || got[2].NetworkKm != -1 || got[1].ID != "1" {
		t.Errorf("got %+v, want 3 first and the unmeasurable ones (1, 2) after", got)
	}
}

func TestUpstreamEmpty(t *testing.T) {
	f := &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/10/navigation/UM/ref_dams":  `{"type":"FeatureCollection","features":[]}`,
		"/nldi/comid/10/navigation/UM/flowlines": pathLines,
	}}
	got, err := f.client().Upstream(ctx, 10, 10)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want empty non-nil, nil", got, err)
	}
	for _, h := range f.hits {
		if strings.HasPrefix(h, "/geo/collections/dams/items/") {
			t.Errorf("per-dam lookup with no dams: %s", h)
		}
	}
}

func TestUpstreamUnknownReach(t *testing.T) {
	_, err := (&fake{t: t}).client().Upstream(ctx, 5, 10)
	if !errors.Is(err, ErrUnknownReach) {
		t.Errorf("err = %v, want ErrUnknownReach", err)
	}
	if _, err := (&fake{t: t}).client().Upstream(ctx, 0, 10); err == nil {
		t.Error("COMID 0 gave no error")
	}
}

func TestUpstreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name, path, op string
	}{
		{"ref_dams", "/nldi/comid/2045337/navigation/UM/ref_dams", "ref_dams"},
		{"flowlines", "/nldi/comid/2045337/navigation/UM/flowlines", "flowlines"},
		{"geoconnex", "/geo/collections/dams/items/1098409", "geoconnex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := buford(t)
			f.status[tc.path] = http.StatusBadGateway
			_, err := f.client().Upstream(ctx, 2045337, 30)
			var e *Error
			if !errors.As(err, &e) || e.Op != tc.op || e.Status != http.StatusBadGateway {
				t.Fatalf("err = %#v, want *Error{Op: %q, Status: 502}", err, tc.op)
			}
			if e.Timeout() {
				t.Error("502 reported as timeout")
			}
		})
	}
}

func TestInventory(t *testing.T) {
	inv, err := buford(t).client().Inventory(ctx, "GA00824")
	if err != nil {
		t.Fatal(err)
	}
	if inv.NIDID != "GA00824" || inv.Name != "Buford Dam" || inv.State != "Georgia" || inv.YearCompleted != 1958 {
		t.Errorf("inv = %+v", inv)
	}
	if inv.NIDHeight == nil || *inv.NIDHeight != 231 || inv.DamHeight != nil || *inv.HydraulicHeight != 193 {
		t.Errorf("heights = %v %v %v", inv.NIDHeight, inv.DamHeight, inv.HydraulicHeight)
	}
	if *inv.NormalStorage != 1917000 || *inv.NIDStorage != 2554000 || *inv.MaxStorage != 2554000 || *inv.SurfaceAreaAcres != 47182 {
		t.Errorf("storage = %v %v %v, area %v", *inv.NormalStorage, *inv.NIDStorage, *inv.MaxStorage, *inv.SurfaceAreaAcres)
	}
	if inv.PrimaryPurpose != 9 || fmt.Sprint(inv.Purposes) != "[9 5 6]" {
		t.Errorf("purposes = %d %v", inv.PrimaryPurpose, inv.Purposes)
	}
}

func TestInventoryNotFound(t *testing.T) {
	f := buford(t)
	f.bodies["/nid/dams/ZZ99999/inventory"] = ""
	f.status["/nid/dams/ZZ99999/inventory"] = http.StatusNotFound
	_, err := f.client().Inventory(ctx, "ZZ99999")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	var e *Error
	if _, err := f.client().Inventory(ctx, " "); !errors.As(err, &e) || e.Op != "inventory" {
		t.Errorf("empty id: err = %v", err)
	}
}

func TestInventoryError(t *testing.T) {
	f := buford(t)
	f.status["/nid/dams/GA00824/inventory"] = http.StatusServiceUnavailable
	_, err := f.client().Inventory(ctx, "GA00824")
	var e *Error
	if !errors.As(err, &e) || e.Op != "inventory" || e.Status != 503 {
		t.Errorf("err = %#v", err)
	}
}

func TestInventoryNulls(t *testing.T) {
	f := &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nid/dams/XX1/inventory": `{"nidId":"XX1","name":"Pond","nidHeight":null,"nidStorage":576,"primaryPurposeId":null,"purposeIds":null,"yearCompleted":null}`,
	}}
	inv, err := f.client().Inventory(ctx, "XX1")
	if err != nil {
		t.Fatal(err)
	}
	if inv.NIDHeight != nil || *inv.NIDStorage != 576 || inv.PrimaryPurpose != 0 || len(inv.Purposes) != 0 || inv.YearCompleted != 0 {
		t.Errorf("inv = %+v", inv)
	}
}

func keswick(t *testing.T) *fake {
	return &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/2495224/navigation/UM/ref_dams":  file(t, "kes_ref_dams.json"),
		"/nldi/comid/2495224/navigation/UM/flowlines": file(t, "kes_flowlines_um.json"),
		"/geo/collections/dams/items/1079013":         file(t, "geoconnex_1079013.json"),
		"/geo/collections/dams/items":                 file(t, "kes_bbox.json"),
	}}
}

func byID(ds []Dam) map[string]Dam {
	m := map[string]Dam{}
	for _, d := range ds {
		m[d.ID] = d
	}
	return m
}

func TestUpstreamByLocation(t *testing.T) {
	got, err := keswick(t).client().Upstream(ctx, 2495224, 40)
	if err != nil {
		t.Fatal(err)
	}
	m := byID(got)
	// Shasta has no network index but sits on the river; Keswick is indexed
	// and is in the box too, so it must appear once; Lema and the others are
	// off the river.
	if len(got) != 2 {
		t.Fatalf("got %+v, want Keswick and Shasta", got)
	}
	kes, sh := m["1079013"], m["1079009"]
	if kes.Placed != PlacedNetwork || kes.SnapKm != 0 {
		t.Errorf("Keswick = %+v", kes)
	}
	if sh.Placed != PlacedLocation || sh.NIDID != "CA10186" || sh.Name != "Shasta" {
		t.Errorf("Shasta = %+v", sh)
	}
	if sh.SnapKm >= 1 || sh.DrainageAreaKm2 != nil || sh.IndexType != "" {
		t.Errorf("Shasta snap %v, area %v, index %q", sh.SnapKm, sh.DrainageAreaKm2, sh.IndexType)
	}
	if sh.Measure == nil || *sh.Measure < 0 || *sh.Measure > 100 || sh.COMID == 0 || sh.COMID == 2495224 {
		t.Errorf("Shasta COMID %d measure %v", sh.COMID, sh.Measure)
	}
	if sh.NetworkKm <= kes.NetworkKm || got[0].ID != "1079013" {
		t.Errorf("distances: Keswick %v, Shasta %v; want Keswick first", kes.NetworkKm, sh.NetworkKm)
	}
	// Shasta is the next dam up the river from Keswick.
	if d := sh.NetworkKm - kes.NetworkKm; d < 5 || d > 25 {
		t.Errorf("Shasta is %v km above Keswick", d)
	}
}

func TestUpstreamSnapOption(t *testing.T) {
	f := keswick(t)
	c := f.client()
	c.snapKm = 0.01 // tighter than Shasta's offset
	got, err := c.Upstream(ctx, 2495224, 40)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("got %+v, want only Keswick", got)
	}
	// Even a loose snap doesn't take the unindexed dams below Keswick (Lema,
	// Anderson Cottonwood): they are past the downstream end of the path.
	c.snapKm = 10
	got, err = c.Upstream(ctx, 2495224, 40)
	if err != nil {
		t.Fatal(err)
	}
	if m := byID(got); len(got) != 2 || m["1008520"].ID != "" || m["1079026"].ID != "" {
		t.Errorf("got %+v, want Keswick and Shasta", got)
	}
}

func TestUpstreamBBoxPaging(t *testing.T) {
	f := keswick(t)
	var mu sync.Mutex
	var offsets []string
	feat := func(id, comid string, lon, lat float64) string {
		return fmt.Sprintf(`{"id":%s,"geometry":{"coordinates":[%v,%v]},"properties":{"name":"d%s","provider_id":"P%s","nhdpv2_comid":%s}}`, id, lon, lat, id, id, comid)
	}
	// Two features on the river, reached on different pages; the second page
	// repeats the first page's indexed dam, which is still not duplicated.
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/geo/collections/dams/items" {
			return false
		}
		mu.Lock()
		offsets = append(offsets, r.URL.Query().Get("offset")+"/"+r.URL.Query().Get("limit"))
		mu.Unlock()
		sh := feat("1079009", "null", -122.4192, 40.7186)
		switch r.URL.Query().Get("offset") {
		case "0":
			fmt.Fprintf(w, `{"numberMatched":3,"numberReturned":2,"features":[%s,%s]}`, feat("1079013", `"https://x/2495224"`, -122.4454, 40.612), feat("77", "null", 0, 0))
		default:
			fmt.Fprintf(w, `{"numberMatched":3,"numberReturned":1,"features":[%s]}`, sh)
		}
		return true
	}
	c := f.client()
	c.pageLimit = 2
	got, err := c.Upstream(ctx, 2495224, 40)
	if err != nil {
		t.Fatal(err)
	}
	if m := byID(got); len(got) != 2 || m["1079009"].Placed != PlacedLocation {
		t.Errorf("got %+v", got)
	}
	if len(offsets) < 2 || !slices.Contains(offsets, "2/2") {
		t.Errorf("requests (offset/limit) = %v, want a second page at offset 2", offsets)
	}
}

func TestChunks(t *testing.T) {
	c := NewClient(nil)
	// 10 reaches, each 0.1 degrees of latitude long (about 11 km), end to end.
	var path []flowline
	for i := 0; i < 10; i++ {
		lat := 40 + 0.1*float64(i)
		path = append(path, flowline{COMID: i + 1, Km: 11.1, Coords: [][2]float64{{-100, lat}, {-100, lat + 0.1}}})
	}
	boxes := c.chunks(path)
	if len(boxes) < 3 {
		t.Fatalf("%d boxes for a 111 km path, want several", len(boxes))
	}
	for _, b := range boxes {
		if b.maxLat-b.minLat > chunkDegrees+0.1 {
			t.Errorf("box %+v too tall", b)
		}
	}
	if boxes[0].minLat >= 40 || boxes[len(boxes)-1].maxLat <= 41 {
		t.Errorf("boxes %v don't cover the path with padding", boxes)
	}
}

func TestUpstreamBBoxError(t *testing.T) {
	f := keswick(t)
	f.status["/geo/collections/dams/items"] = http.StatusBadGateway
	_, err := f.client().Upstream(ctx, 2495224, 40)
	var e *Error
	if !errors.As(err, &e) || e.Op != "geoconnex_bbox" || e.Status != http.StatusBadGateway {
		t.Fatalf("err = %#v", err)
	}
}

// edgeFake serves a two-reach path running north from lat 34.0 (reach 1, then
// reach 2, each about 11 km, digitized upstream to downstream as NHD does) and
// the given unindexed dams (name, lat) in the box query.
func edgeFake(t *testing.T, comids [2]string, lats map[string]float64) *Client {
	reach := func(c string, top, bottom float64) string {
		prop := ""
		if c != "" {
			prop = `"nhdplus_comid":` + c
		}
		return fmt.Sprintf(`{"geometry":{"coordinates":[[-84,%v],[-84,%v]]},"properties":{%s}}`, top, bottom, prop)
	}
	var feats []string
	for id, lat := range lats {
		feats = append(feats, fmt.Sprintf(`{"id":%s,"geometry":{"coordinates":[-84,%v]},"properties":{"name":"d","provider_id":"P%s","nhdpv2_comid":null}}`, id, lat, id))
	}
	slices.Sort(feats)
	f := &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/1/navigation/UM/ref_dams":  `{"features":[]}`,
		"/nldi/comid/1/navigation/UM/flowlines": `{"features":[` + reach(comids[0], 34.1, 34.0) + `,` + reach(comids[1], 34.2, 34.1) + `]}`,
		"/geo/collections/dams/items":           fmt.Sprintf(`{"numberMatched":%d,"features":[%s]}`, len(feats), strings.Join(feats, ",")),
	}}
	return f.client()
}

func TestUpstreamLocationBeyondPathEnds(t *testing.T) {
	c := edgeFake(t, [2]string{"1", "2"}, map[string]float64{
		"11": 33.9995, // just below the start reach's downstream end
		"12": 34.2005, // just above the top of the path
		"13": 34.15,   // on the second reach
		"14": 34.0005, // on the start reach, just inside its downstream end
	})
	got, err := c.Upstream(ctx, 1, 40)
	if err != nil {
		t.Fatal(err)
	}
	m := byID(got)
	if len(got) != 2 || m["13"].ID == "" || m["14"].ID == "" {
		t.Fatalf("got %+v, want only dams 13 and 14", got)
	}
	if m["14"].NetworkKm > 0.2 || m["14"].COMID != 1 {
		t.Errorf("dam 14 = %+v, want just inside the downstream end", m["14"])
	}
	if want := 11.1 + 5.5; math.Abs(m["13"].NetworkKm-want) > 0.5 || m["13"].COMID != 2 {
		t.Errorf("dam 13 NetworkKm = %v COMID %d, want about %v on 2", m["13"].NetworkKm, m["13"].COMID, want)
	}
}

func TestUpstreamLocationNoCOMIDs(t *testing.T) {
	// Neither flowline has a COMID (both read 0); the distance must still add
	// up the first reach and not match the first reach by its 0.
	c := edgeFake(t, [2]string{"", ""}, map[string]float64{"13": 34.15})
	got, err := c.Upstream(ctx, 1, 40)
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if want := 11.1 + 5.5; math.Abs(got[0].NetworkKm-want) > 0.5 {
		t.Errorf("NetworkKm = %v, want about %v", got[0].NetworkKm, want)
	}
	if nk := networkKm([]flowline{{Km: 5}, {Km: 5}}, Dam{Measure: new(float64)}); nk != -1 {
		t.Errorf("networkKm matched COMID 0: %v", nk)
	}
}

func TestUpstreamBBoxPagingNoCount(t *testing.T) {
	f := keswick(t)
	var mu sync.Mutex
	var offsets []string
	feat := func(id string, lat float64) string {
		return fmt.Sprintf(`{"id":%s,"geometry":{"coordinates":[-122.4192,%v]},"properties":{"name":"d","provider_id":"P","nhdpv2_comid":null}}`, id, lat)
	}
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/geo/collections/dams/items" {
			return false
		}
		o := r.URL.Query().Get("offset")
		mu.Lock()
		offsets = append(offsets, o)
		mu.Unlock()
		switch o {
		case "0":
			fmt.Fprintf(w, `{"features":[%s,%s]}`, feat("1", 0), feat("2", 0)) // full page, no count
		case "2":
			fmt.Fprintf(w, `{"features":[%s]}`, feat("1079009", 40.7186)) // short page: the last
		default:
			t.Errorf("unexpected offset %s", o)
			fmt.Fprint(w, `{"features":[]}`)
		}
		return true
	}
	c := f.client()
	c.pageLimit = 2
	got, err := c.Upstream(ctx, 2495224, 40)
	if err != nil {
		t.Fatal(err)
	}
	if byID(got)["1079009"].Placed != PlacedLocation {
		t.Errorf("got %+v, want Shasta from the second page", got)
	}
	if !slices.Contains(offsets, "2") {
		t.Errorf("offsets = %v", offsets)
	}
}

func TestInventoryNotFoundIn200(t *testing.T) {
	f := buford(t)
	f.bodies["/nid/dams/ZZ99999/inventory"] = file(t, "nid_notfound.json")
	if _, err := f.client().Inventory(ctx, "ZZ99999"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	// A body that isn't a dam record is a failure, not an unknown dam, and
	// isn't cached.
	f.bodies["/nid/dams/GA00824X/inventory"] = `{"name":"x"}`
	c := f.client()
	var e *Error
	if _, err := c.Inventory(ctx, "GA00824X"); !errors.As(err, &e) || errors.Is(err, ErrNotFound) {
		t.Errorf("body with no id: err = %v, want an *Error", err)
	}
	f.bodies["/nid/dams/GA00824X/inventory"] = `{"nidId":"GA00824X"}`
	if _, err := c.Inventory(ctx, "GA00824X"); err != nil {
		t.Errorf("after the answer recovered: %v", err)
	}
}

func TestSnapKmNotPositive(t *testing.T) {
	for _, v := range []float64{0, -1} {
		if c := NewClient(&Options{SnapKm: v}); c.snapKm != DefaultSnapKm {
			t.Errorf("SnapKm %v gave %v, want default", v, c.snapKm)
		}
	}
	if c := NewClient(&Options{SnapKm: 2.5}); c.snapKm != 2.5 {
		t.Errorf("snapKm = %v", c.snapKm)
	}
}

// sideChannel is a two-reach path running north from lat 34.0. The box query
// holds: dam 1, which the navigation returns; dam 2, indexed to reach 99, off
// the path, but about 10 m from it; and dam 3, indexed to reach 99 too, about
// 3.7 km from it.
func sideChannel(t *testing.T) *fake {
	feat := func(id string, lon, lat float64, comid int) string {
		index := "null"
		if comid != 0 {
			index = fmt.Sprintf(`"https://x/%d"`, comid)
		}
		return fmt.Sprintf(`{"id":%s,"geometry":{"coordinates":[%v,%v]},"properties":{"name":"Dam %s","provider_id":"P%s","nhdpv2_comid":%s,"drainage_area_sqkm_nhdpv2":5,"index_type":"x"}}`, id, lon, lat, id, id, index)
	}
	return &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/10/navigation/UM/ref_dams": `{"features":[{"geometry":{"coordinates":[-84,34.05]},"properties":{"identifier":"1","comid":10,"measure":50}}]}`,
		"/nldi/comid/10/navigation/UM/flowlines": `{"features":[` +
			`{"geometry":{"coordinates":[[-84,34.1],[-84,34]]},"properties":{"nhdplus_comid":10}},` +
			`{"geometry":{"coordinates":[[-84,34.2],[-84,34.1]]},"properties":{"nhdplus_comid":20}}]}`,
		"/geo/collections/dams/items": `{"features":[` + feat("1", -84, 34.05, 10) + `,` +
			feat("2", -84.0001, 34.15, 99) + `,` + feat("3", -84.04, 34.15, 0) + `,` + feat("4", -84.005, 34.15, 99) + `]}`,
	}}
}

func TestUpstreamSideChannelDam(t *testing.T) {
	got, err := sideChannel(t).client().Upstream(ctx, 10, 40)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		// Dam 3, with no index, is 3.7 km away. Dam 4 is indexed to another
		// reach and 0.46 km away: on a tributary, not a side channel.
		t.Fatalf("got %+v, want dam 1 once, then dam 2", got)
	}
	if got[0].Placed != PlacedNetwork {
		t.Errorf("dam 1 = %+v", got[0])
	}
	d := got[1]
	if d.Placed != PlacedLocation || d.COMID != 20 || d.Name != "Dam 2" || d.NIDID != "P2" {
		t.Errorf("dam 2 = %+v", d)
	}
	if d.SnapKm <= 0 || d.SnapKm > 0.02 {
		t.Errorf("SnapKm = %v, want about 0.01", d.SnapKm)
	}
	if d.Measure == nil || math.Abs(*d.Measure-50) > 0.5 || math.Abs(d.NetworkKm-16.7) > 0.2 {
		t.Errorf("Measure %v, NetworkKm %v, want about 50 and 16.7", d.Measure, d.NetworkKm)
	}
	if d.DrainageAreaKm2 != nil || d.IndexType != "" {
		t.Errorf("area %v, index %q: the dam's own index is another reach's", d.DrainageAreaKm2, d.IndexType)
	}
}

func TestUpstreamCache(t *testing.T) {
	f := sideChannel(t)
	c := f.client()
	first, err := c.Upstream(ctx, 10, 40)
	if err != nil {
		t.Fatal(err)
	}
	want := *first[1].Measure
	n := f.requests()

	// Changing a result must not change what is cached.
	first[0].Name = "changed"
	*first[1].Measure = -5
	second, err := c.Upstream(ctx, 10, 40)
	if err != nil || len(second) != 2 {
		t.Fatalf("got %+v, %v", second, err)
	}
	if f.requests() != n {
		t.Errorf("cache hit made %d requests", f.requests()-n)
	}
	if second[0].Name == "changed" || *second[1].Measure != want {
		t.Errorf("cached value was altered: %+v", second)
	}
	*second[1].Measure = -5
	if third, _ := c.Upstream(ctx, 10, 40); *third[1].Measure != want {
		t.Error("changing a cache hit altered the cached value")
	}

	// Another distance or snap distance is another result.
	if _, err := c.Upstream(ctx, 10, 41); err != nil || f.requests() == n {
		t.Errorf("other distance: err %v, %d new requests", err, f.requests()-n)
	}
	n = f.requests()
	c.snapKm = 5
	if got, err := c.Upstream(ctx, 10, 40); err != nil || f.requests() == n || len(got) != 3 {
		t.Errorf("other snap distance: got %d dams, err %v", len(got), err)
	}
}

func TestUpstreamCacheEmpty(t *testing.T) {
	f := &fake{t: t, status: map[string]int{}, bodies: map[string]string{
		"/nldi/comid/10/navigation/UM/ref_dams":  `{"features":[]}`,
		"/nldi/comid/10/navigation/UM/flowlines": pathLines,
	}}
	c := f.client()
	if _, err := c.Upstream(ctx, 10, 10); err != nil {
		t.Fatal(err)
	}
	n := f.requests()
	got, err := c.Upstream(ctx, 10, 10)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want empty non-nil, nil", got, err)
	}
	if f.requests() != n {
		t.Errorf("cache hit made %d requests", f.requests()-n)
	}
}

func TestInventoryCache(t *testing.T) {
	f := buford(t)
	f.bodies["/nid/dams/ZZ99999/inventory"] = file(t, "nid_notfound.json")
	c := f.client()
	first, err := c.Inventory(ctx, "GA00824")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inventory(ctx, "ZZ99999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	n := f.requests()
	*first.NormalStorage = 1
	first.Purposes[0] = 1
	second, err := c.Inventory(ctx, "GA00824")
	if err != nil {
		t.Fatal(err)
	}
	if *second.NormalStorage != 1917000 || second.Purposes[0] != 9 {
		t.Errorf("cached value was altered: %+v", second)
	}
	if _, err := c.Inventory(ctx, "ZZ99999"); !errors.Is(err, ErrNotFound) {
		t.Errorf("cached not-found: err = %v, want ErrNotFound", err)
	}
	if f.requests() != n {
		t.Errorf("cache hits made %d requests", f.requests()-n)
	}
}

func TestErrorsNotCached(t *testing.T) {
	const ref, inv = "/nldi/comid/2045337/navigation/UM/ref_dams", "/nid/dams/GA00824/inventory"
	f := buford(t)
	f.status[ref], f.status[inv] = http.StatusBadGateway, http.StatusBadGateway
	c := f.client()
	if _, err := c.Upstream(ctx, 2045337, 30); err == nil {
		t.Fatal("want an Upstream error")
	}
	if _, err := c.Inventory(ctx, "GA00824"); err == nil {
		t.Fatal("want an Inventory error")
	}
	delete(f.status, ref)
	delete(f.status, inv)
	if got, err := c.Upstream(ctx, 2045337, 30); err != nil || len(got) != 2 {
		t.Errorf("after recovery: %+v, %v", got, err)
	}
	if _, err := c.Inventory(ctx, "GA00824"); err != nil {
		t.Errorf("after recovery: %v", err)
	}
}

func TestCacheNone(t *testing.T) {
	f := buford(t)
	c := f.clientWith(Options{Cache: cache.None})
	call := func() int {
		before := f.requests()
		if _, err := c.Upstream(ctx, 2045337, 30); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Inventory(ctx, "GA00824"); err != nil {
			t.Fatal(err)
		}
		return f.requests() - before
	}
	if a, b := call(), call(); a != b {
		t.Errorf("requests = %d then %d, want the same with no cache", a, b)
	}
}

// ttlStore records the TTL of each write.
type ttlStore struct {
	cache.Store
	ttls []time.Duration
}

func (s *ttlStore) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	s.ttls = append(s.ttls, ttl)
	return s.Store.Set(ctx, key, val, ttl)
}

func TestCacheTTL(t *testing.T) {
	for _, tc := range []struct{ opt, want time.Duration }{{0, DefaultCacheTTL}, {time.Minute, time.Minute}} {
		st := &ttlStore{Store: cache.NewMemory()}
		c := buford(t).clientWith(Options{Cache: st, CacheTTL: tc.opt})
		if _, err := c.Inventory(ctx, "GA00824"); err != nil {
			t.Fatal(err)
		}
		if len(st.ttls) != 1 || st.ttls[0] != tc.want {
			t.Errorf("CacheTTL %v wrote with %v, want %v", tc.opt, st.ttls, tc.want)
		}
	}
}
