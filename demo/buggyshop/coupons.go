package buggyshop

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const orderPrice = 100

type redeemRequest struct {
	Code   string `json:"code"`
	UserID int64  `json:"user_id"`
}

type redeemResponse struct {
	OrderID int64 `json:"order_id"`
	Amount  int   `json:"amount"`
}

// redeemCouponV1 has a planted lost update. The transaction does not help:
// under READ COMMITTED two requests can both read used = false before either
// of them writes, and both give the discount.
func redeemCouponV1(ctx context.Context, pool *pgxpool.Pool, in redeemRequest) (redeemResponse, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return redeemResponse{}, err
	}
	defer tx.Rollback(ctx) // does nothing after a commit

	var used bool
	var discount int
	err = tx.QueryRow(ctx, tag(ctx, `SELECT used, discount FROM coupons WHERE code = $1`), in.Code).Scan(&used, &discount)
	if errors.Is(err, pgx.ErrNoRows) {
		return redeemResponse{}, apiError{http.StatusNotFound, "no such coupon"}
	}
	if err != nil {
		return redeemResponse{}, err
	}
	if used {
		return redeemResponse{}, apiError{http.StatusConflict, "coupon already used"}
	}

	if _, err := tx.Exec(ctx, tag(ctx, `UPDATE coupons SET used = true WHERE code = $1`), in.Code); err != nil {
		return redeemResponse{}, err
	}
	out := redeemResponse{Amount: orderPrice - discount}
	err = tx.QueryRow(ctx, tag(ctx, `INSERT INTO orders (user_id, coupon_code, amount) VALUES ($1, $2, $3) RETURNING id`),
		in.UserID, in.Code, out.Amount).Scan(&out.OrderID)
	if err != nil {
		return redeemResponse{}, err
	}
	return out, tx.Commit(ctx)
}
