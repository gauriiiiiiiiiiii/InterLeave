# Interleave

**Find race conditions in your Postgres app, then prove them.**

[![CI](https://github.com/gauriiiiiiiiiiii/InterLeave/actions/workflows/ci.yml/badge.svg)](https://github.com/gauriiiiiiiiiiii/InterLeave/actions/workflows/ci.yml)

Say your shop has a coupon that works once. Your code checks that it is unused, marks it as used, and gives the discount. Every test passes.

Then a customer double-clicks. Two requests arrive together, both see "unused", and both get the discount. That is a race condition. It is hard to catch, because it only happens when the timing is just wrong, and by the time you look, the timing is fine again.

Interleave makes the timing wrong on purpose.

## What it does

It sits between your app and Postgres and works in three steps:

1. **Watch.** It records the SQL that each API request sends.
2. **Suspect.** It looks for code that reads something, decides, and then writes, with nothing to protect the gap in between.
3. **Prove.** It sends two real requests, pauses the first one right in that gap, and lets the second one run. Then it checks a rule that you wrote, such as "this coupon has at most one order".

If the rule is broken, you get a report with the exact steps and a suggested fix:

```
1. [CONFIRMED] Lost update in /v1/coupons/redeem
   replayed:   rule broken in 5 of 5 runs
   what goes wrong:
     1. A: SELECT used, discount FROM coupons WHERE code = $1
     2. B: SELECT used, discount FROM coupons WHERE code = $1
     3. B: UPDATE coupons SET used = true WHERE code = $1
     4. A: UPDATE coupons SET used = true WHERE code = $1
```

## Try it

You only need Docker:

```
./demo/run.sh
```

This starts a small shop with six races planted on purpose, and a fixed version of each. Interleave proves all six, shows that the fixes hold, and writes `report.html` for you to open. The first build takes a few minutes. To clean up, run `docker compose down -v`.

## The races it finds

| Race | In plain words | Usual fix |
| --- | --- | --- |
| Lost update | Two requests read the same value, and one overwrites the other | `FOR UPDATE`, or check again in the `UPDATE` |
| Scope bug | The check and the write are in different transactions | Put them in one |
| Insert race | "Is this name free?" Both hear yes, both insert | A unique index |
| Write skew | Two doctors go off call, each trusting that the other stays | `SERIALIZABLE` and retry |

It is not only for toy apps. In [Redmine](https://www.redmine.org), an open-source project tracker, it proved two insert races without any change to Redmine's code.

## Use it on your app

Get a binary from the [releases](https://github.com/gauriiiiiiiiiiii/InterLeave/releases), use the Docker image `ghcr.io/gauriiiiiiiiiiii/interleave`, or run `go install ./cmd/interleave` in a clone (needs Go 1.26 and a C compiler).

Your app has to add a small comment to each query that says which request it belongs to. Then you run:

```
interleave proxy --upstream localhost:5432 --events events.jsonl --control localhost:6434
interleave analyze --database-url postgres://localhost/mydb
interleave confirm --config interleave.yaml -o report.html
```

**`confirm` resets the database before every run, so only use a test database.** The [guide](docs/GUIDE.md#12-use-it-on-your-own-app) goes through each step. In CI, add `--fail-on-race` to make the job fail when a race is confirmed.

## Good to know

- It is a tool for development and CI. Don't put it in front of a production database: there is no TLS between the app and the proxy, and recordings contain your data.
- It can only find races in code that ran while it was watching.
- It understands statements on one table. It skips joins and subqueries, and the report says how many.

## Learn more

[docs/GUIDE.md](docs/GUIDE.md) explains the whole project in simple words: how races happen, how each part of the code works, why it is built this way, [how it was tested](docs/GUIDE.md#9-how-we-know-that-it-works), and [what it can't do](docs/GUIDE.md#11-what-it-cant-do).

To run the tests, use `go test ./...` with Docker running. CI runs them on Postgres 14 to 18.

Licensed under [MIT](LICENSE).
