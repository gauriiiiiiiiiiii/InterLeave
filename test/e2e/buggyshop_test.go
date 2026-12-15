package e2e

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/gauriiiiiiiiiiii/InterLeave/demo/buggyshop"
	"github.com/gauriiiiiiiiiiii/InterLeave/demo/buggyshop/load"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/analyze"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/catalog"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/proxy"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/trace"
)

var createShop sync.Once

// resetShop puts the shop's tables into their seeded state.
func resetShop(t *testing.T) {
	t.Helper()
	conn := connect(t, dsn(postgresAddr), pgx.QueryExecModeSimpleProtocol)
	createShop.Do(func() { exec(t, conn, buggyshop.SchemaSQL) })
	exec(t, conn, buggyshop.SeedSQL)
}

// startShop runs BuggyShop against the given database.
func startShop(t *testing.T, dsn string) *httptest.Server {
	t.Helper()
	pool, err := buggyshop.OpenPool(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(buggyshop.Handler(pool))
	t.Cleanup(func() { app.Close(); pool.Close() })
	return app
}

func redeem(t *testing.T, app *httptest.Server, requestID string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", app.URL+"/v1/coupons/redeem", strings.NewReader(`{"code":"SAVE50","user_id":1}`))
	req.Header.Set("X-Request-ID", requestID)
	resp, err := app.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestBuggyShopThroughProxy(t *testing.T) {
	resetShop(t)
	dsn, rec := startProxy(t)
	app := startShop(t, dsn)
	if got := redeem(t, app, "r1"); got != http.StatusOK {
		t.Errorf("first redeem: status %d, want 200", got)
	}
	if got := redeem(t, app, "r2"); got != http.StatusConflict {
		t.Errorf("second redeem: status %d, want 409", got)
	}
	rec.expect(t,
		"BEGIN", "begin", "SELECT 1", "UPDATE 1", "INSERT 0 1", "COMMIT", "end commit",
		"BEGIN", "begin", "SELECT 1", "ROLLBACK", "end rollback")
	if sql := rec.events[2].SQL; !strings.HasSuffix(sql, "/*route='%2Fv1%2Fcoupons%2Fredeem',req='r1'*/") {
		t.Errorf("SELECT is not tagged: %s", sql)
	}
}

// traceLoad runs the load generator through a proxy and returns what it recorded.
func traceLoad(t *testing.T, versions ...string) trace.Result {
	t.Helper()
	resetShop(t)
	var mu sync.Mutex
	var records []trace.Record
	app := startShop(t, startProxyWith(t, proxy.Config{OnEvent: func(conn uint64, e protocol.Event) {
		mu.Lock()
		defer mu.Unlock()
		records = append(records, trace.Record{Conn: conn, Event: e})
	}}))
	if err := load.Run(t.Context(), app.URL, versions, 10, 4); err != nil {
		t.Fatal(err)
	}
	// The decoder runs behind the traffic; wait until nothing new arrives.
	for before := -1; ; time.Sleep(100 * time.Millisecond) {
		mu.Lock()
		now := len(records)
		mu.Unlock()
		if now == before {
			return trace.Build(records)
		}
		before = now
	}
}

func shopSchema(t *testing.T) catalog.Schema {
	t.Helper()
	schema, err := catalog.Load(context.Background(), dsn(postgresAddr))
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestDetectorFindsEveryPlantedRace(t *testing.T) {
	report := analyze.Analyze(traceLoad(t, "v1", "v2"), shopSchema(t))
	got := map[string]analyze.Type{}
	for _, f := range report.Findings {
		if _, twice := got[f.Endpoint]; twice {
			t.Errorf("%s has more than one finding: %+v", f.Endpoint, f)
		}
		got[f.Endpoint] = f.Type
		if f.Requests != 10 || f.Confidence == analyze.Low {
			t.Errorf("%s: seen in %d requests with %s confidence, want 10 and at least medium", f.Endpoint, f.Requests, f.Confidence)
		}
	}
	want := map[string]analyze.Type{
		"/v1/coupons/redeem":  analyze.LostUpdate,
		"/v1/wallet/transfer": analyze.LostUpdate,
		"/v1/cart/checkout":   analyze.LostUpdate,
		"/v1/oncall/leave":    analyze.WriteSkew,
		"/v1/signup":          analyze.InsertRace,
		"/v1/refund":          analyze.ScopeBug,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("findings:\n got %v\nwant %v", got, want)
	}
	if report.Coverage.Percent() != 100 || report.Coverage.Gaps != 0 {
		t.Errorf("coverage: %+v", report.Coverage)
	}
}

func TestDetectorAcceptsEveryFix(t *testing.T) {
	report := analyze.Analyze(traceLoad(t, "v2"), shopSchema(t))
	for _, f := range report.Findings {
		t.Errorf("false alarm: %s in %s: %s / %s", f.Type, f.Endpoint, f.ReadSQL, f.WriteSQL)
	}
	if report.Requests != 60 {
		t.Errorf("got %d requests, want 60", report.Requests)
	}
}

// Golden traces: what one request of each endpoint does. "|" separates
// transactions.
func TestTraceOfEveryEndpoint(t *testing.T) {
	want := map[string]string{
		"/v1/coupons/redeem":  "select coupons, update coupons, insert orders",
		"/v2/coupons/redeem":  "update coupons, insert orders",
		"/v1/wallet/transfer": "select wallets, select wallets, update wallets, update wallets",
		"/v2/wallet/transfer": "select wallets lock=update, update wallets, update wallets",
		"/v1/cart/checkout":   "select products, update products, insert orders",
		"/v2/cart/checkout":   "update products, insert orders",
		"/v1/oncall/leave":    "select doctors, update doctors",
		"/v2/oncall/leave":    "select doctors serializable, update doctors serializable",
		"/v1/signup":          "select users_v1 not found, insert users_v1",
		"/v2/signup":          "select users_v2 not found, insert users_v2",
		"/v1/refund":          "select orders lock=update | update orders, update wallets",
		"/v2/refund":          "select orders lock=update, update orders, update wallets",
	}
	got := map[string][]string{}
	for _, tr := range traceLoad(t, "v1", "v2").Traces {
		line, txn := "", tr.Accesses[0].Txn
		for i, a := range tr.Accesses {
			switch {
			case a.Txn != txn:
				line += " | "
			case i > 0:
				line += ", "
			}
			txn = a.Txn
			line += string(a.Kind) + " " + a.Table
			if a.Lock != "" {
				line += " lock=" + a.Lock
			}
			if a.Isolation != "" {
				line += " " + a.Isolation
			}
			if a.NotFound {
				line += " not found"
			}
		}
		if !slices.Contains(got[tr.Endpoint], line) {
			got[tr.Endpoint] = append(got[tr.Endpoint], line)
		}
	}
	for endpoint, line := range want {
		// Serializable requests may retry, so their trace can repeat.
		if !slices.Contains(got[endpoint], line) || len(got[endpoint]) > 1 && endpoint != "/v2/oncall/leave" {
			t.Errorf("%s:\n got %q\nwant %q", endpoint, got[endpoint], line)
		}
	}
}

func TestCatalog(t *testing.T) {
	conn := connect(t, dsn(postgresAddr), pgx.QueryExecModeSimpleProtocol)
	exec(t, conn, `DROP SCHEMA IF EXISTS cat CASCADE; CREATE SCHEMA cat;
		CREATE TABLE cat.t (id int PRIMARY KEY, a int, b int, c text, gone int);
		ALTER TABLE cat.t DROP COLUMN gone;
		CREATE UNIQUE INDEX ON cat.t (b, a);
		CREATE UNIQUE INDEX ON cat.t (c) INCLUDE (a);
		CREATE UNIQUE INDEX ON cat.t (a) WHERE b = 1;
		CREATE UNIQUE INDEX ON cat.t (lower(c), b);
		CREATE INDEX ON cat.t (b)`)
	want := &catalog.Table{Columns: []string{"id", "a", "b", "c"}, Unique: [][]string{{"b", "a"}, {"c"}, {"id"}}}
	if got := shopSchema(t)["cat.t"]; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	exec(t, conn, "DROP SCHEMA cat CASCADE")
}
