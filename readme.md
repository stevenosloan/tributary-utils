# tributary-utils

Public Go utilities for Tributary. Standard library only.

## gauges

Given a lat/long, find nearby USGS stream gauges on the same river network, each
tagged upstream or downstream of the point with the distance along the river.
It uses the USGS NLDI (free, no API key).

![Example gauges result for a spot on Amicalola Creek, GA](docs/gauges-example.svg)

### Run it

```sh
go run ./cmd/gauges 34.49466 -84.27372                 # table
go run ./cmd/gauges -links 34.49466 -84.27372          # add waterdata.usgs.gov links
go run ./cmd/gauges -km 50 -json 34.49466 -84.27372    # wider cap, JSON output
go run ./cmd/gauges -svg out.svg 34.49466 -84.27372    # also draw the result
```

Arguments are `<lat> <lon>`. `-km` caps the distance searched along the river
(default 25).

### Use it

```go
c := gauges.NewClient(nil)
res, err := c.Find(ctx, 34.49466, -84.27372, 25)
for _, g := range res.Gauges {
	fmt.Println(g.Direction, g.SiteNo, g.NetworkKm, g.URL)
}
```

`c.Snap(ctx, lat, lon)` only finds the river reach the point lands on (one
request), with `SnapKm` to check it's the stream you meant. `c.Site(ctx,
siteNo)` looks one gauge up by its site number, with its reach COMID.

### Docs

How it works, the algorithm, diagrams, and known limits: [docs/gauges.md](docs/gauges.md).

## readings

The latest value of every series a USGS gauge reports (flow, gage height,
water temperature, and anything else it measures), from the USGS Water Data
API. An API key is optional.

```go
c := readings.NewClient(nil)
got, err := c.Latest(ctx, []string{"01646500"}) // gauges.Gauge.SiteNo values
for _, r := range got["01646500"] {
	fmt.Println(r.Parameter, r.Value, r.Unit, r.Time, r.Discontinued)
}
```

`c.History(ctx, siteNo, parameterCode, start, end)` returns the values a gauge
reported over a time window, `c.Daily(...)` its daily means between two dates,
and `c.Location(ctx, siteNo)` its name, position, drainage area and time zone.
A rate-limited request can be repeated after a wait: see `RateLimitRetries`.

Details: [docs/readings.md](docs/readings.md).

## weather

Current conditions from the National Weather Service stations nearest a
point, with each station's distance and elevation, the same conditions as of
a past time within the last 7 days, and the forecast for the point. NWS is free and keyless but requires a `User-Agent` that identifies
you.

```go
c, err := weather.NewClient(&weather.Options{UserAgent: "(example.com, contact@example.com)"})
obs, err := c.Current(ctx, 34.42, -84.22) // up to 3 stations, nearest first
obs, err = c.At(ctx, 34.42, -84.22, t)     // as of t; weather.ErrTooOld past 7 days
fc, err := c.Forecast(ctx, 34.42, -84.22) // 12-hour periods and the next 24 hours
```

Details: [docs/weather.md](docs/weather.md).

## modelflow

National Water Model streamflow for a river reach, gauged or not, from NOAA's
National Water Prediction Service. Reaches are NHDPlusV2 COMIDs, as `gauges`
returns. The values are a model estimate, not a measurement.

```go
c := modelflow.NewClient(nil) // recent estimate and 18-hour forecast by default
res, err := c.Flow(ctx, 6495864) // err only if the call couldn't be made
if err != nil {
	log.Fatal(err)
}
if run := res.Run(modelflow.ShortRange); run != nil { // nil if that series failed
	fmt.Println(run.ReferenceTime, run.Points[0].Flow, run.Unit)
}
```

Details: [docs/modelflow.md](docs/modelflow.md).

### modelflow/anomaly

How unusual a reach's recent model flow is for the time of year: the 7-day or
14-day average, the percentile bands it is compared with, and the category it
falls in, for any number of COMIDs, from NOAA's analysis anomaly map service.

```go
c := anomaly.NewClient(nil)
rows, err := c.Query(ctx, anomaly.Window14Day, []int{6495864, 6495372})
for _, r := range rows { // reaches the service has no row for are absent
	fmt.Println(r.COMID, r.Category, r.AverageFlow, r.P25, r.P75)
}
```

Details: [docs/anomaly.md](docs/anomaly.md).

## normals

What is normal for a gauge on a calendar day: the 5th to 95th percentiles of
its daily discharge (or another parameter) over the years it has reported,
from the USGS Water Data Statistics API. An API key is optional.

```go
c := normals.NewClient(nil)
series, err := c.DayOfYear(ctx, "02390000", "00060") // one Series per statistic
for _, s := range series {
	fmt.Println(s.Statistic, s.Days["12-14"].Percentiles)
}
years, err := c.WaterYears(ctx, "02390000", "00060") // mean for each water year
```

`WaterYears` returns the yearly means, partial years marked by their sample
counts, for working out a gauge's mean annual flow.

Details: [docs/normals.md](docs/normals.md).

## dams

The dams on the main stem upstream of a river reach (an NHDPlusV2 COMID), with
each one's distance along the river and the network's drainage area at its
site, then a dam's size and purposes from the National Inventory of Dams.

```go
c := dams.NewClient(nil)
found, err := c.Upstream(ctx, 2045337, 0) // 0: the default 150 km; nearest first
for _, d := range found {
	if d.NIDID == "" {
		continue
	}
	inv, err := c.Inventory(ctx, d.NIDID) // storage in acre-feet, heights in feet
	if err == nil && inv.NormalStorage != nil { // nil when the NID has no value
		fmt.Println(d.Name, d.NetworkKm, *inv.NormalStorage, inv.Purposes)
	}
}
```

It only reports; judging whether a dam controls a reach is the caller's job.
Drainage area does not say how big a dam is. Results are cached for a day.

Details: [docs/dams.md](docs/dams.md).

## cache

A small `Store` interface (bytes with a TTL) that `dams`, `modelflow` and
`weather` cache through, with an in-memory default; pass your own to share a
cache.
Details: [docs/cache.md](docs/cache.md).

## License

MIT. See [LICENSE](LICENSE).
