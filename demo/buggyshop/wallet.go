package buggyshop

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type transferRequest struct {
	From   int64 `json:"from"`
	To     int64 `json:"to"`
	Amount int   `json:"amount"`
}

type transferResponse struct {
	Balance int `json:"balance"`
}

// transferV1 has a planted lost update. It writes balances that it computed
// from an earlier read, so a transfer that commits in between is wiped out.
func transferV1(ctx context.Context, pool *pgxpool.Pool, in transferRequest) (transferResponse, error) {
	return transfer(ctx, pool, in, func(tx pgx.Tx) (from, to int, err error) {
		const query = `SELECT balance FROM wallets WHERE user_id = $1`
		if err := tx.QueryRow(ctx, tag(ctx, query), in.From).Scan(&from); err != nil {
			return 0, 0, err
		}
		err = tx.QueryRow(ctx, tag(ctx, query), in.To).Scan(&to)
		return from, to, err
	})
}

// transferV2 locks both rows while reading them. It locks them in a fixed
// order, so that opposite transfers can't deadlock.
func transferV2(ctx context.Context, pool *pgxpool.Pool, in transferRequest) (transferResponse, error) {
	return transfer(ctx, pool, in, func(tx pgx.Tx) (from, to int, err error) {
		rows, err := tx.Query(ctx, tag(ctx, `SELECT user_id, balance FROM wallets WHERE user_id IN ($1, $2) ORDER BY user_id FOR UPDATE`), in.From, in.To)
		if err != nil {
			return 0, 0, err
		}
		balances := map[int64]int{}
		var id int64
		var balance int
		_, err = pgx.ForEachRow(rows, []any{&id, &balance}, func() error {
			balances[id] = balance
			return nil
		})
		if err == nil && len(balances) != 2 {
			err = pgx.ErrNoRows
		}
		return balances[in.From], balances[in.To], err
	})
}

func transfer(ctx context.Context, pool *pgxpool.Pool, in transferRequest, read func(pgx.Tx) (from, to int, err error)) (transferResponse, error) {
	if in.From == in.To || in.Amount <= 0 {
		return transferResponse{}, conflict("invalid transfer")
	}
	return inTx(ctx, pool, func(tx pgx.Tx) (transferResponse, error) {
		from, to, err := read(tx)
		if errors.Is(err, pgx.ErrNoRows) {
			return transferResponse{}, notFound("no such wallet")
		}
		if err != nil {
			return transferResponse{}, err
		}
		if from < in.Amount {
			return transferResponse{}, conflict("insufficient balance")
		}
		const update = `UPDATE wallets SET balance = $1 WHERE user_id = $2`
		if _, err := tx.Exec(ctx, tag(ctx, update), from-in.Amount, in.From); err != nil {
			return transferResponse{}, err
		}
		_, err = tx.Exec(ctx, tag(ctx, update), to+in.Amount, in.To)
		return transferResponse{Balance: from - in.Amount}, err
	})
}
