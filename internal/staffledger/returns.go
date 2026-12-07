// Posts returns of unattributed funds once their movement has completed. The executor completes the movement on a
// uf_app connection, which may not post this staff-only kind, so PostReturns finds completed returns with no
// ledger transaction yet and posts each through PostReturn on uf_platform, naming the staff member who asked.
// The ledger key comes from the transfer id, so replicas racing on one return post it once. A return that fails
// to post waits out a doubling delay in work_backoff, so it never holds up the returns behind it.

package staffledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/transit"
)

// These are how many completed returns one round posts at most, and the work_backoff key prefix of a return's posting.
const (
	returnBatch    = 50
	returnPostWork = "return_post:"
)

var ErrNoReturnRequest = errors.New("staffledger: no staff request is recorded for this return")

// completedReturn is a finished return movement and the transfer it returned.
type completedReturn struct {
	MovementID uuid.UUID `bun:"id"`
	TransferID uuid.UUID `bun:"return_onchain_transfer_id"`
}

// PostReturns posts every completed, unposted return not waiting out a failure, returns how many it posted, and reports the ones that failed.
func (s *Service) PostReturns(ctx context.Context) (int, error) {
	var due []completedReturn
	q := s.platform.NewSelect().TableExpr("movement AS m").Column("m.id", "m.return_onchain_transfer_id").
		Where("m.kind = ?", transit.KindUnattributedReturn).Where("m.status = 'completed'").
		Where("not exists (select 1 from ledger_transaction t where t.idempotency_key = ? || m.return_onchain_transfer_id::text)", reasonReturn+":").
		OrderExpr("m.completed_at").Limit(returnBatch)
	if err := backoff.Ready(q, returnPostWork, "m.id").Scan(ctx, &due); err != nil {
		return 0, fmt.Errorf("staffledger: list completed returns: %w", err)
	}
	done := 0
	var errs []error
	for _, r := range due {
		key := returnPostWork + r.MovementID.String()
		if err := s.postCompleted(ctx, r); err != nil {
			_, waitErr := backoff.Failed(ctx, s.platform, key, err)
			errs = append(errs, fmt.Errorf("staffledger: post return %s: %w", r.MovementID, errors.Join(err, waitErr)))
			continue
		}
		if err := backoff.Cleared(ctx, s.platform, key); err != nil {
			errs = append(errs, err)
		}
		done++
	}
	return done, errors.Join(errs...)
}

// postCompleted posts one completed return in the name of the staff member who asked for it.
func (s *Service) postCompleted(ctx context.Context, r completedReturn) error {
	staff, err := s.returnRequester(ctx, r.TransferID)
	if err != nil {
		return err
	}
	_, err = s.PostReturn(ctx, ReturnPosting{OnchainTransferID: r.TransferID, MovementID: r.MovementID, Staff: staff})
	return err
}

// returnRequester finds the staff member who first asked for a transfer's coins to be sent back.
func (s *Service) returnRequester(ctx context.Context, transferID uuid.UUID) (uuid.UUID, error) {
	var actorID string
	err := s.platform.NewSelect().Table("audit_event").Column("actor_id").
		Where("action = ?", transit.ActionReturnRequested).
		Where("target_type = 'onchain_transfer'").
		Where("target_id = ?", transferID.String()).
		OrderExpr("occurred_at").Limit(1).Scan(ctx, &actorID)
	if err != nil {
		return uuid.Nil, errors.Join(ErrNoReturnRequest, err)
	}
	return uuid.Parse(actorID)
}
