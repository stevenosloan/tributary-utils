# normalcheck

`cmd/normalcheck` measures how well "is the flow high or low for this date"
works when it is based on USGS day-of-year discharge percentiles. Percentiles
turn a flow into a band (low, normal, high) that means the same thing at a
trickle and at a large river. The tool answers three questions about that, one
subcommand each. Like [flowcheck](flowcheck.md) it only measures: nothing in
the packages depends on it.

| Subcommand | Question |
|------------|----------|
| `coverage` | Which gauges have percentiles, and how good are they? |
| `daymean` | How far do instantaneous readings stray from the band of their day's mean? |
| `pairs` | Does a downstream gauge's band follow an upstream gauge's? |
| `record` | (saves data) Keeps the National Water Model data that can't be fetched later. |

## Where the data comes from

| Source | Used for |
|--------|----------|
| USGS Statistics API, `observationNormals` (beta) | Day-of-year discharge percentiles (5, 10, 25, 50, 75, 90, 95) per gauge |
| USGS Water Data API, `daily` collection | Daily mean discharge (statistic `00003`) |
| USGS Water Data API, `monitoring-locations` collection | Name, drainage area, coordinates, time zone |
| `readings.History` | 15-minute discharge |
| `gauges.Find` (NLDI) | River distance between the gauges of a pair |

All three USGS sources are free. Without an api.data.gov key (`-api-key`, or
`$USGS_API_KEY`) the limit is 4,000 requests an hour per IP; USGS answers the
rest with `429` and a `Retry-After` that can be most of an hour. A brief `429`
is retried; each retry waits the longer of the backoff (2 s, then 4, 8 and 16)
and the `Retry-After`. When the retries run out, or
`Retry-After` is longer than they would take, the run stops: it prints one
`USGS rate limit reached` error (with the wait USGS asked for, if given) and
exits non-zero, with no report. Rerun later or pass a key.

A keyless run of the bundled files fits well inside the limit. Estimated
requests to USGS (each gauge's percentiles and a year-range of daily means fit
one page, as do 90 days of 15-minute values; a gauge with several sensors
needs a few more):

| Run | Requests |
|-----|----------|
| `coverage` on `sites.txt` | about 46: a location and a percentiles request per gauge (23) |
| `daymean` on `sites.txt` | about 70 to 100: location, percentiles and 15-minute values per gauge |
| `pairs` on `pairs.txt` | about 50 for the 17 distinct gauges (location, percentiles, 5 years of daily means each), plus NLDI for 11 upstream gauges, roughly 5 to 10 requests each |

The percentiles API returns several series per gauge: percentiles of the daily
Mean, Max and Min, sometimes for several sensors. Max and Min records are often
far shorter. The tool uses the `Mean` series whose median `sample_count` (years
behind a day's percentiles) is largest. Values are matched to percentiles by
the response's `percentiles` array, not by position. A day of the year includes
`02-29`.

Daily means can likewise come as several series for one gauge, for example
when the series ID changed partway through the window. They are merged by
date: each day takes its value from the series with the most values where that
has one, else from the other, so no days are lost. The report counts the series
that contributed (`upstream_series` and `downstream_series` in the `pairs`
JSON, a note in the text) when there is more than one.

If `-timeout` ends the run, the report still prints for the gauges or pairs that
finished, the rest are marked `timed out`, and the exit status is non-zero with
the error on stderr. A rate-limit stop prints no report.

## Bands

Seven bands from the percentiles, NOAA's anomaly categories:

| Band | Flow is |
|------|---------|
| `<=5` | at or below the 5th percentile |
| `6-10` | above the 5th, at or below the 10th |
| `11-25` | above the 10th, at or below the 25th |
| `26-75` | normal |
| `76-90` | above the 75th, at or below the 90th |
| `91-95` | above the 90th, at or below the 95th |
| `>95` | above the 95th |

Short records leave the 5th and 95th percentile (and sometimes others) as
`"nan"` or null. A missing percentile is skipped, which merges the bands
either side of it for that day, so a flow in the merged range has a band the
tool can't pin down: the true band could be one or more bands lower than the
one reported (more than one if several percentiles are missing in a row). Such
a band is called **coarse**: it is reported as the highest of the possible
bands, flagged, and left out of every same/different count; the coarse ones are
reported separately. Nothing is guessed. A day with no
percentiles at all can't be banded and is skipped.

"Within one band" means the band numbers differ by at most one (so `<=5` and
`6-10` are within one; `<=5` and `11-25` are not).

## `normalcheck coverage`

```
normalcheck coverage -sites FILE [-json] [-timeout 5m] [flags]
```

Per gauge, grouped by the label in the sites file: name, drainage area (mi²),
the **years of record** behind the chosen Mean series (minimum and median
`sample_count` over the days of the year, leaving out `02-29`, which has a
sample only every fourth year), how many days of the year lack the
5th or 95th percentile (they will give coarse bands), and how many discharge
percentile series the gauge returned, by statistic name. A gauge with no
percentiles is listed as `no normals`, not as an error. The point is to see,
before trusting any band, which gauges have records long enough.

## `normalcheck daymean`

```
normalcheck daymean -sites FILE [-days 90] [-json] [-timeout 10m] [flags]
```

A band of "the flow today" is easy when it is a daily mean, but the percentiles
are of daily means and what a gauge reports live is the latest 15-minute value.
This measures how much that matters. For each gauge it takes the last `-days`
complete local days (default 90, about 8,600 values per gauge) of 15-minute
discharge from `readings.History`. If the gauge has several series (or its
series ID changed in the window), they are merged by timestamp: each time takes
its value from the series with the most values where that has one, else from
the other; the output says when more than one series contributed. Values are grouped by the gauge's **local day**, from the time zone of
its monitoring location. If the zone can't be determined the days are UTC, and
the output says so for that gauge. The zone follows the location's own record:
a gauge recorded as not using daylight saving time gets a fixed offset (shown
as, for example, `EST`) even where local clocks change, which moves its days by
an hour for part of the year.

`daymean` scores the last `-days` complete local days: it drops today and the
partial first day of the window (by date, whatever their reading counts), and
any day with fewer than 80 of its 96 readings (gaps). For each remaining day the tool
computes the day's mean from the same 15-minute values (so both sides use the
same data), bands it, and bands every reading against that day's percentiles.
It then reports, per gauge and per label:

| Column | Meaning |
|--------|---------|
| DAYS | days scored |
| READINGS | readings compared (not coarse) |
| COARSE | readings left out because a band was coarse |
| DIFF | share of readings in another band than their day's mean |
| FAR | share more than one band away |
| WORST DAY | the day with the most readings off |

A gauge whose flow is steady within a day (a natural stream) scores close to
0%. One whose flow swings within a day scores high: the clearest case is a
hydropower tailwater, where releases switch between a trickle and a flood. For
such a gauge a single reading says little about the day's band, so the
checked-in `sites.txt` includes Buford Dam (02334430), which is expected to be
the worst.

`-json` includes every day's mean, band and counts.

## `normalcheck pairs`

```
normalcheck pairs -pairs FILE [-years 5] [-json] [-timeout 20m] [flags]
```

If an upstream gauge reads "high for the date", is the gauge downstream of it
high as well? Each pair is scored on the daily means of both gauges over the
last `-years` years, each banded against its own gauge's percentiles for that
day of the year. On the days both have a value, with a clear band on each side:

| Column | Meaning |
|--------|---------|
| N | days compared |
| SAME | share of those days with the same band |
| WITHIN1 | share within one band |
| KM | river distance along the mainstem from the upstream gauge; `-` in the text (null in JSON) if unknown |
| DA | drainage-area ratio, downstream over upstream; `-` in the text (null in JSON) if either is unknown |

Days left out because a band was coarse are counted apart (`coarse` in JSON,
noted in the text). `-json` adds the 7x7 confusion count of upstream band (row)
by downstream band (column), in the order of the report's `bands`. Pairs are
printed by label, then by distance (unknown last), with pooled results per
label.

The **distance** comes from `gauges.Find` at the upstream gauge's coordinates
with a 150 km cap: the downstream gauge is looked up in the result by site
number, as a downstream gauge, and its `NetworkKm` is used. If it isn't found
(beyond the cap, or not on the river network), is on a tributary or diversion
so no mainstem distance exists (`NetworkKm` is -1), or is somehow upstream, the
distance is unknown and the reason is given. NLDI is slow (20 s or more per
call is normal), so give a long `-timeout`; each pair's upstream gauge is
looked up once however many pairs it is in, and up to four pairs run at once.

A pair whose data can't be fetched is listed with the error, and the others
still run. Gauges with no percentiles are listed as such, with no numbers.

### Reading the results

- Drainage-area ratio near 1 and a short distance: expect agreement.
  Differences grow as the ratio departs from 1 and the distance grows, because
  a tributary adds flow with its own weather.
- A dam between the gauges (label `reservoir`) or just upstream (`tailwater`)
  decouples them: the downstream flow follows releases, not the upstream
  weather. Low agreement there is the expected result, and shows what the
  measure can't say.
- Large rivers change slowly and agree for most days; headwater streams react
  to rain in hours, so even a day's timing difference moves a band.

## Caveats

- **The pairs test is in-sample.** USGS computes its percentiles from approved
  daily means, which are the same data the `pairs` subcommand compares over its
  last `-years` years (plus provisional recent days). Each gauge's bands are
  therefore fitted to the days being tested, and agreement is a little flattered,
  most for gauges with short records.
- **Instantaneous versus daily mean is about within-day swings**, not about
  error: both sides of `daymean` are the same readings. A high DIFF means the
  band of a single reading is unreliable as a band of the day, mostly where
  flow is managed.
- **Percentiles are of the whole record**, which for a regulated river spans
  periods with different operations (before and after a dam, or a changed
  release schedule).
- The Statistics API is in beta; its response may change.
- Daily values are by the site's local day. Percentile days are the calendar
  day of that local date.

## `normalcheck record`

```
normalcheck record -sites FILE -dir DIR [-timeout 10m] [-nldi-url URL] [-nwps-url URL] [-anomaly-url URL]
```

Checking how well the National Water Model (NWM) says whether flow is high or
low for the date needs its answers from the past, and two sources only serve
the present. `record` saves both, so a later comparison against gauges has
something to compare. Gauge data isn't saved: USGS keeps its history.

1. **NOAA's NWM streamflow anomaly layers** (7-day and 14-day average flow, and
   which percentile band it falls in). The service has the current day only.
2. **The NWM analysis series** of each gauge's reach, through `modelflow`. NWPS
   serves only the last 48 hours, hourly.

It needs no USGS key and makes no USGS calls. For each gauge it finds the reach
COMID through NLDI and keeps it in `DIR/sites.json`, so later runs skip NLDI.
A gauge NLDI can't find is reported and skipped. It prints one line per gauge
(`saved`, `already had` or `error`) and one per layer (`saved`, with the number
of rows and of absent reaches, `updated`, `already had` or `error`). A failure doesn't
stop the rest; the exit status is non-zero only if every gauge and both layers
failed, and a partial failure exits 0 so a scheduled run keeps going. Files are
written to a temporary file and renamed, so a stopped run leaves no half file.

### Files

```
DIR/sites.json                        COMID, gauge name and reach name per site
DIR/nwm/<siteNo>/<referenceTime>.json analysis series, e.g. 20261210T0600Z.json
DIR/anomaly/7day/<date>.json          anomaly layer 0, named by reference date
DIR/anomaly/14day/<date>.json         anomaly layer 1
```

An `nwm` file has the site, label, COMID, reach and gauge names, reference
time, unit and the points (`time`, `flow`). Each run's window overlaps the
previous ones, so nothing is merged when saving; the windows can be stitched
into one hourly series later. A file that exists is not written again.

An `anomaly` file has the layer, `reference_time` and `update_time`, when it
was `fetched_at`, the `requested_comids`, the `rows` (every attribute as the
service returned it) and the `absent_comids`. If rows in one response carry
different reference times, the file is named for the newest and a `note` says
so.

### The anomaly layer

- It is a MapServer, `maps.water.noaa.gov/server/rest/services/nwm/ana_anomaly/MapServer`
  (the FeatureServer path no longer exists). Layer 0 is the 7-day average,
  layer 1 the 14-day. One query per layer asks for all the COMIDs, with
  `feature_id`, a string field, quoted in an `IN` list. It can take about ten
  seconds, so requests have 60 seconds, and a failed one is tried once more.
- **The 7-day layer leaves out reaches in the normal band (26th to 75th
  percentile).** A missing reach there is not an error and not unknown: it
  most likely means normal. The 14-day layer has every reach, with a
  `Normal (26th - 75th)` category and its percentiles (seen 2026-12-10: 7 of
  23 reaches in the 7-day layer, 23 of 23 in the 14-day). `absent_comids`
  records which requested reaches had no row, per layer and reference date.
- **Units are mixed.** `latest_flow` is cfs, but `average_flow_*` and
  `prcntle_*` look like cubic metres per second although the service labels
  them cfs. Values are saved as returned, not converted.
- It is updated once a day: `reference_time` is 00:00 UTC and `update_time`
  about 00:50 UTC. So there is one file per layer per UTC date, and later runs
  that day report `already had`.
- ArcGIS can answer an error with HTTP 200 and a JSON `error` body; that is
  treated as an error, as is a response cut off by the transfer limit.
- A response with no rows has no reference time. It is saved anyway, named by
  the UTC date of the fetch, with no `reference_time`, every requested COMID in
  `absent_comids` and a `note` ("no rows; named by fetch date").
- **The set of sites can change during a day.** If today's file already lists
  every COMID being asked for, `record` makes no anomaly request and reports
  `already had`. If some COMIDs are new, it asks again, adds the new reaches'
  rows and absent COMIDs to the file (keeping the rows already there), updates
  `requested_comids` and reports `updated (+N reaches)`.

### Running it every 6 hours

Run it for two to four weeks, every 6 hours. The analysis series covers 48
hours, so one or even several missed runs still leave no gap in the hourly
series, and a laptop that sleeps through some runs catches up when it wakes.
The anomaly layer changes once a day, so most runs report `already had` for it.

```sh
go build -o normalcheck ./cmd/normalcheck
./normalcheck record -sites cmd/normalcheck/sites.txt -dir ~/normalcheck-data
```

On macOS, a launchd agent such as `~/Library/LaunchAgents/normalcheck.record.plist`
runs it, and runs a missed interval after the machine wakes (cron does not):

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>normalcheck.record</string>
  <key>ProgramArguments</key>
  <array>
    <string>/path/to/normalcheck</string>
    <string>record</string>
    <string>-sites</string><string>/path/to/sites.txt</string>
    <string>-dir</string><string>/path/to/normalcheck-data</string>
  </array>
  <key>StartInterval</key><integer>21600</integer>
  <key>RunAtLoad</key><true/>
</dict>
</plist>
```

Then `launchctl load ~/Library/LaunchAgents/normalcheck.record.plist`.

| Flag | Meaning |
|------|---------|
| `-sites` | sites file (required) |
| `-dir` | data directory, created as needed (required) |
| `-timeout` | overall timeout, default 10m |
| `-nldi-url` | NLDI base URL, default `gauges.DefaultBaseURL` |
| `-nwps-url` | NWPS base URL, default `modelflow.DefaultBaseURL` |
| `-anomaly-url` | anomaly MapServer base URL, default as above |

`record` has no `-json`, `-api-key` or USGS flags.

## Running it

```sh
go run ./cmd/normalcheck coverage -sites cmd/normalcheck/sites.txt
go run ./cmd/normalcheck daymean -sites cmd/normalcheck/sites.txt
go run ./cmd/normalcheck daymean -sites cmd/normalcheck/sites.txt -days 30 -json > daymean.json
go run ./cmd/normalcheck pairs -pairs cmd/normalcheck/pairs.txt
go run ./cmd/normalcheck pairs -pairs cmd/normalcheck/pairs.txt -json > pairs.json
```

A full `pairs` run takes minutes, mostly in NLDI.

| Flag | Subcommands | Meaning |
|------|-------------|---------|
| `-sites` | coverage, daymean | sites file (required) |
| `-pairs` | pairs | pairs file (required) |
| `-days` | daymean | local days of 15-minute data per gauge, default 90 |
| `-years` | pairs | years of daily means to compare, default 5 |
| `-json` | all | JSON output with full detail |
| `-timeout` | all | overall timeout; defaults 5m (coverage), 10m (daymean), 20m (pairs) |
| `-stats-url` | all | Statistics API base URL, default `https://api.waterdata.usgs.gov/statistics/v0` |
| `-usgs-url` | all | Water Data API base URL, default `readings.DefaultBaseURL` |
| `-nldi-url` | pairs | NLDI base URL, default `gauges.DefaultBaseURL` |
| `-api-key` | all | api.data.gov key; defaults to `$USGS_API_KEY` |

## Sites file and pairs file

The sites file is as for flowcheck: one gauge per line, `<siteNo> [label]`,
`#` starts a comment, blank lines are ignored, and a bad line (a site number
that isn't 8 to 15 digits, or a site listed twice) is an error naming the line.

```
02334430 tailwater   # Chattahoochee River at Buford Dam near Buford, GA (hydropower releases)
```

The pairs file has one pair per line: `<upstreamSite> <downstreamSite> [label]`,
with the same comments and checks. The same two sites in the same order twice,
or a site paired with itself, is an error.

```
02334430 02335000 tailwater      # Buford Dam -> Norcross
```

`cmd/normalcheck/sites.txt` is a ready list of 23 gauges (flowcheck's 14, plus
the Chattahoochee River chain from Helen to Atlanta), labelled `headwater`,
`mid`, `large` and `tailwater`. `cmd/normalcheck/pairs.txt` has 14 pairs on the
Chattahoochee (headwater, across a reservoir, below dams), the Yellowstone and
the Delaware (large rivers), and the East Branch of the Delaware (with a
tributary joining between).
