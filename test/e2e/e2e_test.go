// Package e2e runs real clients through the proxy against a real Postgres.
package e2e

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/gauriiiiiiiiiiii/InterLeave/demo/buggyshop"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/protocol"
	"github.com/gauriiiiiiiiiiii/InterLeave/internal/proxy"
)

var postgresAddr string // host:port of the shared container

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	ctx := context.Background()
	image := os.Getenv("POSTGRES_IMAGE")
	if image == "" {
		image = "postgres:16"
	}
	container, err := postgres.Run(ctx, image,
		postgres.WithUsername("shop"), postgres.WithPassword("shop"), postgres.WithDatabase("shop"),
		postgres.BasicWaitStrategies())
	defer testcontainers.TerminateContainer(container)
	if err != nil {
		log.Printf("these tests need Docker: %v", err)
		return 1
	}
	if postgresAddr, err = container.PortEndpoint(ctx, "5432/tcp", ""); err != nil {
		log.Print(err)
		return 1
	}
	return m.Run()
}

// recorder collects events from all connections.
type recorder struct {
	mu     sync.Mutex
	events []protocol.Event
}

func (r *recorder) add(_ uint64, e protocol.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

// lines shortens events to "TAG rows" or "begin"/"end commit"/"error CODE".
func (r *recorder) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		switch {
		case e.Kind == protocol.KindTxnBegin:
			out = append(out, "begin")
		case e.Kind == protocol.KindTxnEnd:
			out = append(out, "end "+e.Outcome)
		case e.ErrorCode != "":
			out = append(out, "error "+e.ErrorCode)
		default:
			out = append(out, e.Tag)
		}
	}
	return out
}

// expect waits for the decoder, which runs behind the traffic.
func (r *recorder) expect(t *testing.T, want ...string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if reflect.DeepEqual(r.lines(), want) {
			return
		}
	}
	t.Errorf("events:\n got %q\nwant %q", r.lines(), want)
}

// startProxy returns a connection string that goes through a fresh proxy.
func startProxy(t *testing.T) (string, *recorder, *proxy.Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	srv := proxy.New(proxy.Config{Upstream: postgresAddr, OnEvent: rec.add})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if n := srv.Stats().DecoderFailures; n != 0 {
			t.Errorf("decoder failed on %d connections", n)
		}
	})
	return dsn(ln.Addr().String()), rec, srv
}

func dsn(addr string) string { return fmt.Sprintf("postgres://shop:shop@%s/shop", addr) }

func connect(t *testing.T, dsn string, mode pgx.QueryExecMode) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultQueryExecMode = mode
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func exec(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestTransactionInEveryQueryMode(t *testing.T) {
	// Modes differ in which messages pgx sends. Preparing adds round trips
	// but no statements, so the events must be the same.
	for _, mode := range []pgx.QueryExecMode{
		pgx.QueryExecModeSimpleProtocol, pgx.QueryExecModeExec,
		pgx.QueryExecModeDescribeExec, pgx.QueryExecModeCacheDescribe, pgx.QueryExecModeCacheStatement,
	} {
		t.Run(mode.String(), func(t *testing.T) {
			dsn, rec, _ := startProxy(t)
			conn := connect(t, dsn, mode)
			exec(t, conn, "CREATE TEMP TABLE t (id int PRIMARY KEY, v int)")
			exec(t, conn, "INSERT INTO t VALUES ($1, 0), ($2, 0)", 1, 2)
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for id := range 2 { // twice, so that cached statements are reused
				if _, err := tx.Exec(t.Context(), "UPDATE t SET v = v + 1 WHERE id = $1", id+1); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			rec.expect(t, "CREATE TABLE", "INSERT 0 2",
				"BEGIN", "begin", "UPDATE 1", "UPDATE 1", "COMMIT", "end commit")
		})
	}
}

func TestErrorInsideTransaction(t *testing.T) {
	dsn, rec, _ := startProxy(t)
	conn := connect(t, dsn, pgx.QueryExecModeExec)
	exec(t, conn, "BEGIN")
	var pgErr *pgconn.PgError
	if _, err := conn.Exec(t.Context(), "SELECT 1/0"); !errors.As(err, &pgErr) || pgErr.Code != "22012" {
		t.Fatalf("got %v, want division by zero", err)
	}
	exec(t, conn, "COMMIT")
	rec.expect(t, "BEGIN", "begin", "error 22012", "ROLLBACK", "end rollback")
}

func TestPipelinedBatch(t *testing.T) {
	dsn, rec, _ := startProxy(t)
	conn := connect(t, dsn, pgx.QueryExecModeExec)
	batch := &pgx.Batch{}
	batch.Queue("SELECT generate_series(1, $1::int)", 3)
	batch.Queue("SELECT 1")
	if err := conn.SendBatch(t.Context(), batch).Close(); err != nil {
		t.Fatal(err)
	}
	rec.expect(t, "SELECT 3", "SELECT 1")
	if a, b := rec.events[0], rec.events[1]; a.Txn != b.Txn || a.SQL == b.SQL {
		t.Errorf("want two statements in one implicit transaction, got %+v and %+v", a, b)
	}
}

func TestCopyInAndOut(t *testing.T) {
	dsn, rec, _ := startProxy(t)
	conn := connect(t, dsn, pgx.QueryExecModeExec)
	exec(t, conn, "CREATE TEMP TABLE t (id int)")
	rows := strings.Repeat("7\n", 100_000)
	if _, err := conn.PgConn().CopyFrom(t.Context(), strings.NewReader(rows), "COPY t FROM STDIN"); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := conn.PgConn().CopyTo(t.Context(), &out, "COPY t TO STDOUT"); err != nil {
		t.Fatal(err)
	}
	if out.String() != rows {
		t.Errorf("COPY returned %d bytes, want %d", out.Len(), len(rows))
	}
	rec.expect(t, "CREATE TABLE", "COPY 100000", "COPY 100000")
}

func TestLargeParameterAndRow(t *testing.T) {
	dsn, rec, _ := startProxy(t)
	conn := connect(t, dsn, pgx.QueryExecModeExec)
	want := strings.Repeat("x", 5<<20)
	var got string
	if err := conn.QueryRow(t.Context(), "SELECT $1::text", want).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("got %d bytes, want %d", len(got), len(want))
	}
	rec.expect(t, "SELECT 1")
	if sql := rec.events[0].SQL; sql != "SELECT $1::text" {
		t.Errorf("SQL = %q", sql)
	}
}

func TestCancelRequest(t *testing.T) {
	dsn, rec, _ := startProxy(t)
	conn := connect(t, dsn, pgx.QueryExecModeExec)
	go func() {
		time.Sleep(200 * time.Millisecond)
		conn.PgConn().CancelRequest(context.Background())
	}()
	start := time.Now()
	_, err := conn.Exec(t.Context(), "SELECT pg_sleep(20)")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("got %v after %v, want query_canceled", err, time.Since(start))
	}
	rec.expect(t, "error 57014")
}

func TestBackendPIDIsRecorded(t *testing.T) {
	dsn, rec, _ := startProxy(t)
	conn := connect(t, dsn, pgx.QueryExecModeExec)
	var pid uint32
	if err := conn.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	rec.expect(t, "SELECT 1")
	if got := rec.events[0].BackendPID; got != pid {
		t.Errorf("BackendPID = %d, want %d", got, pid)
	}
}

func TestBuggyShopThroughProxy(t *testing.T) {
	setup := connect(t, dsn(postgresAddr), pgx.QueryExecModeSimpleProtocol)
	exec(t, setup, buggyshop.SchemaSQL)
	exec(t, setup, buggyshop.SeedSQL)

	dsn, rec, _ := startProxy(t)
	pool, err := buggyshop.OpenPool(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	app := httptest.NewServer(buggyshop.Handler(pool))
	defer app.Close()

	redeem := func(requestID string) int {
		req, _ := http.NewRequest("POST", app.URL+"/v1/coupons/redeem",
			strings.NewReader(`{"code":"SAVE50","user_id":1}`))
		req.Header.Set("X-Request-ID", requestID)
		resp, err := app.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := redeem("r1"); got != http.StatusOK {
		t.Errorf("first redeem: status %d, want 200", got)
	}
	if got := redeem("r2"); got != http.StatusConflict {
		t.Errorf("second redeem: status %d, want 409", got)
	}
	rec.expect(t,
		"BEGIN", "begin", "SELECT 1", "UPDATE 1", "INSERT 0 1", "COMMIT", "end commit",
		"BEGIN", "begin", "SELECT 1", "ROLLBACK", "end rollback")
	if sql := rec.events[2].SQL; !strings.HasSuffix(sql, "/*route='%2Fv1%2Fcoupons%2Fredeem',req='r1'*/") {
		t.Errorf("SELECT is not tagged: %s", sql)
	}
}
