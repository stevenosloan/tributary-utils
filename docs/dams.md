# dams

`dams.Client.Upstream(ctx, comid, distanceKm)` lists the dams on the main stem
above a reach of the NHDPlusV2 network, nearest first, with each one's distance
along the river. `dams.Client.Inventory(ctx, nidID)` then returns a dam's size
and purposes from the National Inventory of Dams (NID). The package only
fetches and reports: it applies no thresholds and doesn't say whether a dam
controls a reach's flow.

```go
c := dams.NewClient(nil)
found, err := c.Upstream(ctx, 2045337, 0) // distanceKm <= 0 means 150
if err != nil {
	return err // dams.ErrUnknownReach if the NLDI doesn't know the COMID
}
for _, d := range found {
	fmt.Println(d.Name, d.NetworkKm, d.DrainageAreaKm2, d.IndexType)
	if d.NIDID == "" {
		continue // geoconnex has no NID id for it
	}
	inv, err := c.Inventory(ctx, d.NIDID)
	if errors.Is(err, dams.ErrNotFound) {
		continue
	}
	if err != nil {
		return err
	}
	fmt.Println(inv.NormalStorage, inv.NIDHeight, inv.PrimaryPurpose, inv.Purposes)
}
```

## Sources

- **NLDI reference dams.** `GET {nldi}/comid/{comid}/navigation/UM/ref_dams?distance={km}`
  returns the dams on the main stem upstream of the reach (UM, "upstream main
  stem"), each placed on the network by its `comid` and `measure`. The same
  navigation for `flowlines` gives the reaches those dams are measured along.
  The base is the NLDI of the `gauges` package. The NLDI's `GRAND` and
  `HILARRI` dam sources are empty; they aren't used.
- **geoconnex reference dams.** `GET https://reference.geoconnex.us/collections/dams/items/{id}?f=json`,
  once per dam, gives the NID id (`provider_id`), the drainage area of the
  NHDPlusV2 network at the dam's reach and how the dam was matched to the
  network.
- **National Inventory of Dams.** `GET https://nid.sec.usace.army.mil/api/dams/{nidId}/inventory`.
  This is the route the NID website itself calls. It is **not documented** and
  may change or disappear; a change shows up as an `*Error` or empty fields.

- **geoconnex reference dams by bounding box** (the location fallback, below):
  `GET https://reference.geoconnex.us/collections/dams/items?f=json&bbox=...&limit=1000&offset=...`.

Each base URL has its own option (`NLDIBaseURL`, `GeoconnexBaseURL`,
`NIDBaseURL`), so tests can point them at fakes. `RateLimitRetries` and
`RateLimitBackoff` repeat a 429 as in `normals`.

## What comes back

`Upstream` returns `[]Dam`, sorted by `NetworkKm`, empty when there are none:

| Field | Meaning |
|-------|---------|
| `ID` | geoconnex reference dam id |
| `NIDID` | NID id such as `GA00824`; empty if geoconnex doesn't know the dam |
| `Name` | may be empty (see quirks) |
| `Lat`, `Lon` | location |
| `COMID`, `Measure` | the reach the dam is indexed to and its place on it (percent along it, 0 at the downstream end); `Measure` is nil if the NLDI gave none |
| `NetworkKm` | distance in km along the main stem from the **downstream end of the reach asked about** to the dam; -1 if the dam's reach isn't on the path or has no `Measure` (those sort last) |
| `Placed` | `dams.PlacedNetwork` ("network"): the reference set indexes the dam to a reach and the NLDI found it; `dams.PlacedLocation` ("location"): found by the fallback below |
| `SnapKm` | for location-placed dams, the distance in km from the dam's point to the reach it was placed on; 0 for network ones |
| `DrainageAreaKm2` | NHDPlusV2 network drainage area at the dam's reach in km2; nil if unknown |
| `IndexType` | how geoconnex matched the dam to the network |

A dam on the reach asked about is at `Measure / 100` of the reach's length;
dams on later reaches add the full length of the reaches between. Distances
come from flowline geometry, so they are good to a few percent, not exact.

`Inventory` returns what the NID holds, in its units: heights in feet
(`NIDHeight`, `DamHeight`, `HydraulicHeight`), storage in acre-feet
(`NIDStorage`, `NormalStorage`, `MaxStorage`), `SurfaceAreaAcres`, and the
purposes as the NID's integer codes (`PrimaryPurpose`, `Purposes`). Values the
NID leaves empty are nil pointers (or 0 for the integers). No unit is
converted. There is no name for each purpose code: this package doesn't
invent one, and the NID has no lookup route we could find.

Examples checked against the live NID: Buford Dam `GA00824` (`NIDHeight` 231
ft, `NormalStorage` 1,917,000 acre-feet, purposes 9, 5, 6) and Fausett Lake
Dam `GA00136` (`NIDStorage` 576 acre-feet).

## Dams with no network index (location fallback)

About a quarter of large dams in the reference set have no NHDPlusV2 index
(`nhdpv2_comid` is null), so the NLDI never lists them: a large dam can be
missing from the navigation while smaller dams around it appear. `Upstream`
therefore also asks geoconnex for the dams inside bounding boxes along the
main-stem path it already fetched, and adds the unindexed ones whose point lies
within `SnapKm` of a path reach (point-to-segment distance, flat-earth
projection).

- **Chunking.** The path is split into runs of consecutive flowlines, each run
  covering at most 0.3 degrees on a side and 25 km of river; its box is padded
  by the snap distance. A 150 km path on a large river is therefore several
  small queries (up to 4 at once), not one big box. Each query asks for 1000
  features and follows `offset` while `numberMatched` says more remain.
  A dam seen in two boxes, or already returned by the navigation, counts once.
- **Snap distance.** `Options.SnapKm`, default `DefaultSnapKm` (1 km). In the
  one case checked a large dam lay 0.06 km from the river while unrelated
  unindexed dams on neighbouring streams lay 3.8 km and more away. Tighter
  risks missing dams whose recorded point sits on an abutment; looser risks
  taking dams on a neighbouring river.
- **What such a dam gets.** `COMID` and `Measure` come from projecting its point
  onto the nearest path reach (0 at the downstream end), so `NetworkKm` is
  computed as for any other dam. `NIDID` and `Name` come from the reference
  record. It has no `DrainageAreaKm2` or `IndexType`: with no network index the
  reference set has no network drainage area for it.
- **Cost.** One request per box, on top of the two NLDI requests and one per
  indexed dam. On a 150 km path above a reach below a large dam, 6 boxes were
  needed.
- **Ends of the path.** A dam beyond the downstream end of the start reach, or
  above the top of the path, is not taken, even within the snap distance: its
  nearest point would only be the end vertex.
- **Errors.** A failed box query fails the call with an `*Error`, `Op`
  `geoconnex_bbox`.

The fallback finds dams that lie on the river, not ones whose point is far from
it; a dam recorded with a badly placed point is still missed.

## Errors

- `ErrUnknownReach`: the NLDI has no such COMID.
- `ErrNotFound`: the NID has no such id.
- `*Error` for anything else, with `Op` (`ref_dams`, `flowlines`, `geoconnex`,
  `geoconnex_bbox` or `inventory`), `Status`, `RetryAfter` (for 429) and `Timeout()`; it
  unwraps to the cause. A failure of any one geoconnex lookup fails the whole
  `Upstream` call, except a 404, which leaves that dam with only what the NLDI
  said of it.

## Quirks

- **Drainage area is not size.** A small lake dam beside a large river is
  indexed to the river's reach and carries the river's drainage area, so
  `DrainageAreaKm2` can't tell large dams from small ones. Use the NID's
  storage and height. `IndexType` says how trustworthy the match is: types
  that compare drainage areas (`automatic_network_closest_drainage_area`,
  `nawqa_on_network_da_match`) are better than `..._no_da_check`, which took
  the closest flowline.
- **Missing names.** The NLDI sends no name for some dams; geoconnex is used
  to fill it in, and `Name` is empty when neither has one.
- **Missing drainage area.** geoconnex can have no NHDPlusV2 drainage area;
  `DrainageAreaKm2` is nil.
- **NID drainage area is not exported.** The NID's own `drainageArea` (square
  miles) is unreliable: a farm pond reports 5352. Use `DrainageAreaKm2`.
- **Many small dams.** The reference dams include every inventoried dam, farm
  ponds and saddle dikes of a larger dam among them (Buford Dam has its own
  dikes listed at about the same drainage area). Filter by NID size.
- **Distance.** `distanceKm <= 0` means 150 km, which finds a dam some 70 km
  above a reach and chained dams on large rivers. The navigation is one
  request whatever the distance, but the geoconnex lookups are one per dam, so
  a long distance on a river with many ponds makes many requests (run up to 8
  at once).
- **Main stem only.** Dams on tributaries, and those on side channels the
  navigation doesn't follow, aren't returned.
