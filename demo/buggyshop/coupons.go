package buggyshop

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const orderPrice = 100

type redeemRequest struct {
	Code   string `json:"code"`
	UserID int64  `json:"user_id"`
}

type orderResponse struct {
	OrderID int64 `json:"order_id"`
	Amount  int   `json:"amount"`
}

// redeemCouponV1 has a planted lost update. The transaction does not help:
// under READ COMMITTED two requests can both read used = false before either
// of them writes, and both give the discount.
func redeemCouponV1(ctx context.Context, pool *pgxpool.Pool, in redeemRequest) (orderResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (orderResponse, error) {
		var used bool
		var discount int
		err := tx.QueryRow(ctx, tag(ctx, `SELECT used, discount FROM coupons WHERE code = $1`), in.Code).Scan(&used, &discount)
		if errors.Is(err, pgx.ErrNoRows) {
			return orderResponse{}, notFound("no such coupon")
		}
		if err != nil {
			return orderResponse{}, err
		}
		if used {
			return orderResponse{}, conflict("coupon already used")
		}
		if _, err := tx.Exec(ctx, tag(ctx, `UPDATE coupons SET used = true WHERE code = $1`), in.Code); err != nil {
			return orderResponse{}, err
		}
		return insertCouponOrder(ctx, tx, in, discount)
	})
}

// redeemCouponV2 checks and writes in one statement. The second request waits
// for the row lock, then sees used = true and changes nothing.
func redeemCouponV2(ctx context.Context, pool *pgxpool.Pool, in redeemRequest) (orderResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (orderResponse, error) {
		var discount int
		err := tx.QueryRow(ctx, tag(ctx, `UPDATE coupons SET used = true WHERE code = $1 AND used = false RETURNING discount`), in.Code).Scan(&discount)
		if errors.Is(err, pgx.ErrNoRows) {
			return orderResponse{}, conflict("coupon already used or unknown")
		}
		if err != nil {
			return orderResponse{}, err
		}
		return insertCouponOrder(ctx, tx, in, discount)
	})
}

func insertCouponOrder(ctx context.Context, tx pgx.Tx, in redeemRequest, discount int) (orderResponse, error) {
	out := orderResponse{Amount: orderPrice - discount}
	err := tx.QueryRow(ctx, tag(ctx, `INSERT INTO orders (user_id, coupon_code, amount) VALUES ($1, $2, $3) RETURNING id`),
		in.UserID, in.Code, out.Amount).Scan(&out.OrderID)
	return out, err
}
