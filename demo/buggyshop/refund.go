package buggyshop

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type refundRequest struct {
	OrderID int64 `json:"order_id"`
}

type refundResponse struct {
	Refunded int `json:"refunded"`
}

// querier is implemented by both a pool and a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// refundV1 has a planted scope bug. FOR UPDATE looks safe, but the SELECT runs
// in its own transaction, so the lock is gone before the refund starts.
func refundV1(ctx context.Context, pool *pgxpool.Pool, in refundRequest) (refundResponse, error) {
	user, amount, err := refundableOrder(ctx, pool, in.OrderID)
	if err != nil {
		return refundResponse{}, err
	}
	return inTx(ctx, pool, func(tx pgx.Tx) (refundResponse, error) {
		return payBack(ctx, tx, in.OrderID, user, amount)
	})
}

// refundV2 holds the lock from the check until the commit.
func refundV2(ctx context.Context, pool *pgxpool.Pool, in refundRequest) (refundResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (refundResponse, error) {
		user, amount, err := refundableOrder(ctx, tx, in.OrderID)
		if err != nil {
			return refundResponse{}, err
		}
		return payBack(ctx, tx, in.OrderID, user, amount)
	})
}

func refundableOrder(ctx context.Context, db querier, id int64) (user int64, amount int, err error) {
	var refunded bool
	err = db.QueryRow(ctx, tag(ctx, `SELECT user_id, amount, refunded FROM orders WHERE id = $1 FOR UPDATE`), id).Scan(&user, &amount, &refunded)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, notFound("no such order")
	}
	if err == nil && refunded {
		err = conflict("already refunded")
	}
	return user, amount, err
}

func payBack(ctx context.Context, tx pgx.Tx, order, user int64, amount int) (refundResponse, error) {
	if _, err := tx.Exec(ctx, tag(ctx, `UPDATE orders SET refunded = true WHERE id = $1`), order); err != nil {
		return refundResponse{}, err
	}
	_, err := tx.Exec(ctx, tag(ctx, `UPDATE wallets SET balance = balance + $1 WHERE user_id = $2`), amount, user)
	return refundResponse{Refunded: amount}, err
}
