// Package dams finds the dams upstream of a river reach and describes them.
//
// Upstream lists the dams on the main stem above a reach of the NHDPlusV2
// network, each with its distance along the river and the drainage area the
// network gives at its site. It uses the NLDI's reference dams (the dams of the
// National Inventory of Dams, placed on the network) to find them, and one
// request to the geoconnex reference dam service per dam for the details. Dams
// the navigation misses, unindexed or indexed to a side channel, are found by
// their location near the path. Inventory then returns a dam's size and purposes
// from the National Inventory of Dams (NID) itself. Results of both are cached
// (Options.Cache).
//
// The package only fetches and reports. Whether a dam controls the flow of a
// reach is for the caller to judge from distance, size and purpose.
package dams

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stevenosloan/tributary-utils/cache"
	"github.com/stevenosloan/tributary-utils/internal/httpx"
	"github.com/stevenosloan/tributary-utils/internal/upstream"
)

const (
	// DefaultNLDIBaseURL is the NLDI, which finds the dams along the network.
	DefaultNLDIBaseURL = "https://api.water.usgs.gov/nldi/linked-data"
	// DefaultGeoconnexBaseURL is the geoconnex reference feature server, which
	// holds the reference dams.
	DefaultGeoconnexBaseURL = "https://reference.geoconnex.us"
	// DefaultNIDBaseURL is the National Inventory of Dams' API. Inventory uses
	// a route its website calls, which is not documented and may change.
	DefaultNIDBaseURL = "https://nid.sec.usace.army.mil/api"
)

// DefaultDistanceKm is how far upstream Upstream looks when asked for 0. It is
// long enough to find a dam some 70 km above a reach, and chained dams on big
// rivers, in the one navigation request any distance costs.
const DefaultDistanceKm = 150

// DefaultCacheTTL is how long Upstream and Inventory keep a result in the
// cache. Dams don't move, and a lookup that isn't cached takes seconds.
const DefaultCacheTTL = 24 * time.Hour

// DefaultSnapKm is how far from the main-stem path a dam the navigation didn't
// return may lie and still be placed on it by location. In the one case
// checked, a large dam's point lay 0.06 km from the river while unrelated dams
// on neighbouring streams lay 3.8 km and more away. Tighter risks missing
// dams whose recorded point sits on an abutment, looser risks picking up dams
// on a neighbouring river.
const DefaultSnapKm = 1

// indexedSnapKm is the snap distance for a dam indexed to a reach the
// navigation didn't follow. Most such dams are on tributaries; the ones wanted
// are on a side channel of the river. In the cases checked, four large dams on
// side channels lay within 0.07 km of the path, and nearly all the small dams
// of tributaries more than 0.25 km away.
const indexedSnapKm = 0.25

// lookupLimit bounds the reference dam requests Upstream has in flight.
const lookupLimit = 8

// Values of Dam.Placed.
const (
	PlacedNetwork  = "network"  // indexed to the network by the reference dam set
	PlacedLocation = "location" // not returned by the navigation; placed by its point lying near the path
)

// chunkDegrees is the largest side, in degrees, of the box one location query
// covers; chunkKm the longest stretch of path one box covers. They keep a box
// small however long the path is.
const (
	chunkDegrees = 0.3
	chunkKm      = 25
)

// defaultPageLimit is the page size of location queries.
const defaultPageLimit = 1000

// maxBBoxPages caps the pages one box follows, as a guard against a server
// that misreports how many features match.
const maxBBoxPages = 100

// ErrUnknownReach is returned by Upstream for a COMID the NLDI doesn't know.
var ErrUnknownReach = errors.New("dams: unknown reach")

// ErrNotFound is returned by Inventory for a NID id the inventory doesn't know.
var ErrNotFound = errors.New("dams: dam not found")

// Error reports a failed request.
type Error struct {
	// Op is the call that failed: "ref_dams" and "flowlines" (NLDI
	// navigations), "geoconnex" (reference dam lookup), "geoconnex_bbox" (location query) or "inventory" (NID).
	Op     string
	Status int // HTTP status; 0 if no response arrived
	// RetryAfter is the wait a 429 response asked for; 0 if it asked for none
	// or the response wasn't a 429.
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string { return fmt.Sprintf("dams: %s: %v", e.Op, e.Err) }

func (e *Error) Unwrap() error { return e.Err }

// Timeout reports whether the call timed out, either waiting on the API or
// with the API answering 504 itself.
func (e *Error) Timeout() bool { return upstream.Timeout(e.Status, e.Err) }

// Options configures a Client.
type Options struct {
	NLDIBaseURL      string       // defaults to DefaultNLDIBaseURL
	GeoconnexBaseURL string       // defaults to DefaultGeoconnexBaseURL
	NIDBaseURL       string       // defaults to DefaultNIDBaseURL
	HTTPClient       *http.Client // defaults to a client with a 30s timeout
	// SnapKm is how far from the main-stem path a dam the navigation didn't
	// return may be and still be placed by location; zero or negative uses
	// DefaultSnapKm. A dam the reference set indexes to another reach must be
	// within 0.25 km, whatever this is.
	SnapKm float64
	// RateLimitRetries is how many times a request an API answers with 429
	// (rate limit hit) is repeated after a wait. 0, the default, never
	// retries and reports the 429 at once.
	RateLimitRetries int
	// RateLimitBackoff is the first wait before a repeat, doubled for each
	// later one, or the response's Retry-After if that is longer; defaults to
	// 2s. Ignored unless RateLimitRetries is positive.
	RateLimitBackoff time.Duration
	// Cache holds Upstream and Inventory results between calls. nil means a new
	// in-memory store; cache.None disables caching.
	Cache cache.Store
	// CacheTTL is how long a result is kept; defaults to DefaultCacheTTL.
	CacheTTL time.Duration
}

// Client queries the NLDI, geoconnex and the NID. It is safe for concurrent
// use.
type Client struct {
	nldi, geo, nid *upstream.Client
	snapKm         float64
	pageLimit      int // location query page size; tests lower it
	ttl            time.Duration
}

func defaultIfNotPositive(v, def float64) float64 {
	if v > 0 {
		return v
	}
	return def
}

// NewClient returns a Client; a nil opts uses defaults.
func NewClient(opts *Options) *Client {
	var o Options
	if opts != nil {
		o = *opts
	}
	store := o.Cache
	if store == nil {
		store = cache.NewMemory()
	}
	ttl := o.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	mk := func(base, def string) *upstream.Client {
		return upstream.New(upstream.Config{
			Base:           cmp.Or(base, def),
			HTTP:           o.HTTPClient,
			Retry:          upstream.NewRetryPolicy(o.RateLimitRetries, o.RateLimitBackoff),
			Cache:          store,
			CacheNamespace: "dams",
			CacheVersion:   "v1",
		})
	}
	return &Client{
		snapKm:    defaultIfNotPositive(o.SnapKm, DefaultSnapKm),
		pageLimit: defaultPageLimit,
		ttl:       ttl,
		nldi:      mk(o.NLDIBaseURL, DefaultNLDIBaseURL),
		geo:       mk(o.GeoconnexBaseURL, DefaultGeoconnexBaseURL),
		nid:       mk(o.NIDBaseURL, DefaultNIDBaseURL),
	}
}

// Dam is a reference dam on the main stem upstream of a reach.
type Dam struct {
	ID    string // geoconnex reference dam id, e.g. "1077199"
	NIDID string // National Inventory of Dams id, e.g. "GA00824"; "" if unknown
	// Name is the dam's name; "" when the NLDI and geoconnex have none, which
	// happens.
	Name     string
	Lat, Lon float64
	// COMID is the NHDPlusV2 reach the dam is indexed to. For a PlacedLocation
	// dam it is instead the path reach nearest its point.
	COMID int
	// Measure is the dam's place on that reach, as NHDPlus measures it: percent
	// along it, 0 at the downstream end and 100 at the upstream end. nil if the
	// NLDI gave none. For a PlacedLocation dam it is computed from the dam's
	// point.
	Measure *float64
	// NetworkKm is the distance along the main stem from the downstream end of
	// the reach asked about, up to the dam. A dam on the reach itself is
	// within the reach's length. It is -1 if the dam's reach isn't on the
	// main-stem path or has no Measure; such dams sort last.
	NetworkKm float64
	// DrainageAreaKm2 is the NHDPlusV2 network's drainage area at the dam's
	// indexed reach, in km2; nil if geoconnex has none, and always nil for a
	// PlacedLocation dam. It is not a measure of the dam's size: a small dam on
	// a pond beside a large river is indexed to the river's reach and carries
	// the river's drainage area.
	DrainageAreaKm2 *float64
	// Placed says how the dam was put on the river: PlacedNetwork if the NLDI's
	// navigation returned it, PlacedLocation if it didn't (the dam has no
	// network index, or is indexed to a reach off the main stem, such as a side
	// channel) and its point lies within the snap distance of the main-stem
	// path. Location-placed dams have COMID and Measure computed from the
	// nearest path reach, and no DrainageAreaKm2 or IndexType: any index of
	// their own describes a different reach.
	Placed string
	// SnapKm is the distance from the dam's point to the reach it was placed
	// on, for PlacedLocation dams; 0 for PlacedNetwork ones.
	SnapKm float64
	// IndexType is how geoconnex matched the dam to the network, e.g.
	// "automatic_network_closest_drainage_area" (picked by comparing the NID's
	// drainage area with the network's, a good match) or
	// "automatic_network_closest_flowline_no_da_check" (nearest flowline only).
	// "" if unknown, and for PlacedLocation dams.
	IndexType string
}

// Upstream returns the dams on the main stem above comid, within distanceKm
// along the river (distanceKm <= 0 uses DefaultDistanceKm), sorted by
// NetworkKm. comid is an NHDPlusV2 COMID. No dams gives an empty result, not
// an error; a COMID the NLDI doesn't know gives ErrUnknownReach.
//
// Distances are measured from the downstream end of the comid reach, so a dam
// on that reach itself is closer than the reach's length. Dams on tributaries
// are not included.
//
// It makes two NLDI requests (dams, and the flowlines they are measured
// along) and one geoconnex request per dam. A reference dam geoconnex doesn't
// know keeps what the NLDI said of it; any other geoconnex failure fails the
// call.
//
// The NLDI misses dams with no network index in the reference set (about a
// quarter of large dams) and dams indexed to a reach the main-stem navigation
// doesn't follow, such as a side channel. Upstream also queries geoconnex by
// bounding box, in chunks along the path, and adds the dams the navigation
// didn't return whose point lies within the client's snap distance
// (Options.SnapKm, and at most 0.25 km for a dam indexed to another reach) of a
// path reach, with Placed "location". A failure of those queries is an *Error
// with Op "geoconnex_bbox".
//
// Results, empty ones included, are cached for Options.CacheTTL. Errors are
// not.
func (c *Client) Upstream(ctx context.Context, comid int, distanceKm float64) ([]Dam, error) {
	if comid <= 0 {
		return nil, &Error{Op: "ref_dams", Err: fmt.Errorf("invalid COMID %d", comid)}
	}
	if distanceKm <= 0 {
		distanceKm = DefaultDistanceKm
	}
	// The result depends on the geoconnex endpoint too, not only the NLDI's,
	// which the key already names.
	key := c.nldi.Key("upstream", strconv.Itoa(comid), formatKm(distanceKm), formatKm(c.snapKm), c.geo.Base())
	var cached []Dam
	if c.nldi.CacheGet(ctx, key, &cached) && cached != nil {
		return cached, nil
	}
	out, err := c.findUpstream(ctx, comid, distanceKm)
	if err != nil {
		return nil, err
	}
	c.nldi.CacheSet(ctx, key, out, c.ttl)
	return out, nil
}

func formatKm(km float64) string { return strconv.FormatFloat(km, 'f', -1, 64) }

// findUpstream is Upstream without the cache.
func (c *Client) findUpstream(ctx context.Context, comid int, distanceKm float64) ([]Dam, error) {
	var (
		feats []feature
		path  []flowline
	)
	err := httpx.Parallel(ctx, 0,
		func(ctx context.Context) (err error) { feats, err = c.refDams(ctx, comid, distanceKm); return },
		func(ctx context.Context) (err error) { path, err = c.flowlines(ctx, comid, distanceKm); return },
	)
	if err != nil {
		return nil, err
	}

	out := make([]Dam, 0, len(feats))
	seen := map[string]bool{}
	for _, f := range feats {
		d := f.dam()
		if d.ID == "" || seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		d.NetworkKm = networkKm(path, d)
		d.Placed = PlacedNetwork
		out = append(out, d)
	}

	lookups := make([]func(context.Context) error, len(out))
	for i := range out {
		lookups[i] = func(ctx context.Context) error { return c.details(ctx, &out[i]) }
	}
	if err := httpx.Parallel(ctx, lookupLimit, lookups...); err != nil {
		return nil, err
	}

	extra, err := c.byLocation(ctx, path, seen)
	if err != nil {
		return nil, err
	}
	out = append(out, extra...)

	slices.SortStableFunc(out, func(a, b Dam) int {
		if (a.NetworkKm >= 0) != (b.NetworkKm >= 0) {
			if a.NetworkKm >= 0 {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.NetworkKm, b.NetworkKm); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// --- NLDI ---

type feature struct {
	Geometry struct {
		Coordinates json.RawMessage `json:"coordinates"`
	} `json:"geometry"`
	Properties struct {
		Identifier string          `json:"identifier"`
		Name       *string         `json:"name"` // may be missing or null
		COMID      json.RawMessage `json:"comid"`
		NHDComid   json.RawMessage `json:"nhdplus_comid"`
		Measure    *float64        `json:"measure"`
	} `json:"properties"`
}

type featureCollection struct {
	Features []feature `json:"features"`
}

func (f feature) dam() Dam {
	d := Dam{
		ID:        f.Properties.Identifier,
		Measure:   f.Properties.Measure,
		COMID:     atoi(f.Properties.COMID),
		NetworkKm: -1,
	}
	if f.Properties.Name != nil {
		d.Name = strings.TrimSpace(*f.Properties.Name)
	}
	var pt [2]float64
	if json.Unmarshal(f.Geometry.Coordinates, &pt) == nil {
		d.Lon, d.Lat = pt[0], pt[1]
	}
	return d
}

// atoi reads a JSON number, or a string holding one; 0 if it is neither.
func atoi(raw json.RawMessage) int {
	n, _ := strconv.Atoi(strings.Trim(strings.TrimSpace(string(raw)), `"`))
	return n
}

func (c *Client) navigate(ctx context.Context, op string, comid int, km float64) (*featureCollection, error) {
	path := fmt.Sprintf("/comid/%d/navigation/UM/%s?distance=%s", comid, op, formatKm(km))
	var fc featureCollection
	status, err := c.nldi.GetJSON(ctx, path, &fc)
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil, ErrUnknownReach
	}
	if err != nil {
		return nil, &Error{Op: op, Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
	}
	return &fc, nil
}

func (c *Client) refDams(ctx context.Context, comid int, km float64) ([]feature, error) {
	fc, err := c.navigate(ctx, "ref_dams", comid, km)
	if err != nil {
		return nil, err
	}
	return fc.Features, nil
}

// flowline is one reach of the main-stem path.
type flowline struct {
	COMID  int
	Km     float64
	Coords [][2]float64 // lon, lat, upstream to downstream
}

// flowlines returns the main-stem path above comid in network order, starting
// with the reach itself.
func (c *Client) flowlines(ctx context.Context, comid int, km float64) ([]flowline, error) {
	fc, err := c.navigate(ctx, "flowlines", comid, km)
	if err != nil {
		return nil, err
	}
	out := make([]flowline, 0, len(fc.Features))
	for _, f := range fc.Features {
		var coords [][2]float64
		if json.Unmarshal(f.Geometry.Coordinates, &coords) != nil {
			continue
		}
		fl := flowline{COMID: atoi(f.Properties.NHDComid), Coords: coords}
		for i := 1; i < len(coords); i++ {
			fl.Km += haversineKm(coords[i-1][1], coords[i-1][0], coords[i][1], coords[i][0])
		}
		out = append(out, fl)
	}
	return out, nil
}

// networkKm is the distance along path from the downstream end of the start
// reach up to the dam: the start reach's length and the full reaches between,
// then the dam's offset into its own reach from that reach's downstream end.
// It follows the same NHDPlus measure convention as the gauges package (0 at a
// reach's downstream end), written out here because that package keeps its
// path arithmetic private. It is -1 if the dam's reach isn't on the path or
// the dam has no measure.
func networkKm(path []flowline, d Dam) float64 {
	if d.Measure == nil {
		return -1
	}
	off := func(fl flowline) float64 { return *d.Measure / 100 * fl.Km }
	var acc float64
	for _, fl := range path {
		if d.COMID != 0 && fl.COMID == d.COMID {
			return acc + off(fl)
		}
		acc += fl.Km
	}
	return -1
}

// segmentKm is the distance from a point to the segment a-b (lon, lat pairs)
// and the fraction t along the segment of the nearest point, using a local
// flat-earth projection, which is fine at flowline scale.
func segmentKm(lat, lon float64, a, b [2]float64) (distKm, t float64) {
	const kmPerDeg = 111.195
	cos := math.Cos(lat * math.Pi / 180)
	px, py := (lon-a[0])*cos*kmPerDeg, (lat-a[1])*kmPerDeg
	bx, by := (b[0]-a[0])*cos*kmPerDeg, (b[1]-a[1])*kmPerDeg
	if l2 := bx*bx + by*by; l2 > 0 {
		t = math.Max(0, math.Min(1, (px*bx+py*by)/l2))
	}
	return math.Hypot(px-t*bx, py-t*by), t
}

// project returns the distance along the flowline from its first (upstream)
// vertex to the point's nearest position, and the distance to the flowline.
// It is +Inf for a flowline with fewer than two vertices.
func (fl flowline) project(lat, lon float64) (alongKm, distKm float64) {
	distKm = math.Inf(1)
	var acc float64
	for i := 1; i < len(fl.Coords); i++ {
		a, b := fl.Coords[i-1], fl.Coords[i]
		segLen := haversineKm(a[1], a[0], b[1], b[0])
		d, t := segmentKm(lat, lon, a, b)
		if d < distKm {
			distKm, alongKm = d, acc+t*segLen
		}
		acc += segLen
	}
	return alongKm, distKm
}

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0088
	rad := math.Pi / 180
	dLat, dLon := (lat2-lat1)*rad, (lon2-lon1)*rad
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

// --- geoconnex ---

type refDam struct {
	Properties struct {
		Name       *string  `json:"name"`
		ProviderID string   `json:"provider_id"`
		NHDDA      *float64 `json:"drainage_area_sqkm_nhdpv2"`
		IndexType  string   `json:"index_type"`
	} `json:"properties"`
}

// details fills d from its geoconnex reference dam.
func (c *Client) details(ctx context.Context, d *Dam) error {
	var r refDam
	status, err := c.geo.GetJSON(ctx, "/collections/dams/items/"+url.PathEscape(d.ID)+"?f=json", &r)
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return &Error{Op: "geoconnex", Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
	}
	p := r.Properties
	d.NIDID = p.ProviderID
	d.DrainageAreaKm2 = p.NHDDA
	d.IndexType = p.IndexType
	if d.Name == "" && p.Name != nil {
		d.Name = strings.TrimSpace(*p.Name)
	}
	return nil
}

// --- NID ---

// Inventory is a dam's record in the National Inventory of Dams, in the units
// the NID reports. Heights, storage and area are nil when the NID has no value.
//
// The NID record's own drainage area is left out on purpose: it is
// unreliable (a farm pond has been seen reporting 5352 square miles). Use
// Dam.DrainageAreaKm2 for the network's.
type Inventory struct {
	NIDID string // e.g. "GA00824"
	Name  string
	// RiverName is the river the NID lists the dam on; it can be empty.
	RiverName string
	State     string
	// YearCompleted is 0 if unknown.
	YearCompleted int
	Lat, Lon      float64

	// Heights are in feet. NIDHeight is the one the NID uses to decide whether
	// a dam belongs in the inventory; the others are as reported, and any can
	// be nil.
	NIDHeight, DamHeight, HydraulicHeight *float64
	// Storage is in acre-feet: NIDStorage is the NID's headline figure,
	// NormalStorage the volume at normal pool and MaxStorage at the top of the
	// dam.
	NIDStorage, NormalStorage, MaxStorage *float64
	// SurfaceAreaAcres is the reservoir's surface area at normal pool.
	SurfaceAreaAcres *float64
	// PrimaryPurpose is the NID's code for the main purpose, 0 if none.
	// Purposes lists all codes, in the NID's order.
	// The codes are the NID's own; this package has no names for them.
	PrimaryPurpose int
	Purposes       []int
}

type inventoryResponse struct {
	NIDID           string   `json:"nidId"`
	FederalID       string   `json:"federalId"`
	Name            string   `json:"name"`
	RiverName       string   `json:"riverName"`
	State           string   `json:"state"`
	YearCompleted   *int     `json:"yearCompleted"`
	Lat             float64  `json:"latitude"`
	Lon             float64  `json:"longitude"`
	NIDHeight       *float64 `json:"nidHeight"`
	DamHeight       *float64 `json:"damHeight"`
	HydraulicHeight *float64 `json:"hydraulicHeight"`
	NIDStorage      *float64 `json:"nidStorage"`
	NormalStorage   *float64 `json:"normalStorage"`
	MaxStorage      *float64 `json:"maxStorage"`
	SurfaceArea     *float64 `json:"surfaceArea"`
	PrimaryPurpose  *int     `json:"primaryPurposeId"`
	PurposeIDs      string   `json:"purposeIds"` // "9;5;6"
	StatusCode      int      `json:"statusCode"` // set on a not-found body
}

// Inventory returns a dam's NID record by its NID id (Dam.NIDID), e.g.
// "GA00824". An id the NID doesn't know gives ErrNotFound; an empty one is an
// *Error without a request.
//
// The NID has no documented API; this uses the route its website calls, which
// may change without notice.
//
// Records, and ids the NID doesn't know, are cached for Options.CacheTTL.
// Other errors are not.
func (c *Client) Inventory(ctx context.Context, nidID string) (*Inventory, error) {
	id := strings.TrimSpace(nidID)
	if id == "" {
		return nil, &Error{Op: "inventory", Err: errors.New("empty NID id")}
	}
	key := c.nid.Key("inventory", id)
	var e inventoryEntry
	if c.nid.CacheGet(ctx, key, &e) {
		if e.NotFound {
			return nil, ErrNotFound
		}
		if e.Inventory != nil {
			return e.Inventory, nil
		}
	}
	inv, err := c.fetchInventory(ctx, id)
	if errors.Is(err, ErrNotFound) {
		c.nid.CacheSet(ctx, key, inventoryEntry{NotFound: true}, c.ttl)
	}
	if err != nil {
		return nil, err
	}
	c.nid.CacheSet(ctx, key, inventoryEntry{Inventory: inv}, c.ttl)
	return inv, nil
}

// inventoryEntry is what Inventory caches: a record, or that there is none.
type inventoryEntry struct {
	Inventory *Inventory
	NotFound  bool
}

// fetchInventory is Inventory without the cache; id is not empty.
func (c *Client) fetchInventory(ctx context.Context, id string) (*Inventory, error) {
	const op = "inventory"
	var r inventoryResponse
	status, err := c.nid.GetJSON(ctx, "/dams/"+url.PathEscape(id)+"/inventory", &r)
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, &Error{Op: op, Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
	}
	if r.StatusCode == http.StatusNotFound { // a not-found error as a 200 body
		return nil, ErrNotFound
	}
	// Not read as "no such dam": the route is undocumented, and an answer that
	// changed shape would hide every dam.
	if r.NIDID == "" && r.FederalID == "" {
		return nil, &Error{Op: op, Status: status, Err: errors.New("answer is not a dam record")}
	}
	inv := &Inventory{
		NIDID:            cmp.Or(r.NIDID, r.FederalID, id),
		Name:             r.Name,
		RiverName:        r.RiverName,
		State:            r.State,
		Lat:              r.Lat,
		Lon:              r.Lon,
		NIDHeight:        r.NIDHeight,
		DamHeight:        r.DamHeight,
		HydraulicHeight:  r.HydraulicHeight,
		NIDStorage:       r.NIDStorage,
		NormalStorage:    r.NormalStorage,
		MaxStorage:       r.MaxStorage,
		SurfaceAreaAcres: r.SurfaceArea,
	}
	if r.YearCompleted != nil {
		inv.YearCompleted = *r.YearCompleted
	}
	if r.PrimaryPurpose != nil {
		inv.PrimaryPurpose = *r.PrimaryPurpose
	}
	for _, s := range strings.Split(r.PurposeIDs, ";") {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			inv.Purposes = append(inv.Purposes, n)
		}
	}
	return inv, nil
}

// --- location fallback ---

type bbox struct{ minLon, minLat, maxLon, maxLat float64 }

func (b bbox) extend(c [2]float64) bbox {
	return bbox{math.Min(b.minLon, c[0]), math.Min(b.minLat, c[1]), math.Max(b.maxLon, c[0]), math.Max(b.maxLat, c[1])}
}

// chunks splits the path into runs of consecutive flowlines, each with a box
// around it widened by the snap distance, so every box stays small.
func (c *Client) chunks(path []flowline) []bbox {
	const kmPerDeg = 111.195
	var (
		out []bbox
		cur bbox
		n   int
		km  float64
	)
	flush := func() {
		if n == 0 {
			return
		}
		padLat := c.snapKm / kmPerDeg
		midLat := (cur.minLat + cur.maxLat) / 2
		padLon := padLat / math.Max(0.01, math.Cos(midLat*math.Pi/180))
		out = append(out, bbox{cur.minLon - padLon, cur.minLat - padLat, cur.maxLon + padLon, cur.maxLat + padLat})
		n, km = 0, 0
	}
	for _, fl := range path {
		if len(fl.Coords) == 0 {
			continue
		}
		next := cur
		if n == 0 {
			next = bbox{fl.Coords[0][0], fl.Coords[0][1], fl.Coords[0][0], fl.Coords[0][1]}
		}
		for _, p := range fl.Coords {
			next = next.extend(p)
		}
		if n > 0 && (next.maxLon-next.minLon > chunkDegrees || next.maxLat-next.minLat > chunkDegrees || km+fl.Km > chunkKm) {
			flush()
			next = bbox{fl.Coords[0][0], fl.Coords[0][1], fl.Coords[0][0], fl.Coords[0][1]}
			for _, p := range fl.Coords {
				next = next.extend(p)
			}
		}
		cur = next
		n++
		km += fl.Km
	}
	flush()
	return out
}

type refDamPage struct {
	NumberMatched  *int `json:"numberMatched"`
	NumberReturned *int `json:"numberReturned"`
	Features       []struct {
		ID       json.RawMessage `json:"id"`
		Geometry struct {
			Coordinates json.RawMessage `json:"coordinates"`
		} `json:"geometry"`
		Properties struct {
			Name       *string `json:"name"`
			ProviderID string  `json:"provider_id"`
			NHDComid   *string `json:"nhdpv2_comid"`
		} `json:"properties"`
	} `json:"features"`
}

// endEpsKm is how close to an end of the path a projection must be to count as
// clamped to it.
const endEpsKm = 0.01

// beyond reports whether the point lies past the flowline's upstream end
// (upstream true) or downstream end, along its end segment's direction.
func (fl flowline) beyond(lat, lon float64, upstream bool) bool {
	n := len(fl.Coords)
	if n < 2 {
		return false
	}
	a, b := fl.Coords[0], fl.Coords[1] // upstream end: past it is before a
	if !upstream {
		a, b = fl.Coords[n-2], fl.Coords[n-1] // downstream end: past it is after b
	}
	cos := math.Cos(lat * math.Pi / 180)
	px, py := (lon-a[0])*cos, lat-a[1]
	bx, by := (b[0]-a[0])*cos, b[1]-a[1]
	dot := px*bx + py*by
	if upstream {
		return dot < 0
	}
	return dot > bx*bx+by*by
}

// byLocation returns the dams near the path, placed on it by their points. skip
// holds the ids of dams the navigation returned, which are left out.
func (c *Client) byLocation(ctx context.Context, path []flowline, skip map[string]bool) ([]Dam, error) {
	boxes := c.chunks(path)
	if len(boxes) == 0 {
		return nil, nil
	}
	pages := make([][]candidate, len(boxes))
	fns := make([]func(context.Context) error, len(boxes))
	for i, b := range boxes {
		fns[i] = func(ctx context.Context) (err error) { pages[i], err = c.damsIn(ctx, b); return }
	}
	if err := httpx.Parallel(ctx, 4, fns...); err != nil {
		return nil, err
	}

	var out []Dam
	for _, cands := range pages {
		for _, d := range cands {
			if skip[d.ID] {
				continue
			}
			skip[d.ID] = true // a dam in two boxes counts once
			best, bestKm, bestAlong := -1, math.Inf(1), 0.0
			for i, fl := range path {
				if along, km := fl.project(d.Lat, d.Lon); km < bestKm {
					best, bestKm, bestAlong = i, km, along
				}
			}
			limit := c.snapKm
			if d.indexed {
				limit = min(limit, indexedSnapKm)
			}
			if best < 0 || bestKm > limit {
				continue
			}
			fl := path[best]
			// A point past either end of the whole path isn't on it: its
			// nearest position is only the end vertex it was clamped to.
			if best == 0 && bestAlong >= fl.Km-endEpsKm && fl.beyond(d.Lat, d.Lon, false) ||
				best == len(path)-1 && bestAlong <= endEpsKm && fl.beyond(d.Lat, d.Lon, true) {
				continue
			}
			m := 0.0
			if fl.Km > 0 {
				m = math.Max(0, math.Min(100, (1-bestAlong/fl.Km)*100))
			}
			d.COMID, d.Measure, d.SnapKm, d.Placed = fl.COMID, &m, bestKm, PlacedLocation
			d.NetworkKm = 0
			// Distance from the start reach's downstream end: the reaches
			// before this one, then the way up it from its downstream end.
			// (Not looked up by COMID, which may be missing.)
			for _, p := range path[:best] {
				d.NetworkKm += p.Km
			}
			d.NetworkKm += math.Max(0, fl.Km-bestAlong)
			out = append(out, d.Dam)
		}
	}
	return out, nil
}

// candidate is a dam in one of the boxes, not yet placed on the path. indexed
// says the reference set puts it on a reach, one the navigation didn't follow.
type candidate struct {
	Dam
	indexed bool
}

// damsIn returns the reference dams in the box, following the pages of the
// answer.
func (c *Client) damsIn(ctx context.Context, b bbox) ([]candidate, error) {
	var out []candidate
	for offset, page := 0, 0; ; page++ {
		if page == maxBBoxPages {
			return nil, &Error{Op: "geoconnex_bbox", Err: fmt.Errorf("more than %d pages", maxBBoxPages)}
		}
		q := fmt.Sprintf("/collections/dams/items?f=json&bbox=%.6f,%.6f,%.6f,%.6f&limit=%d&offset=%d",
			b.minLon, b.minLat, b.maxLon, b.maxLat, c.pageLimit, offset)
		var p refDamPage
		status, err := c.geo.GetJSON(ctx, q, &p)
		if err != nil {
			return nil, &Error{Op: "geoconnex_bbox", Status: status, RetryAfter: upstream.RetryAfter(err), Err: err}
		}
		for _, f := range p.Features {
			id := strings.Trim(strings.TrimSpace(string(f.ID)), `"`)
			var pt [2]float64
			if id == "" || json.Unmarshal(f.Geometry.Coordinates, &pt) != nil {
				continue
			}
			d := Dam{ID: id, NIDID: f.Properties.ProviderID, Lon: pt[0], Lat: pt[1], NetworkKm: -1}
			if f.Properties.Name != nil {
				d.Name = strings.TrimSpace(*f.Properties.Name)
			}
			comid := f.Properties.NHDComid
			out = append(out, candidate{Dam: d, indexed: comid != nil && *comid != ""})
		}
		offset += len(p.Features)
		if len(p.Features) == 0 {
			return out, nil
		}
		if p.NumberMatched != nil {
			if offset >= *p.NumberMatched {
				return out, nil
			}
		} else if len(p.Features) < c.pageLimit {
			return out, nil // no count: a short page is the last
		}
	}
}
