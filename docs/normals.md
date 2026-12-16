# normals

`normals.Client.DayOfYear(ctx, siteNo, parameterCode)` returns what is normal
for a USGS gauge on each calendar day: the 5th, 10th, 25th, 50th, 75th, 90th
and 95th percentiles of a parameter's daily values over the years the gauge
has reported. Compare today's reading with the percentiles for today's date to
say whether a stream is high, low or ordinary for the time of year.

```go
c := normals.NewClient(nil) // or &normals.Options{APIKey: key}
series, err := c.DayOfYear(ctx, "02390000", "00060") // discharge
if err != nil {
	return err
}
for _, s := range series {
	d := s.Days["12-14"]
	fmt.Println(s.Statistic, s.Unit, d.Samples, d.Percentiles)
}
```

Site numbers are the `gauges.Gauge.SiteNo` values (a `USGS-` prefix is also
accepted), and parameter codes are USGS's, as in `readings`: `00060` discharge,
`00065` gage height, `00010` water temperature. Percentiles exist only for the
parameters a gauge has a long daily record of, in practice mostly discharge.

## Mean for each water year

`normals.Client.WaterYears(ctx, siteNo, parameterCode)` returns a gauge's
mean for each water year (October 1 to September 30, named by the year it ends
in) of its record. Averaging the yearly means of complete years gives a mean
annual flow, which says how big a river is whatever the season, where the
percentiles above say what is normal for a date.

```go
series, err := c.WaterYears(ctx, "01420500", "00060")
if err != nil {
	return err
}
for _, s := range series {
	if s.Statistic != "Mean" {
		continue
	}
	var sum float64
	var n int
	for _, y := range s.Years {
		if y.Samples >= 365 { // leave out partial years
			sum += y.Value
			n++
		}
	}
	fmt.Printf("mean annual flow %.0f %s over %d years\n", sum/float64(n), s.Unit, n)
}
```

A `YearSeries` has `ID`, `Statistic`, `Unit` as `Series` does, and `Years`
sorted by water year. A `Year` has `WaterYear` (2025 for October 2024 to
September 2025), `Start` and `End` (`YYYY-MM-DD`, as reported), `Samples`
(days of approved values behind the value), `Value` and `Approval`.

- **Partial years are kept.** The first year of a record can start late, and
  the current year, or one whose approved data stops early, ends early. Their
  `Samples` is under 365; filter on it (365 or more is a full year) to average
  only complete years.
- **Approved values only.** The means are drawn from approved daily values, so
  the latest weeks or months are missing until USGS approves them.
- **Missing values.** A year the API sends as `"nan"` or null is left out.
- **Repeats.** A water year that appears twice in a series, in one response or
  across pages, is kept once, with the later value.
- **No data.** As with `DayOfYear`, a gauge without yearly means, including an
  unknown site, gives an empty result, not an error.

## Source

The USGS Water Data Statistics API, `https://api.waterdata.usgs.gov/statistics/v0`
(`DefaultBaseURL`):

| Op (`Error.Op`) | Request |
|-----------------|---------|
| `observationNormals` | `GET /observationNormals?monitoring_location_id=USGS-<site>&parameter_code=<code>&computation_type=percentile&normal_type=DOY` |
| `observationIntervals` | `GET /observationIntervals?monitoring_location_id=USGS-<site>&parameter_code=<code>&interval_type=WY&computation_type=arithmetic_mean` |

The answer is a feature collection with the gauge's series under
`properties.data`, for both. A `next` token in it means there is more; each method sends
it back as `next_token` and joins the pieces of a series that spans pages. It
stops when the token is null, empty or one it has already used, and fails after
100 pages. The API key, if any, goes in the `X-Api-Key` header, and keyless
requests get lower rate limits.

## What comes back

One `Series` per statistic of a time series, sorted by `ID` so results are
stable:

| Field | Meaning |
|-------|---------|
| `ID` | The time series ID. A gauge's sensors are different series; it is the ID `readings.DailyValue.SeriesID` carries, so a daily value can be matched with its own series |
| `Statistic` | Which daily statistic the percentiles describe: `Mean`, `Max` or `Min`. A gauge usually has all three for one sensor, and `Mean` is the one to compare a daily mean against |
| `Unit` | e.g. `ft^3/s` |
| `Days` | `map[string]Day` keyed `MM-DD`, with `02-29` |

A `Day` has `Samples`, how many years of values the percentiles are drawn from
(fewer for young gauges and for `02-29`), and `Percentiles`, `Point{Percentile,
Value}` pairs sorted by percentile. Missing values (`"nan"` or null) are left
out of `Percentiles`, but the day itself stays, so a day whose values are all
missing has its `Samples` and no points. `Max` and `Min` series often have
many such days.

A gauge with no percentiles for the parameter gives an empty result, not an
error. That includes a site number USGS doesn't know: the API answers it with
200 and no features, so an unknown site and a gauge without a long record
can't be told apart here (`readings.Location` can tell them apart).

### Quirks

- **Missing percentiles.** The API sends values and percentiles as strings, and
  writes `nan` (or null) where a percentile couldn't be computed, mostly the
  5th and 95th of the `Max` and `Min` statistics and of `02-29`. Those points
  are left out, so a day can have fewer than seven, and a day with none is
  left out of `Days`. A series with no usable day is left out of the result.
- **Other kinds of normal.** The API also serves percentiles by month and
  other spans, marked by a different `time_of_year_type`. Only
  `day_of_year` values are kept.
- **Not smooth.** Neighbouring days are computed separately from few years, so
  a series isn't smooth from day to day; with `Samples` in the 30s, expect
  noise in the extreme percentiles.

## Errors

`*Error` reports a failed request: `Op` is `observationNormals` or `observationIntervals`, `Status` is
the HTTP status (0 when no response arrived, and for an empty site or
parameter code, which is rejected without a request), and `Timeout()` reports
whether it timed out, on our side or as a 504. The default client allows 30s
per request. `RetryAfter` holds the wait a 429 asked for (0 if none).

## Rate-limit retries

USGS sends no rate-limit headers; the only signal is a 429 whose `Retry-After`
header says how long to wait. By default a 429 is returned at once. To wait it
out:

```go
c := normals.NewClient(&normals.Options{
	RateLimitRetries: 3,               // repeat a request answered with 429 up to 3 times
	RateLimitBackoff: 2 * time.Second, // first wait; the default
})
```

Each repeat waits twice as long as the one before (2s, 4s, 8s), or the
`Retry-After` if that is longer. A `Retry-After` longer than all the waits
together (14s here) gives up at once with the 429 rather than waiting for it,
and a done context ends a wait early, wrapping both the 429 and the context's
error.
