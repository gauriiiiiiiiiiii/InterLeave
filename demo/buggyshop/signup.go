package buggyshop

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type signupRequest struct {
	Username string `json:"username"`
}

type signupResponse struct {
	UserID int64 `json:"user_id"`
}

// signupV1 has a planted insert race. There is no row to lock while the name
// is free, so two requests can both find nothing and both insert.
func signupV1(ctx context.Context, pool *pgxpool.Pool, in signupRequest) (signupResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (signupResponse, error) {
		return signup(ctx, tx, in, `SELECT count(*) FROM users_v1 WHERE username = $1`,
			`INSERT INTO users_v1 (username) VALUES ($1) RETURNING id`)
	})
}

// signupV2 has the same code, but its table has a unique index. The check only
// gives a friendly answer early; the index is what makes it correct.
func signupV2(ctx context.Context, pool *pgxpool.Pool, in signupRequest) (signupResponse, error) {
	out, err := inTx(ctx, pool, func(tx pgx.Tx) (signupResponse, error) {
		return signup(ctx, tx, in, `SELECT count(*) FROM users_v2 WHERE username = $1`,
			`INSERT INTO users_v2 (username) VALUES ($1) RETURNING id`)
	})
	if hasCode(err, "23505") { // unique_violation
		err = conflict("username is taken")
	}
	return out, err
}

func signup(ctx context.Context, tx pgx.Tx, in signupRequest, check, insert string) (signupResponse, error) {
	var taken int
	if err := tx.QueryRow(ctx, tag(ctx, check), in.Username).Scan(&taken); err != nil {
		return signupResponse{}, err
	}
	if taken > 0 {
		return signupResponse{}, conflict("username is taken")
	}
	var out signupResponse
	err := tx.QueryRow(ctx, tag(ctx, insert), in.Username).Scan(&out.UserID)
	return out, err
}
