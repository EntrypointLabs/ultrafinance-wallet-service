// Reads the signature record for its checkpoints: every column of every row in seq order, each turned into text the
// same way every time, so a checkpoint recomputed later from a replica gives the same digest unless a row changed.

package housekeeping

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// readSignatures returns up to limit signature records with after < seq <= to as the fields a checkpoint hashes.
func readSignatures(ctx context.Context, db bun.IDB, after, to int64, limit int) ([]hashed, error) {
	var rows []model.SignatureRecord
	err := db.NewSelect().Model(&rows).
		Where("seq > ?", after).Where("seq <= ?", to).
		OrderExpr("seq").Limit(int64(limit)).Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("housekeeping: read signature records: %w", err)
	}
	out := make([]hashed, len(rows))
	for i, r := range rows {
		out[i] = hashed{seq: r.Seq, fields: signatureFields(r)}
	}
	return out, nil
}

// signatureFields lists every column of one signature record in the order a checkpoint hashes them.
func signatureFields(r model.SignatureRecord) []*string {
	return []*string{
		text(strconv.FormatInt(r.Seq, 10)), text(r.ID.String()), text(r.AttemptID.String()),
		text(r.OccurredAt.UTC().Format(time.RFC3339Nano)), intText(r.AppID), r.ChainID, r.WalletAddress, text(r.WalletKind),
		text(r.Purpose), text(r.Outcome), r.ReasonCode, r.Reason, idText(r.MovementID), idText(r.LegID), idText(r.CustomerID),
		idText(r.ProviderCallID), text(fmt.Sprintf("%x", r.RequestHash)), text(string(r.Summary)), r.Signature, text(r.Caller),
		r.RequestID, timeText(r.RefusalWindow),
	}
}

// timeText returns the time as text, or nil when it is missing.
func timeText(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return text(t.UTC().Format(time.RFC3339Nano))
}
