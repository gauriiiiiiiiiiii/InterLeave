# Interleave

**Find race conditions in your Postgres app, then prove them.**

Two requests arrive at the same moment, both see that a coupon is unused, and the discount is given twice. Tests don't catch such bugs, because they depend on timing, and the timing is hard to repeat.

Interleave is a proxy between your app and Postgres. It records the SQL of each API request, finds patterns that are unsafe when requests overlap, and then **proves** them: it replays two requests, pauses one of them at the worst moment, and checks whether a rule of your business was broken.

```
1. [CONFIRMED] Lost update in /v1/coupons/redeem
   item:       coupons.used
   replayed:   rule broken in 5 of 5 runs
   what goes wrong:
     1. A: SELECT used, discount FROM coupons WHERE code = $1
           (A decides based on this value)
     2. B: SELECT used, discount FROM coupons WHERE code = $1
           (B sees the same value)
     3. B: UPDATE coupons SET used = true WHERE code = $1
           (B finishes and commits)
     4. A: UPDATE coupons SET used = true WHERE code = $1
           (A overwrites B's change without noticing it)
```

## Quick start

You need Docker.

```
./demo/run.sh
```

This runs a demo shop with six planted races and a fixed version of each. Interleave confirms all six races, shows that the six fixes hold, and writes `report.html`. The first build takes a few minutes. Clean up with `docker compose down -v`.

## What it finds

| Race | Example | Usual fix |
| --- | --- | --- |
| Lost update | Read a balance, then write a new one | `FOR UPDATE`, or check again in the `UPDATE` |
| Scope bug | Read and write in different transactions | One transaction |
| Insert race | "Is this name free?", then insert | Unique index |
| Write skew | "Is another doctor on call?", then leave | `SERIALIZABLE` and retry |

It works on real apps, too. In [Redmine](https://www.redmine.org), without changing its code, Interleave confirmed two insert races in 5 of 5 runs each. See the [guide](docs/GUIDE.md#10-a-real-app-redmine), or run `./test/realapp/run.sh`.

## Use it with your app

1. Add a comment with the route and the request ID to each query: `/*route='%2Fcoupons%2Fredeem',req='a81f'*/`. Take the ID from the `X-Request-ID` header. It must be different for each request. Rails can do this [by configuration](test/realapp/additional_environment.rb).
2. Start the proxy, connect your app to port 6433, and send some traffic:
   ```
   interleave proxy --upstream localhost:5432 --events events.jsonl --control localhost:6434
   ```
3. Look for races:
   ```
   interleave analyze --database-url postgres://localhost/mydb
   ```
4. Describe two requests and a rule in `interleave.yaml` ([example](demo/buggyshop/interleave.yaml)), and prove them. This resets the database with your seed script, so only use a test database:
   ```
   interleave confirm --config interleave.yaml -o report.html
   ```

The [guide](docs/GUIDE.md#12-use-it-on-your-own-app) explains each step and all settings.

### Install

With Go 1.26 and a C compiler (the SQL parser is Postgres's own, in C), from a clone of this repository:

```
go install ./cmd/interleave
```

Or build the Docker image with `docker build -t interleave .`

## How it works

```
 your app ── SQL ──> proxy ── same bytes ──> Postgres
                       │ copy
                       ▼
                 events.jsonl ──> analyze ──> report
                                     │            ▲
                                     ▼            │
                                  confirm ────────┘
                  sends two requests, and tells the proxy when to pause
```

The proxy never changes the traffic and never waits for the recording. Analysis uses Postgres's own SQL parser and the unique indexes of your database. [docs/GUIDE.md](docs/GUIDE.md) explains the whole project in simple words.

## Limits

- It is for development and CI, not for production. There is no TLS between the app and the proxy.
- It only sees code that ran while it was recording.
- It understands statements on a single table. Joins and subqueries are skipped, and the report says how many. In Redmine it understood 73% of the statements.
- Recordings contain SQL parameters and single result rows. Use test data.

More in the [guide](docs/GUIDE.md#11-what-it-cant-do). It also says [what the proxy costs](docs/GUIDE.md#what-the-proxy-costs): roughly 0.1 to 0.3 ms per statement.

## Development

```
go test ./...        # needs Docker; POSTGRES_IMAGE=postgres:14 selects another version
./demo/run.sh        # the whole tool in containers
./test/bench/run.sh  # the cost of the proxy
```

Tested with Postgres 14 to 18. Licensed under [MIT](LICENSE).
