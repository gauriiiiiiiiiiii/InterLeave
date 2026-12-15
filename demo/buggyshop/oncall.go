package buggyshop

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type leaveRequest struct {
	DoctorID int64 `json:"doctor_id"`
	ShiftID  int64 `json:"shift_id"`
}

type leaveResponse struct {
	StillOnCall int `json:"still_on_call"`
}

// leaveV1 has planted write skew. The rule is that every shift keeps at least
// one doctor. Two doctors who leave together both count two, and each changes
// only their own row, so nothing conflicts and the shift ends up empty.
func leaveV1(ctx context.Context, pool *pgxpool.Pool, in leaveRequest) (leaveResponse, error) {
	return inTx(ctx, pool, func(tx pgx.Tx) (leaveResponse, error) { return leave(ctx, tx, in) })
}

// leaveV2 runs the same code as SERIALIZABLE. Postgres detects that the two
// transactions could not have run one after the other and aborts one, which
// then starts over and sees the truth.
func leaveV2(ctx context.Context, pool *pgxpool.Pool, in leaveRequest) (leaveResponse, error) {
	const attempts = 5
	var out leaveResponse
	var err error
	for range attempts {
		out, err = inTxWith(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) (leaveResponse, error) {
			return leave(ctx, tx, in)
		})
		if !hasCode(err, "40001") { // serialization_failure
			break
		}
	}
	return out, err
}

func leave(ctx context.Context, tx pgx.Tx, in leaveRequest) (leaveResponse, error) {
	var onCall int
	err := tx.QueryRow(ctx, tag(ctx, `SELECT count(*) FROM doctors WHERE shift_id = $1 AND on_call`), in.ShiftID).Scan(&onCall)
	if err != nil {
		return leaveResponse{}, err
	}
	if onCall <= 1 {
		return leaveResponse{}, conflict("the last doctor can't leave")
	}
	_, err = tx.Exec(ctx, tag(ctx, `UPDATE doctors SET on_call = false WHERE id = $1`), in.DoctorID)
	return leaveResponse{StillOnCall: onCall - 1}, err
}
