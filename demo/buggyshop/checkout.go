package buggyshop

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type checkoutRequest struct {
	ProductID int64 `json:"product_id"`
	UserID    int64 `json:"user_id"`
}

// checkoutV1 has a planted lost update: two buyers see the same last item in
// stock, and both get it.
func checkoutV1(ctx context.Context, pool *pgxpool.Pool, in checkoutRequest) (orderResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (orderResponse, error) {
		var stock int
		err := tx.QueryRow(ctx, tag(ctx, `SELECT stock FROM products WHERE id = $1`), in.ProductID).Scan(&stock)
		if errors.Is(err, pgx.ErrNoRows) {
			return orderResponse{}, notFound("no such product")
		}
		if err != nil {
			return orderResponse{}, err
		}
		if stock <= 0 {
			return orderResponse{}, conflict("out of stock")
		}
		if _, err := tx.Exec(ctx, tag(ctx, `UPDATE products SET stock = $1 WHERE id = $2`), stock-1, in.ProductID); err != nil {
			return orderResponse{}, err
		}
		return insertProductOrder(ctx, tx, in)
	})
}

// checkoutV2 lets the database check and compute the stock in one statement.
func checkoutV2(ctx context.Context, pool *pgxpool.Pool, in checkoutRequest) (orderResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (orderResponse, error) {
		result, err := tx.Exec(ctx, tag(ctx, `UPDATE products SET stock = stock - 1 WHERE id = $1 AND stock > 0`), in.ProductID)
		if err != nil {
			return orderResponse{}, err
		}
		if result.RowsAffected() == 0 {
			return orderResponse{}, conflict("out of stock or unknown product")
		}
		return insertProductOrder(ctx, tx, in)
	})
}

func insertProductOrder(ctx context.Context, tx pgx.Tx, in checkoutRequest) (orderResponse, error) {
	out := orderResponse{Amount: orderPrice}
	err := tx.QueryRow(ctx, tag(ctx, `INSERT INTO orders (user_id, product_id, amount) VALUES ($1, $2, $3) RETURNING id`),
		in.UserID, in.ProductID, out.Amount).Scan(&out.OrderID)
	return out, err
}
