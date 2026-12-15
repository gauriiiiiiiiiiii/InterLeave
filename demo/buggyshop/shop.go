// Package buggyshop is a small API with race conditions planted on purpose.
// Routes under /v1 are buggy; never copy code from them. Routes under /v2 do
// the same without the bug.
package buggyshop

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var SchemaSQL string

//go:embed seed.sql
var SeedSQL string

// apiError is an expected failure with its HTTP status.
type apiError struct {
	status  int
	message string
}

func (e apiError) Error() string { return e.message }

func notFound(message string) error { return apiError{http.StatusNotFound, message} }
func conflict(message string) error { return apiError{http.StatusConflict, message} }

// OpenPool connects to Postgres. Every query carries a different comment, so
// caching prepared statements by SQL text would only fill the cache; exec mode
// uses the unnamed statement instead.
func OpenPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	return pgxpool.NewWithConfig(ctx, cfg)
}

func Handler(pool *pgxpool.Pool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	handle(mux, "POST /v1/coupons/redeem", pool, redeemCouponV1)
	handle(mux, "POST /v2/coupons/redeem", pool, redeemCouponV2)
	handle(mux, "POST /v1/wallet/transfer", pool, transferV1)
	handle(mux, "POST /v2/wallet/transfer", pool, transferV2)
	handle(mux, "POST /v1/cart/checkout", pool, checkoutV1)
	handle(mux, "POST /v2/cart/checkout", pool, checkoutV2)
	handle(mux, "POST /v1/oncall/leave", pool, leaveV1)
	handle(mux, "POST /v2/oncall/leave", pool, leaveV2)
	handle(mux, "POST /v1/signup", pool, signupV1)
	handle(mux, "POST /v2/signup", pool, signupV2)
	handle(mux, "POST /v1/refund", pool, refundV1)
	handle(mux, "POST /v2/refund", pool, refundV2)
	return mux
}

// handle registers an endpoint that takes and returns JSON.
func handle[In, Out any](mux *http.ServeMux, pattern string, pool *pgxpool.Pool,
	fn func(context.Context, *pgxpool.Pool, In) (Out, error)) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		var in In
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeError(w, r, apiError{http.StatusBadRequest, "invalid JSON body"})
			return
		}
		out, err := fn(withRequestTag(r), pool, in)
		if err != nil {
			writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

// inTx runs fn in a READ COMMITTED transaction, the Postgres default, and
// commits if it succeeds.
func inTx[Out any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (Out, error)) (Out, error) {
	return inTxWith(ctx, pool, pgx.TxOptions{}, fn)
}

func inTxWith[Out any](ctx context.Context, pool *pgxpool.Pool, opts pgx.TxOptions, fn func(pgx.Tx) (Out, error)) (Out, error) {
	var none Out
	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		return none, err
	}
	defer tx.Rollback(ctx) // does nothing after a commit
	out, err := fn(tx)
	if err != nil {
		return none, err
	}
	if err := tx.Commit(ctx); err != nil {
		return none, err
	}
	return out, nil
}

func hasCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr apiError
	if !errors.As(err, &apiErr) {
		slog.Error("request failed", "path", r.URL.Path, "err", err)
		apiErr = apiError{http.StatusInternalServerError, "internal error"}
	}
	writeJSON(w, apiErr.status, map[string]string{"error": apiErr.message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
