// Package buggyshop is a small API with race conditions planted on purpose.
// Routes under /v1 are buggy. Never copy code from them.
package buggyshop

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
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
