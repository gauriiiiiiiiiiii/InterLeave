# Interleave, explained from the start

This one document explains the whole project: the problem, the ideas, the code, the decisions, and how we know that it works. You only need to know basic SQL and a little Go.

**How to read it**

| You have | Read |
| --- | --- |
| 10 minutes | [The problem](#1-the-problem), [what Interleave does](#2-what-interleave-does), and [how to present it](#how-to-present-the-project) |
| 1 hour | Also [Postgres](#4-background-what-you-need-to-know-about-postgres), [the four races](#5-the-four-races), and [one request, followed through everything](#7-one-request-followed-through-everything). Run the demo. |
| An afternoon | Everything, with the code open next to it. Then answer the [interview questions](#13-interview-questions) aloud before you read the answers. |

**Contents**

1. [The problem](#1-the-problem)
2. [What Interleave does](#2-what-interleave-does)
3. [Try it](#3-try-it)
4. [Background: what you need to know about Postgres](#4-background-what-you-need-to-know-about-postgres)
5. [The four races](#5-the-four-races)
6. [How the code works](#6-how-the-code-works)
7. [One request, followed through everything](#7-one-request-followed-through-everything)
8. [Design decisions, and what else was possible](#8-design-decisions-and-what-else-was-possible)
9. [How we know that it works](#9-how-we-know-that-it-works)
10. [A real app: Redmine](#10-a-real-app-redmine)
11. [What it can't do](#11-what-it-cant-do)
12. [Use it on your own app](#12-use-it-on-your-own-app)
13. [Interview questions](#13-interview-questions)
14. [Words](#14-words)
15. [Ideas for later](#15-ideas-for-later)

---

## 1. The problem

A shop has a coupon, `SAVE50`, that may be used once. The code looks correct:

```
1. SELECT used FROM coupons WHERE code = 'SAVE50'         is it still free?
2. UPDATE coupons SET used = true WHERE code = 'SAVE50'   mark it as used
3. INSERT INTO orders ...                                 give the discount
```

It is correct, as long as requests come one after the other. Now a customer double-clicks, and two requests run at the same time:

```
time   request A                      request B
 │     SELECT used  -> false
 │                                    SELECT used  -> false
 │                                    UPDATE used = true
 │                                    INSERT order (discount)
 │     UPDATE used = true
 ▼     INSERT order (discount)        the coupon was used twice
```

This is a **race condition**: the result depends on timing. Such bugs are hard to deal with for three reasons:

- **Tests don't show them.** A test sends one request at a time.
- **They can't be repeated.** The gap between step 1 and step 2 is about a millisecond. It happens once a week in production, and never on your laptop.
- **A transaction alone does not help.** Many developers believe that `BEGIN ... COMMIT` solves this. With the default settings of Postgres, it does not.

If you remember only one sentence from this guide: **the app decided based on something that was no longer true when it acted.**

## 2. What Interleave does

Interleave sits between your app and Postgres and works in three steps.

```
                                   ┌───────────── confirm ──────────────┐
                                   │ sends two requests                 │
                                   ▼                                    │ pause / release
  your app  ──── SQL ────>  Interleave proxy  ──── same SQL ────>  Postgres
                                   │
                                   │ a copy
                                   ▼
                              events.jsonl  ────>  analyze  ────>  report
```

1. **Record.** The app connects to the proxy instead of Postgres. The proxy passes everything on and writes down each SQL statement.
2. **Analyze.** Interleave looks for dangerous patterns in the recording, such as "read a row, then write it, and nothing protects the gap".
3. **Confirm.** Interleave proves the bug. It sends request A and stops it at the proxy right after its read. While A is stopped, it runs all of request B. Then it lets A go on. Now the bad timing happens every time, not once a week. At the end it checks a business rule that you wrote in SQL, such as "there is at most one order with this coupon".

The third step is what makes the project special. Finding suspicious code is easy to do badly: a tool that only says "maybe" gets ignored. Interleave says "here are two requests that break your rule, 5 out of 5 times".

## 3. Try it

You need Docker. Everything else runs in containers.

```
./demo/run.sh
```

This starts Postgres, the proxy and **BuggyShop**, a small shop with six planted races (`/v1/...`) and a fixed version of each (`/v2/...`). It sends some normal traffic, analyzes it, and tries to break all twelve endpoints. At the end you see:

```
All 6 planted races confirmed, all 6 fixes hold. Open report.html for details.
```

To see the single steps:

```
docker compose up -d --build                                      # start
docker compose run --rm loadgen                                   # normal traffic
docker compose run --rm interleave analyze --database-url postgres://shop:shop@postgres/shop
docker compose run --rm interleave confirm --config /shop/interleave.yaml
docker compose logs proxy                                         # every statement
docker compose down -v                                            # stop and delete the data
```

## 4. Background: what you need to know about Postgres

**Transaction.** A group of statements that all happen or all don't. Outside of `BEGIN`, every statement is its own small transaction. This is called **autocommit**.

**Isolation level.** It says what a transaction sees of others that run at the same time.

| Level | What it means | Which races it stops |
| --- | --- | --- |
| `READ COMMITTED` (the default) | Every statement sees what is committed at that moment. Two `SELECT`s in one transaction can give different answers. | none of the four |
| `REPEATABLE READ` | The transaction sees one fixed picture of the data. If it updates a row that somebody else changed since then, it fails with error `40001`. | lost update |
| `SERIALIZABLE` | The result is the same as if the transactions had run one after the other. If that is impossible, one of them fails with `40001` and the app must try again. | lost update, write skew, insert race |

None of them stops a scope bug, because there the read and the write are in two different transactions.

**Row lock.** An `UPDATE` locks the row until its transaction ends. `SELECT ... FOR UPDATE` takes the same lock while reading. A normal `SELECT` takes no such lock and never waits for one. That is why both requests can read `used = false`.

**The wire protocol.** The app and Postgres talk over TCP in messages. Each message is one type byte, four bytes of length, and a body:

```
 'Q'  00 00 00 0D  "SELECT 1\0"
 type    length        body
```

There are two ways to run a query:

- **Simple:** the app sends `Query` with the SQL text. Postgres answers with rows, `CommandComplete` ("UPDATE 1"), and `ReadyForQuery`.
- **Extended:** the app sends `Parse` (SQL with `$1`), `Bind` (the values), `Execute`, and `Sync`. Most drivers do this. Several queries can be sent in one go before reading any answer; this is called **pipelining**.

`ReadyForQuery` carries a status byte: `I` (idle), `T` (in a transaction) or `E` (in a failed transaction). Interleave uses it to know where transactions begin and end.

## 5. The four races

All of them have the same shape: **read, decide, write, and the world changed in between**. BuggyShop has each of them in `demo/buggyshop/`.

### Lost update

Read a row, then write the same row, in one transaction. Example: the coupon above. Also `wallet.go` (read the balance, write the new balance) and `checkout.go` (read the stock, write stock minus one).

This is the buggy code, shortened. It looks fine, and it even uses a transaction:

```go
tx.QueryRow(ctx, `SELECT used, discount FROM coupons WHERE code = $1`, code).Scan(&used, &discount)
if used {
    return conflict("coupon already used")
}
tx.Exec(ctx, `UPDATE coupons SET used = true WHERE code = $1`, code)
```

Three ways to fix it:

```sql
-- check and write in one statement; 0 changed rows means somebody was faster
UPDATE coupons SET used = true WHERE code = $1 AND used = false;

-- lock while reading; the second request waits here
SELECT balance FROM wallets WHERE user_id = $1 FOR UPDATE;

-- let the database compute the new value
UPDATE products SET stock = stock - 1 WHERE id = $1 AND stock > 0;
```

### Scope bug

Read and write are in **different transactions**. `refund.go` even uses `FOR UPDATE`, which looks safe. But the `SELECT` runs in autocommit, so its transaction ends at once, and the lock is gone before the write starts. The fix is one transaction around both.

```
request A                                      request B
SELECT ... FOR UPDATE  -> not refunded
(transaction ends, lock gone)
                                               SELECT ... FOR UPDATE  -> not refunded
                                               BEGIN, refund, COMMIT
BEGIN, refund, COMMIT                          the money was paid back twice
```

### Insert race

Look for a row, don't find it, insert it. `signup.go` checks whether a username is free. You can't lock a row that does not exist, so `FOR UPDATE` does not help. The fix is a **unique index**: the database refuses the second row.

```
request A                                      request B
count users named "gopher"  -> 0
                                               count users named "gopher"  -> 0
                                               INSERT "gopher", COMMIT
INSERT "gopher", COMMIT                        two users with one name
```

### Write skew

Two requests read the same data, and each changes a **different** row. In `oncall.go`, the rule is "at least one doctor is on call". Two doctors are on call. Both want to leave. Both requests count two doctors, so both think it is fine, and each one changes only its own row. No row is written twice, so row locks see no conflict. The fix is `SERIALIZABLE` with a retry, or locking all rows that were counted.

```
request A (doctor 1)                           request B (doctor 2)
count doctors on call  -> 2
                                               count doctors on call  -> 2
                                               doctor 2 leaves, COMMIT
doctor 1 leaves, COMMIT                        nobody is on call
```

### Which fix helps against which race

| Fix | Lost update | Scope bug | Insert race | Write skew |
| --- | --- | --- | --- | --- |
| Check again in the `UPDATE` | yes | yes | no | no |
| `SELECT ... FOR UPDATE` | yes | only together with one transaction | no, there is no row to lock | yes, if it locks all rows that were checked |
| Unique index | no | no | yes | no |
| `REPEATABLE READ` and retry | yes | no | no | no |
| `SERIALIZABLE` and retry | yes | no | yes | yes |

Why not use `SERIALIZABLE` everywhere? Every transaction must then be ready to fail with `40001` and start again, and busy tables fail more often. A check inside the `UPDATE` or a unique index is cheaper and simpler when it fits.

## 6. How the code works

```
cmd/interleave/        the command line: proxy, analyze, confirm, report
internal/protocol/     bytes -> messages -> statements and transactions
internal/proxy/        forwards traffic, gives a copy to the decoder
internal/sqlparse/     what does this SQL read, write and lock?
internal/trace/        events.jsonl, and statements grouped by request
internal/catalog/      tables and unique indexes, read from Postgres
internal/analyze/      the rules that find the four races
internal/gate/         pauses a request between two statements
internal/confirm/      replays two requests and decides who is right
internal/report/       text, JSON and HTML
demo/buggyshop/        the demo app, its traffic and its scenarios
test/e2e/              tests with a real Postgres
test/realapp/          Redmine behind the proxy
test/bench/            how much time the proxy costs
```

A good order to read the code: `framer.go`, `tap.go`, `server.go`, `tracker.go`, `parse.go`, `build.go`, `analyze.go`, `conn.go` (gate), `confirm.go`.

### Proxy (`internal/proxy`)

For each app connection, the proxy opens one connection to Postgres. One goroutine per direction reads bytes, shows them to the **tap**, and writes the same bytes to the other side. This is the heart of the proxy, from `server.go`:

```go
n, readErr := src.Read(buf)
if n > 0 {
    observe(buf[:n])                                  // first show it to the tap
    if _, err := dst.Write(buf[:n]); err != nil {     // then pass it on
        return
    }
}
```

The order of these two calls matters. A query is in the decoder's queue before Postgres has even received it. So its answer can never be in the queue before it.

The most important rule is: **the app must never suffer because of us**.

- Bytes are passed on exactly as they came. They are never decoded and encoded again.
- The tap puts messages into a channel with limited space. If the decoder is too slow and the channel is full, the message is **dropped and counted**. The app never waits for the decoder.
- If our decoder crashes (a Go panic), only the recording of this connection stops. The connection lives on.

This is how the tap drops a message instead of waiting, from `tap.go`. A `select` with a `default` case never blocks:

```go
select {
case t.items <- item{dir: dir, msg: m, at: time.Now(), gap: t.gap, quiet: t.outstanding <= 0}:
    t.gap = false
default:                       // the channel is full
    t.gap = true               // the next message tells the decoder about the hole
    t.counters.dropped.Add(1)
}
```

Passwords are never recorded. Of a result, only the first row is.

**Who runs where.** Three goroutines work for each connection:

| Goroutine | Job | Shares with the others |
| --- | --- | --- |
| App to Postgres | forwards queries, fills the channel | the channel, and a small state behind a mutex |
| Postgres to app | forwards answers, fills the channel | the same |
| Decoder | empties the channel, runs the Tracker, writes events | only the channel; the Tracker belongs to it alone, so it needs no lock |

The mutex in the tap protects two things that must change together: the order of the messages in the channel, and the number of open queries. It is held only for a moment, because the send inside it never waits.

### Framer and Tracker (`internal/protocol`)

TCP is a stream. One read can return half a message, or three and a half. The **Framer** collects bytes until a message is complete. It reads the type and the length from the first five bytes, and then knows how many bytes are still missing. It keeps at most 64 KB of a message, so a huge value can't fill the memory. The app still gets all of it.

The **Tracker** finds out which answer belongs to which query. Postgres always answers in order, so a queue is enough: a query goes in at the back, and the next answer belongs to the query at the front. There are two special cases. One simple query can hold several statements. And after an error, Postgres skips everything up to the next `Sync`, so the Tracker does the same.

What if a message was dropped? Then the Tracker can't be sure any more which answer belongs to what. It stops reporting, writes a `gap` event, and waits until the connection is quiet, which means that every query has been answered. Then it starts again. **A missing trace is better than a wrong one.**

### SQL parser (`internal/sqlparse`)

It uses `pg_query_go`, which is the real parser of Postgres as a library. For each statement it finds out the table, the columns read and written, conditions of the form `column = value`, locks, and whether a new value is computed from the old one (`stock = stock - 1`).

It only understands statements on **one table**. Joins and subqueries are marked as `unknown` with a reason. The report always says how many statements were understood. Guessing would lead to wrong findings.

It also reads the **request tag**, a comment that the app adds to each query:

```sql
SELECT used FROM coupons WHERE code = $1 /*route='%2Fv1%2Fcoupons%2Fredeem',req='a81f'*/
```

### Traces (`internal/trace`)

This step groups statements by request. The tag names the request. `BEGIN` and `COMMIT` usually have no tag, so a transaction belongs to the request of its tagged statements. Without any tags, a pause of 50 ms on a connection starts a new request. That is a guess, so such findings get low confidence.

### Analyzer (`internal/analyze`)

For each write in a request, it looks back for the latest read that the write depends on.

| Finding | Read and write | It is fine if |
| --- | --- | --- |
| Lost update | same row, same transaction | the read locks; the `UPDATE` checks again or computes the value itself; the level is at least `REPEATABLE READ` |
| Scope bug | same row or set, different transactions | the `UPDATE` checks again |
| Write skew | a set of rows (or another row), then a write that changes what was checked | the read locks; the level is `SERIALIZABLE` |
| Insert race | nothing found, then an insert of the same values | a unique index covers the checked columns; the level is `SERIALIZABLE` |

The hard part is the word "same". `WHERE id = 5` is one row only if `id` is unique, so the analyzer needs the unique indexes from Postgres. And apps often read by one column and write by another: `SELECT id, used ... WHERE code = 'SAVE50'`, then `UPDATE ... WHERE id = 3`. Because the proxy records the result row, the analyzer knows that this coupon has the id 3.

Each finding has a **confidence**. It goes down if the app read `SELECT *` (perhaps it never used the column), if a set of rows is involved, or if requests were guessed.

### Gate (`internal/gate`)

Pausing needs a different way of forwarding. The normal decoder works on a copy and can be late; when it sees the read, the write may already be gone. So with `--control`, the proxy forwards **message by message**, and each message asks the gate first.

A breakpoint says: "in request X, after the read with this fingerprint, stop before the next statement". A **fingerprint** is a hash of a statement without its values.

The gate holds a message simply by not returning from the function that was asked. The goroutine waits on channels, and the bytes stay in the proxy:

```go
select {
case <-p.open:     // released by the confirmer, or timed out
case <-c.done:     // the connection is gone
}
```

Details that matter:

- `BEGIN` and `COMMIT` are let through. Otherwise the lock of an autocommit read would still be held while B runs, and a scope bug would look safe.
- The request counts as paused only after Postgres has answered the read. Then the read has surely happened.
- The timeout is inside the proxy. If the confirm command crashes, nothing stays locked.

### Confirmer (`internal/confirm`)

One run looks like this:

```
1. reset the data with the seed script, and check that the rule holds
2. set the breakpoint, send request A, wait until A is paused
3. send request B
      B finishes               -> go on
      B waits for a lock of A  -> A is protected, go on
4. release A, wait for both
5. check the rule
```

| Result | When |
| --- | --- |
| **confirmed** | the rule is broken |
| **safe** | B had to wait for a lock of A, and the rule holds |
| **not reproduced** | the timing was forced, and the rule holds anyway, for example because Postgres rejected A with an error |
| **inconclusive** | the timing could not be forced; the report says why |

To find out whether B waits for A, it asks Postgres every 10 ms. `pg_blocking_pids(pid)` returns the connections that block another one. A is the only request that is paused, so whoever A blocks is B:

```sql
SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pg_blocking_pids(pid) && $1::int[])
```

Every wait has a time limit, 5 seconds by default.

## 7. One request, followed through everything

`POST /v1/coupons/redeem` with the ID `a81f`:

1. The shop runs `BEGIN`, `SELECT used, discount ...`, `UPDATE ...`, `INSERT ...`, `COMMIT`. Each query gets the tag with `a81f`.
2. `relay` in `server.go` reads the bytes of the `SELECT`. `tap.observe` gives them to the Framer, which emits `Parse`, `Bind`, `Execute` and `Sync` messages. They go into the channel, and the bytes go to Postgres.
3. The decoder goroutine takes the messages out. The Tracker remembers the SQL and the value `SAVE50`. When `CommandComplete` with "SELECT 1" comes back, it emits an event: this SQL, these values, one row, `used = f`.
4. The event becomes one line in `events.jsonl`.
5. `analyze` reads the file. `trace.Build` puts the three statements into one trace for `a81f`, all in the same transaction.
6. The analyzer looks at the `UPDATE`, goes back, and finds the `SELECT` of the same row. No lock, no second check, level `READ COMMITTED`: lost update.
7. `confirm` finds the scenario for this endpoint in `interleave.yaml` and replays it five times. Each time there are two orders with `SAVE50`. The rule says at most one. **Confirmed.**

## 8. Design decisions, and what else was possible

| Decision | Alternative | Why this one |
| --- | --- | --- |
| A proxy | Wrap the database driver | A wrapper works for one language. A proxy works for every app. |
| | Read the Postgres logs, or sniff packets | They can watch, but they can't stop a request. |
| Forward raw bytes, decode a copy | Decode and encode again | A bug in our code could change the app's data. |
| Drop whole messages when full | Wait | The app would get slow. |
| | Drop raw bytes | One lost piece, and it is unknown where the next message starts, for the rest of the connection. |
| | Unlimited queue | A slow decoder would use up all memory. |
| Transaction borders from the status byte | Look for `BEGIN` and `COMMIT` in the text | `COMMIT` in a failed transaction is really a rollback. Postgres knows better than the text. |
| Parse SQL after recording | Parse in the proxy | The proxy stays small and fast, and an old recording can be analyzed again with better rules. |
| The real Postgres parser | Regular expressions, or an own parser | SQL is too complex. The price is cgo: building needs a C compiler. |
| One pause point (A stops, all of B runs, A goes on) | Stop both requests after their reads | This is the shortest bad order for all four races, and "B is blocked" has a clear meaning. |
| `pg_blocking_pids` | Read `pg_locks` ourselves | It already knows all the rules about which locks conflict. |
| The seed script runs before every run | Roll back afterwards | The app commits its own transactions, so nobody else can roll them back. |
| JSON lines in a file | A database | Easy to read, easy to copy, nothing to install. |

**Where the result differs from the first plan.** These points of the first plan changed, because they would not have worked:

- The plan was to copy raw bytes to the decoder and drop them when it is slow. See the table above.
- The coupon example in the plan had no `BEGIN`. By its own definition that is a scope bug, not a lost update. Now the rule is simple: same transaction means lost update, different transactions mean scope bug.
- The analyzer also looks at the isolation level. Without it, the correct `SERIALIZABLE` fix would be reported as a bug.
- A scenario must name its finding if the endpoint has several. This came from the test with Redmine: one endpoint had findings for three tables, and a rule about one table says nothing about the others.
- The measurements were planned as a separate file. They are in this guide, so that there is only one document to read.
- The real app is Redmine and not Saleor. Saleor uses GraphQL, so every request goes to the same URL, and "endpoint" means nothing.

## 9. How we know that it works

| Level | What is tested |
| --- | --- |
| Unit tests | Each package. For example 66 SQL statements for the parser, and 42 cases for the rules of the analyzer, both races and safe code. |
| Fuzzing | The Framer, the Tracker, the SQL parser and the tag parser get random input and must never crash. |
| Real Postgres | Five ways in which a driver can send queries, errors, `COPY`, cancelled queries, 5 MB values. |
| The whole tool | All six planted races are found, and nothing is reported for the fixed versions. All six are confirmed in 5 of 5 runs. No fixed version is. |
| Versions | The tests pass with Postgres 14, 15, 16, 17 and 18. |
| Tests of the tests | We broke about 35 lines on purpose, one at a time (for example "ignore locks"), and checked that a test fails. Where none did, we added one. |
| A real app | Redmine, see below. |

**Bugs that this work found.** They are good stories for an interview, because each one shows a different way of testing:

| Bug | How it was found |
| --- | --- |
| A scenario could blame the wrong code if an endpoint had several findings | running a real app, Redmine |
| The confirmer used an old state of the breakpoint: a race condition in the race detector | a wrong message about why a replay had failed |
| A row that a transaction had just inserted itself was reported as a lost update, although nobody else can see it yet | reading the analyzer again, then a failing test |
| A replayed request followed redirects, so the next page ran under the same request ID and could be paused instead | reading the code again, then a failing test |
| After `INSERT ... ON CONFLICT DO NOTHING`, a lost update was missed. If the row already exists, this statement changes nothing and takes no lock, but the analyzer believed that the row was protected | reading the analyzer again, then a failing test, and two sessions in a real Postgres |
| The analyzer compared every possible write skew with every other one: 4,000 such requests took 7 seconds and 5.6 GB of memory. Now it compares each with one example of each kind, which takes 0.01 seconds and 47 MB | asking "what if the recording is big?", then measuring |
| Starting the proxy twice by mistake failed, because the port was in use, but it had already deleted the recording of the first one | reading the order of the steps at startup |
| When the system had no free file descriptors for a moment, the whole proxy stopped, and all working connections with it | asking what happens to the app if each call fails |
| Go 1.26.0 had 39 known security problems in its standard library | `govulncheck`; fixed by building with 1.26.12 |

Run the tests with `go test ./...`. This needs Docker. `./demo/run.sh` is the test of the whole thing in containers.

### What the proxy costs

`./test/bench/run.sh 8 5` runs `pgbench` directly against Postgres 16 and through the proxy in four modes: plain, with `--events`, with the live log, and with `--control` (no request was paused). There were 8 rounds with 5 seconds per run. Every round runs all modes one after the other, and each number below compares a mode with the direct run of the same round. The table shows the median of the 8 rounds.

| Workload | Direct, p50 | Plain | `--events` | Live log | `--control` | Transactions per second, plain |
| --- | --- | --- | --- | --- | --- | --- |
| 1 client, one `SELECT` | 0.08 ms | +0.09 ms | +0.09 ms | +0.11 ms | +0.09 ms | 47% of direct |
| 8 clients, one `SELECT` | 0.03 ms | +0.22 ms | +0.23 ms | +0.24 ms | +0.22 ms | 16% of direct |
| 8 clients, 7 statements with writes (TPC-B) | 1.5 ms | +1.4 ms | +1.6 ms | +1.8 ms | +1.9 ms | 53% of direct |

No message was dropped in any mode.

**These numbers are rough.** The machine was a MacBook (M1 Pro) on battery in Low Power Mode, with Docker Desktop and other busy containers. It became much slower during the fifth round: the direct TPC-B run fell from 7,200 to 900 transactions per second. That is why each mode is compared with the direct run of the same round. In the first four rounds, which were calm, the `SELECT` rows look the same, and TPC-B costs 1.0 ms more in all four modes. So read the numbers like this:

- One statement costs about 0.1 ms more with one client, and about 0.2 ms more with eight.
- Recording and control cost little compared to plain forwarding. In the calm rounds, the four modes are nearly equal. The larger differences in the last row of the table come from the slow rounds.
- `pgbench` does nothing but talk to the database, so it shows the worst case. An API request with 10 statements gets about 1 to 2 ms slower. That is fine for tests and CI, and one more reason not to use Interleave in production.

For numbers you want to show to others, run the script again on a quiet machine with a power cable.

## 10. A real app: Redmine

[Redmine](https://www.redmine.org) is a project tracker written with Ruby on Rails. `./test/realapp/run.sh` runs the official image behind the proxy and uses it through its REST API and web pages: projects, users, issues, wiki pages and so on. Redmine was not changed. Rails can add the request tags by itself, which takes six lines of configuration.

What happened:

- 20 rounds of the flow, and no request failed. No message was dropped.
- Interleave understood 73% of the SQL statements that touch rows. The rest are joins and subqueries.
- It found 11 insert races with high or medium confidence. It did **not** report the project identifier, because that one has a unique index.
- Two races were confirmed, both in 5 of 5 runs: the same user can be added twice as a watcher of an issue, and a project can get two versions with the same name. In both cases Rails checks in Ruby code that the value is unique, and there is no unique index behind it. The Rails documentation warns about exactly this.

The other findings are only **potential**. Many of them are the same shared code, which saves a user's preferences, seen from different endpoints.

## 11. What it can't do

- **It only sees code that ran.** An endpoint without traffic has no findings. Good traffic, for example from your integration tests, is important.
- **It only understands statements on one table.** See the coverage in the report.
- **It does not see locks inside the app**, such as a mutex, Redis, or Postgres advisory locks. Analysis may report such code. Confirm mode then says *safe* or *inconclusive*, and not *confirmed*.
- **"Check in the app, then subtract in SQL" is not reported.** If the code reads a balance, checks it, and then runs `SET balance = balance - 10` without a condition, no update is lost, but the balance can become negative.
- **A count followed by an insert is only found if the count was zero.** "At most 10 bookings" is not found.
- **`INSERT ... ON CONFLICT DO UPDATE` is seen only as an insert.** If the app reads a balance and then writes the new one this way, the lost update is not found.
- **Settings outside of the recorded SQL are not seen**, for example an isolation level set with `ALTER DATABASE`, or a `search_path` other than `public`. This can give findings that are not real. Confirm mode then says *not reproduced*.
- **Read and write in one pipeline can't be paused.** The result is inconclusive.
- **Two requests with the same ID look like one request.** This happens, for example, when a client retries with the old `X-Request-ID`. The read of one request and the write of the other can then look like a scope bug that does not exist.
- **No TLS** between the app and the proxy. It is a tool for development and CI, **not for production**.
- **The recording contains data**: SQL, parameters, and single result rows. Use test data. The control API has no password, so keep its port private.
- **Confirm mode resets the database** with your seed script. Never point it at data that you need.

## 12. Use it on your own app

**0. Install.** Take a binary from the [releases](https://github.com/gauriiiiiiiiiiii/InterLeave/releases), use the Docker image `ghcr.io/gauriiiiiiiiiiii/interleave`, or run `go install ./cmd/interleave` in a clone, which needs Go 1.26 and a C compiler.

**1. Tag the queries.** Add a comment to each query with the route and the request ID. The request ID must come from the `X-Request-ID` header, and each request needs its own ID. `demo/buggyshop/tag.go` does it in 30 lines of Go. For Rails, copy `test/realapp/additional_environment.rb`.

**2. Record.** Start the proxy, and let the app connect to port 6433 instead of 5432:

```
interleave proxy --upstream localhost:5432 --events events.jsonl --control localhost:6434
```

Then use the app, or run your integration tests.

**3. Analyze.**

```
interleave analyze --database-url postgres://... --min-confidence medium
```

**4. Confirm.** Write an `interleave.yaml` with the two requests and the rule. `demo/buggyshop/interleave.yaml` has many examples.

```yaml
target: http://localhost:8080
database_url: ${DATABASE_URL}           # Postgres itself, not the proxy
control_url: http://localhost:6434
seed: seed.sql                          # puts the data back, before every run

scenarios:
  - name: one coupon, two orders
    request_a: {path: /coupons/redeem, body: {code: SAVE50}}
    invariant: SELECT count(*) <= 1 FROM orders WHERE coupon_code = 'SAVE50'
```

| Field | Meaning |
| --- | --- |
| `request_b` | The other request. Without it, A is sent twice. |
| `endpoint` | The route in the tag, if it is not the path of the request. |
| `finding` | The ID from the report. Needed if the endpoint has several findings. |
| `pause_after` | Pause after this SQL statement instead of using a finding. Good for testing that a fix works. |
| `invariant` | A query that returns `true` as long as everything is fine. |

```
interleave confirm --config interleave.yaml -o report.html
```

**5. Keep it in CI.** With `--fail-on-race`, the command writes the report and then exits with an error if a race was confirmed. After a fix, use `pause_after` in the scenario: the finding is gone, but the test stays.

Only a proved race makes the command fail. A scenario that could not be forced is *inconclusive*, and the command still succeeds, so look at the report when you add a scenario.

```
interleave confirm --config interleave.yaml -o report.html --fail-on-race
```

**Write the rule with care.** Think about what the bug would change. For the wallet, "the sum of all balances stays the same" does not notice two equal transfers to the same person, because both balances lose the same transfer. Interleave checks that the rule holds before the requests run, but it can't know whether the rule would notice the bug. Also look at the HTTP codes in the report. If request B got a 401, for example, it never reached the code that you wanted to test, and the rule holds for the wrong reason.

## 13. Interview questions

### How to present the project

**In 30 seconds.** "Interleave finds race conditions in apps that use Postgres. It is a proxy between the app and the database. It records the SQL of each API request and looks for code that reads something, decides, and then writes, without protecting the gap. Then it proves the bug: it sends two real requests, pauses the first one exactly in that gap, lets the second one run, and checks a business rule. In Redmine, a real open-source app, it proved two races."

**In 2 minutes**, add these four points, in this order:

1. The coupon example. Draw the timeline from [section 1](#1-the-problem).
2. Why a proxy: it works for every language, and only something in the middle can pause a request.
3. The hard part: the app must never wait for the recording. So the decoder works on a copy, and when it is too slow, messages are dropped and counted.
4. The proof: "potential" becomes "confirmed" only when a real rule was broken. If the second request waits for a lock, the code is protected.

**Show it live.** Run `./demo/run.sh` before the interview, because the first build takes minutes. Then open `report.html` and go through one finding. Keep `demo/buggyshop/coupons.go` open and show the buggy version and the fixed one, which are next to each other.

**Numbers to remember**

| | |
| --- | --- |
| Planted races found and confirmed | 6 of 6, each in 5 of 5 runs |
| Fixed versions wrongly confirmed | 0 of 6 |
| Redmine | 73% of the statements understood, 2 races confirmed |
| Cost of the proxy | about 0.1 to 0.2 ms per statement, measured on a busy laptop |
| Postgres versions tested | 14 to 18 |

### About the project

**What is this project, in one sentence?**
A proxy for Postgres that finds race conditions in the SQL of an app, and then proves them by forcing the bad timing.

**Why is that useful? Can't you find races in a code review?**
Sometimes. But each line looks correct, and the bug is in what happens between two lines. With an ORM, you don't even see the SQL. And a reviewer can only say "maybe"; a replay shows it.

**How do you avoid false alarms?**
Locks, conditions, unique indexes and isolation levels are all checked. What is not understood is counted and never guessed. And findings stay "potential" until a replay has broken a real rule.

**Can "confirmed" be wrong?**
Only if the rule is wrong, or if something else changes the data during the run, such as a background job. That is why the data is reset and the rule is checked before each run.

**Can "safe" be wrong?**
It is true for these two requests and this pause. Another path through the same code can still have a race. Tests can show that a bug exists, but not that there is none.

**Is this idea new?**
The analysis is based on known research. The paper *ACIDRain* (Warszawski and Bailis, SIGMOD 2017) finds such anomalies in web apps from their SQL logs, and "scope bug" is close to what it calls a scope-based anomaly. *Feral Concurrency Control* (Bailis and others, SIGMOD 2015) shows that uniqueness checks in ORMs are not safe. Postgres has `isolationtester`, which runs interleavings that you write by hand. Interleave combines the steps: it gets the interleaving from real traffic and forces it on the running app.

**What was the hardest bug?**
The confirmer asked for the state of the breakpoint and then noticed that request A had finished. Between these two steps A had passed the read, so the state was old, and the message was wrong. It was a race condition in the race detector. Now it asks again after A has finished.

**What did the real app teach you?**
One endpoint can have several findings. The first version used the same rule for all of them, so it could have blamed the wrong code. Now the scenario has to name the finding.

### About Postgres

**Why does a transaction not prevent a lost update?**
Under `READ COMMITTED`, a `SELECT` does not lock. Two transactions can read the same value before either writes. The second `UPDATE` waits for the first one, but then it writes a value that was computed from the old data.

**Why is `UPDATE ... SET stock = stock - 1 WHERE stock > 0` safe?**
The `UPDATE` locks the row. If another transaction holds the lock, it waits, then reads the new version of the row and checks the `WHERE` again on that. So it never uses an old value.

**What happens to a lost update under `REPEATABLE READ`?**
The second `UPDATE` waits. When the first transaction commits, Postgres sees that the row changed after the second one took its picture of the data, and stops it with error `40001`. The app has to run the whole transaction again.

**How does `SERIALIZABLE` work?**
Postgres remembers what each transaction has read and written. It does not make anybody wait for that. If the pattern could not have happened one after the other, it stops one transaction with `40001`. Sometimes it stops one that would have been fine, so a retry is always needed.

**What is write skew, and why do row locks not see it?**
Two transactions read the same data and write different rows. No row is written by both, so there is no conflict on a row. `SERIALIZABLE` also keeps track of what was read and stops one of them.

**Why can't `FOR UPDATE` fix the signup race?**
It locks rows that exist. While the name is free, there is no row. A unique index works, because the index itself is the place where both inserts meet.

**What is the difference between `FOR UPDATE` and `FOR SHARE`?**
Only one transaction can hold `FOR UPDATE` on a row, but many can hold `FOR SHARE`. If two hold `FOR SHARE` and both want to update, each waits for the other. That is a deadlock, and Postgres stops one of them.

**Pessimistic or optimistic locking?**
Pessimistic means lock first, as with `FOR UPDATE`. It is good if conflicts are common. Optimistic means check while writing, for example with a `version` column in the `WHERE`, and try again if 0 rows changed. It is good if conflicts are rare.

**Why not use a mutex in the app?**
It only works inside one process. As soon as two copies of the app run, each has its own mutex. The database is the one place that all of them share.

**Would an idempotency key solve the coupon problem?**
Only for the double click, where the same request comes twice. Two different customers with the same coupon have different keys.

### About the proxy, networking and Go

**How do you make sure that the proxy does not slow down or break the app?**
Forwarding and decoding are separate. The copy goes into a channel with a limit, and the send never waits: if the channel is full, the message is dropped and counted. Bytes are never encoded again. A panic in the decoder is caught and only ends the recording. One test blocks the decoder completely and checks that 200 queries still get through.

**You dropped a message. How do you recover?**
Only whole messages are dropped, so the borders between messages are still known. The tap counts queries and `ReadyForQuery` messages, also the dropped ones. When nothing is open any more, no answer can belong to an old query, and the Tracker starts again.

**Two goroutines feed one decoder. How do you know that a query comes before its answer?**
The forwarder puts a message into the channel before it writes it to the socket. Postgres can't answer a query that it has not received yet.

**You have a channel. Why also a mutex?**
Both directions send to the channel, and each send also changes the number of open queries. Both must happen as one step, or the decoder could see "everything is quiet" at the wrong place in the order. The mutex makes them one step.

**One `Read` returns half a message. What do you do?**
TCP has no messages, only bytes. The Framer keeps what it has, reads the length from the header, and continues with the next `Read`. A fuzz test cuts the same stream at a random place and expects the same messages.

**Why don't you read the Postgres traffic with a normal driver?**
A driver talks to one side. The proxy has to pass on everything exactly, also messages that it does not know. So it forwards raw bytes and uses the message types of `pgx` only to decode the copy.

**How does cancelling a query work?**
The client opens a second connection and sends a `CancelRequest` with the process number and a secret key. The proxy passes it on as it is and closes when Postgres closes. A test cancels a long query through the proxy.

**What about TLS?**
The client asks with an `SSLRequest`, and the proxy answers `N` for no. Encrypted traffic could not be read. That is fine on a laptop or in CI, and one reason not to use it in production.

**The app uses a connection pool. How do you know which request a query belongs to?**
Not from the connection, because the next request may get the same one. Each query has a comment with the route and the request ID.

**What if the comment is in a prepared statement that is used again?**
Then it names the request that prepared it, not the one that runs it now. The Tracker marks such a run as `reused`, and its tag is ignored.

**How do you pause a request at exactly the right place?**
In confirm mode, each client message goes through a gate before it is forwarded. The gate knows the request from the tag and the statement from its fingerprint. After the read was answered, it holds the next statement of that request.

**What if the confirmer crashes while a request is paused?**
The timer is in the proxy. When it runs out, the request continues, so no transaction stays open with its locks.

**How do you tell protected code from code where you were just unlucky with the timing?**
While A is paused, I ask Postgres with `pg_blocking_pids` whether somebody waits for A. If B does, a lock protects the code. If B neither finishes nor waits for a lock, the result is inconclusive, not safe.

### Hard questions

**What is the weakest part?**
The parser understands only statements on one table. In Redmine that is 73%. I chose to skip joins and to show the number, because a guess would lead to wrong findings.

**The app has to add comments to its SQL. Isn't that too much work?**
It is the biggest step for a user. Many tools use the same format, called sqlcommenter, and Rails can do it by configuration. Without tags, Interleave guesses from the timing and lowers the confidence.

**Your benchmark shows only 16% of the direct speed. Isn't that bad?**
That test does nothing but the smallest possible query, as fast as it can, so nearly all the time is the way through the proxy. What an API request feels is about 0.1 to 0.2 ms per statement. And the numbers come from a busy laptop, so they are only rough.

**Could it run in production?**
Not today. It has no TLS, it is a single point of failure, and the recording contains customer data. For production I would record only a part of the traffic, without values, and do the replay somewhere else.

**What would you do differently, or next?**
Understand simple joins first, because that raises the coverage the most. Then suggest a scenario for each finding, so that the user only has to write the rule. More in [section 15](#15-ideas-for-later).

### Check yourself

You know the project well if you can do these without looking:

1. Draw the timeline of each of the four races, and name the best fix.
2. Explain why `refund.go` is wrong although it uses `FOR UPDATE`.
3. Follow one `SELECT` from the app to `events.jsonl` and name every part it passes.
4. Explain what happens when the channel is full.
5. Explain why `BEGIN` and `COMMIT` are not held by the gate.
6. Explain the difference between safe, not reproduced and inconclusive.
7. Change a fixed endpoint back into a buggy one, run the demo, and predict the result first.

## 14. Words

| Word | Meaning |
| --- | --- |
| Autocommit | Each statement is its own transaction. |
| Backend | The Postgres process that serves one connection. Its number is the PID. |
| Coverage | The share of SQL statements that Interleave understood. |
| Fingerprint | A hash of a statement without its values. |
| Gap | A place in the recording where messages are missing. |
| Invariant | A rule that must always be true. |
| Occurrence | Which execution of the same statement, counted from 1. |
| ORM | A library that writes the SQL for you, such as Active Record. |
| Pipelining | Sending several queries before reading the answers. |
| Seed | Known data to start from. |
| Tag | The comment in a query that names the request. |

## 15. Ideas for later

- Understand simple joins. This would raise the coverage the most.
- Report "check in the app, then subtract in SQL".
- Show findings that come from the same shared code as one.
- Suggest a scenario for each finding.
