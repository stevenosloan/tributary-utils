# anomaly

`anomaly.Client.Query(ctx, window, comids)` returns how unusual the National
Water Model's recent streamflow is for each of a set of river reaches,
compared with that reach's own history for the time of year: the 7-day or
14-day average flow, the flows at the 5th to 95th percentiles, and the
category the average falls in (for example `Below Normal (11th - 25th)`).

Reaches are NHDPlusV2 reaches identified by COMID, the same COMID `gauges`
returns, so it works anywhere on the network, gauge or no gauge. The values are
model output, not measurements; see [modelflow.md](modelflow.md#accuracy).

```go
c := anomaly.NewClient(nil)
rows, err := c.Query(ctx, anomaly.Window14Day, []int{6495864, 6495372})
if err != nil {
	return err
}
for _, r := range rows {
	fmt.Println(r.COMID, r.Category, r.AverageFlow, r.P25, r.P75)
}
```

## Source

NOAA's analysis anomaly map service (an ArcGIS MapServer),
`https://maps.water.noaa.gov/server/rest/services/nwm/ana_anomaly/MapServer`
(`DefaultBaseURL`). Each window is a layer, and a query asks for the rows whose
`feature_id` is in a list:

| Window | Layer | Op (`Error.Op`) |
|--------|-------|-----------------|
| `Window7Day` | 0, 7-day average streamflow percentile | `7day` |
| `Window14Day` | 1, 14-day average streamflow percentile | `14day` |

```
GET /0/query?where=feature_id IN ('6495864','6495372')&outFields=*&returnGeometry=false&f=json
```

`Query` sends the COMIDs in batches of `Options.BatchSize` (default 200, at
most 300, which keeps the request URL under 8 KB), up to 4 batches
in flight at once, and merges the rows, sorted by COMID. Repeated COMIDs are
asked for once. A query can take around 10 seconds, so the default client
allows 60s per request. No API key is needed.

## What comes back

One `Row` per reach the service has a row for:

| Field | Meaning |
|-------|---------|
| `COMID`, `Name`, `StreamOrder`, `HUC6` | The reach. `Name` is often `Unnamed Stream`. `COMID` is 0 when the row's `feature_id` isn't a usable ID (missing, null, not a whole positive number); `Attributes` still has it, and such rows sort first |
| `NWMVersion` | The model version that made the values, e.g. `3.1` |
| `ReferenceTime`, `ValidTime`, `UpdateTime` | UTC. The start of the model run, the time the values are for, and when the service stored them. A time that can't be read is the zero `time.Time` |
| `AverageFlow` | Flow averaged over the window (`average_flow_7day` or `average_flow_14day`) |
| `LatestFlow` | The latest flow |
| `Category` | Where `AverageFlow` falls among the percentiles, in the service's words (`anom_cat_7day` or `anom_cat_14day`) |
| `P5`, `P10`, `P25`, `P75`, `P90`, `P95` | Flows at those percentiles of the reach's history for the time of year |
| `Attributes` | The row exactly as the service returned it, with its own field names, including ones no field maps (`oid`). Numbers are `float64`. Save this to keep the answer verbatim |

A missing or null number is 0 in the typed field and still shows (as null) in
`Attributes`.

### Units

The service labels every flow "cfs" (cubic feet per second), but the labels
are wrong for most of them. `LatestFlow` is in cubic feet per second.
`AverageFlow` and the `P` percentiles appear to be in cubic meters per second.
Values are returned as given, not converted, so don't compare `LatestFlow`
with the percentiles; compare `AverageFlow` with them, as `Category` does. If
you need cubic feet per second, multiply the `AverageFlow` and `P` values by
35.3147 yourself, after checking against a gauge.

### Reaches that are absent

A reach the service has no row for is absent from the result. That isn't an
error, and it has more than one cause:

- The **7-day layer leaves out reaches whose average is in the normal band**,
  between the 25th and 75th percentiles. For a COMID missing from a 7-day
  answer, "normal" is as likely as "not on the model's network". Two reaches on
  one creek, both `Normal (26th - 75th)` in the 14-day layer, had no 7-day
  row.
- The COMID is not on the model's network.

The 14-day layer does carry rows in the normal band, so ask it, or
`modelflow`, if you need to tell these apart.

## Errors

`*Error` reports a failed query: `Op` is the window (`7day`, `14day`, or
`query` for arguments rejected without a request: a window that isn't a
constant, or a COMID that isn't positive), `Status` is the HTTP status (0 when
no response arrived), and `Timeout()` reports whether it timed out, on our side
or as a 504.

The service reports many errors as **HTTP 200** with an `error` object in the
body. `Query` returns those as an `*Error` (with `Status` 200) wrapping a
`*ServiceError` that has the service's `Code`, `Message` and `Details`; use
`errors.As` to read it.

Rows that were cut off are an error too. When a query matches more rows than
the service will send, it answers with `exceededTransferLimit: true` and some
of them; `Query` never returns that partial answer, and a smaller `BatchSize`
avoids it.

If any batch fails, the whole call fails and no rows are returned.

## Retry

A request is retried once after 500ms (cut short if the context ends) when it
times out, gets no response at all (for example a connection the server
dropped), or fails with 500, 502, 503 or 504, either as the HTTP status or as
the code of a service error in a 200 answer. Other failures are not retried:
other statuses such as 400, other service codes, `exceededTransferLimit` and
bodies that don't decode. There are no rate-limit retry options here.
