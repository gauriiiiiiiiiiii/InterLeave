# Interleave

[![CI](https://github.com/gauriiiiiiiiiiii/InterLeave/actions/workflows/ci.yml/badge.svg)](https://github.com/gauriiiiiiiiiiii/InterLeave/actions/workflows/ci.yml)

**Find race conditions in your Postgres app, then prove them.**

A customer double-clicks, two requests arrive together, and a coupon that works once gives its discount twice. Tests miss such bugs, because they depend on timing. Interleave makes the bad timing happen on purpose.

It sits between your app and Postgres and works in three steps:

1. **Watch** the SQL of each API request.
2. **Suspect** code that reads, decides, and then writes with nothing protecting the gap.
3. **Prove** it: pause one real request in that gap, run a second one, and check a rule that you wrote.

It finds lost updates, write skew, insert races, and checks that run in a different transaction than the write. In [Redmine](https://www.redmine.org), a real open-source app, it proved two races.

## Try it

You only need Docker. This runs a demo shop with six planted races, proves all of them, and writes `report.html`:

```
./demo/run.sh
```

## Use it on your app

Install it from the [releases](https://github.com/gauriiiiiiiiiiii/InterLeave/releases), tag your queries with a request ID ([how](docs/GUIDE.md#12-use-it-on-your-own-app)), and run:

```
interleave proxy --upstream localhost:5432 --events events.jsonl --control localhost:6434
interleave analyze --database-url postgres://localhost/mydb
interleave confirm --config interleave.yaml -o report.html
```

**Only use a test database: `confirm` resets it before every run.** Interleave is for development and CI, not for production.

## Learn more

The [guide](docs/GUIDE.md) explains everything in simple words: the races, the code, the design, the tests, and the [limits](docs/GUIDE.md#11-what-it-cant-do).

[MIT license](LICENSE)
