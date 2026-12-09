// Database reads and guarded writes for payout destinations, payouts and the wallets a payout can leave from.
// Every status change names the statuses it may move from, so a step run twice changes nothing the second
// time; the caller learns that from the false it gets back. Locks use skip locked so workers never wait.

package payout

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/backoff"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/signing"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// chainFamily returns the family of a chain (evm, solana or hypercore).
func chainFamily(ctx context.Context, db bun.IDB, chainID string) (string, error) {
	var c model.Chain
	err := db.NewSelect().Model(&c).Column("family").Where("id = ?", chainID).Where("status = 'active'").Scan(ctx)
	return c.Family, store.Wrap(err)
}

// findLiveDestination returns the app's not-removed destination with the same address or bank reference, if any.
func findLiveDestination(ctx context.Context, db bun.IDB, appID int, d model.PayoutDestination) (model.PayoutDestination, bool, error) {
	var row model.PayoutDestination
	q := db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("kind = ?", d.Kind).Where("status <> 'removed'")
	if d.Kind == kindUSDC {
		q = q.Where("chain_id = ?", d.ChainID).Where("address = ?", d.Address)
	} else {
		q = q.Where("provider = ?", d.Provider).Where("provider_account_ref = ?", d.ProviderAccountRef)
	}
	err := q.Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, store.Wrap(err)
}

// insertDestination writes a new destination with only the columns the app may set and reads back the rest.
func insertDestination(ctx context.Context, db bun.IDB, d *model.PayoutDestination) error {
	_, err := db.NewInsert().Model(d).
		Column("app_id", "kind", "label", "chain_id", "address", "provider", "provider_account_ref", "requested_by").
		Returning("*").Exec(ctx)
	return store.Wrap(err)
}

// getDestination returns one of the app's destinations.
func getDestination(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (model.PayoutDestination, error) {
	var row model.PayoutDestination
	err := db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("id = ?", id).Scan(ctx)
	return row, store.Wrap(err)
}

// listDestinations returns one page of the app's destinations, newest first, with one extra row for the cursor.
func listDestinations(ctx context.Context, db bun.IDB, appID int, page store.Page) ([]model.PayoutDestination, error) {
	var rows []model.PayoutDestination
	q := db.NewSelect().Model(&rows).Where("app_id = ?", appID).OrderExpr("id desc").Limit(int64(page.Limit + 1))
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	return rows, store.Wrap(q.Scan(ctx))
}

// activateDestination marks a pending destination active once its waiting time has passed.
func activateDestination(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) error {
	return activateDue(ctx, db, func(q *bun.UpdateQuery) *bun.UpdateQuery {
		return q.Where("app_id = ?", appID).Where("id = ?", id)
	})
}

// activateDue marks pending destinations active once their waiting time has passed; narrow, when set, picks which.
func activateDue(ctx context.Context, db bun.IDB, narrow func(*bun.UpdateQuery) *bun.UpdateQuery) error {
	q := db.NewUpdate().Model((*model.PayoutDestination)(nil)).
		Set("status = 'active'").Set("updated_at = now()").
		Where("status = 'pending'").Where("active_from <= now()")
	if narrow != nil {
		q = narrow(q)
	}
	_, err := q.Exec(ctx)
	return store.Wrap(err)
}

// toAllowlist lists active USDC destinations on the given chains that are not yet on their till's allowlist.
func toAllowlist(ctx context.Context, db bun.IDB, chains []string, limit int64) ([]model.PayoutDestination, error) {
	var rows []model.PayoutDestination
	err := db.NewSelect().Model(&rows).
		Where("payout_destination.kind = ?", kindUSDC).
		Where("payout_destination.status = 'active'").
		Where("payout_destination.chain_id in (?)", bun.List(chains)).
		Where("not exists (?)", allowlistCall(db, signing.TillAllowlistPrefix)).
		OrderExpr("payout_destination.active_from").Limit(limit).Scan(ctx)
	return rows, store.Wrap(err)
}

// toUnlist lists removed USDC destinations on the given chains that were allowlisted and are not yet taken off.
func toUnlist(ctx context.Context, db bun.IDB, chains []string, limit int64) ([]model.PayoutDestination, error) {
	var rows []model.PayoutDestination
	err := db.NewSelect().Model(&rows).
		Where("payout_destination.kind = ?", kindUSDC).
		Where("payout_destination.status = 'removed'").
		Where("payout_destination.chain_id in (?)", bun.List(chains)).
		Where("exists (?)", allowlistCall(db, signing.TillAllowlistPrefix)).
		Where("not exists (?)", allowlistCall(db, unlistPrefix)).
		OrderExpr("payout_destination.removed_at").Limit(limit).Scan(ctx)
	return rows, store.Wrap(err)
}

// stillAllowlisted reports whether another active destination on the same chain and address is on the allowlist.
func stillAllowlisted(ctx context.Context, db bun.IDB, d model.PayoutDestination) (bool, error) {
	n, err := db.NewSelect().Model((*model.PayoutDestination)(nil)).
		Where("payout_destination.chain_id = ?", *d.ChainID).
		Where("payout_destination.address = ?", *d.Address).
		Where("payout_destination.status = 'active'").
		Where("payout_destination.id <> ?", d.ID).
		Where("exists (?)", allowlistCall(db, signing.TillAllowlistPrefix)).
		Count(ctx)
	return n > 0, store.Wrap(err)
}

// allowlistCall selects the succeeded allowlist intent of the outer query's destination, by the key's prefix.
func allowlistCall(db bun.IDB, prefix string) *bun.SelectQuery {
	return db.NewSelect().Table("provider_call").ColumnExpr("1").
		Where("provider_call.app_id = payout_destination.app_id").
		Where("provider_call.provider = 'privy'").
		Where("provider_call.idempotency_key = ? || payout_destination.id::text", prefix).
		Where("provider_call.status = 'succeeded'")
}

// removeDestination marks a destination removed and reports whether this call changed it.
func removeDestination(ctx context.Context, db bun.IDB, appID int, id uuid.UUID, at time.Time) (bool, error) {
	res, err := db.NewUpdate().Model((*model.PayoutDestination)(nil)).
		Set("status = 'removed'").Set("removed_at = ?", at).Set("updated_at = ?", at).
		Where("app_id = ?", appID).Where("id = ?", id).Where("status <> 'removed'").
		Exec(ctx)
	return changed(res, err)
}

// openPayoutsTo reports whether the app has a payout to the destination that is not closed yet.
func openPayoutsTo(ctx context.Context, db bun.IDB, appID int, destinationID uuid.UUID) (bool, error) {
	open, err := db.NewSelect().Model((*model.Payout)(nil)).
		Where("app_id = ?", appID).Where("payout_destination_id = ?", destinationID).Where("closed_at is null").
		Exists(ctx)
	return open, store.Wrap(err)
}

// insertPayout writes a new payout, or does nothing when the app already used the idempotency key.
func insertPayout(ctx context.Context, db bun.IDB, p *model.Payout) (bool, error) {
	res, err := db.NewInsert().Model(p).
		Column("app_id", "id", "payout_destination_id", "source", "asset_id", "amount", "idempotency_key", "requested_by", "approvals_required").
		On("conflict (app_id, idempotency_key) do nothing").Exec(ctx)
	return changed(res, err)
}

// payoutByKey returns the app's payout created with the given idempotency key.
func payoutByKey(ctx context.Context, db bun.IDB, appID int, key string) (model.Payout, error) {
	var row model.Payout
	err := db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("idempotency_key = ?", key).Scan(ctx)
	return row, store.Wrap(err)
}

// getPayout returns one of the app's payouts.
func getPayout(ctx context.Context, db bun.IDB, appID int, id uuid.UUID) (model.Payout, error) {
	var row model.Payout
	err := db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("id = ?", id).Scan(ctx)
	return row, store.Wrap(err)
}

// payoutByID returns the payout with the given id, whichever business it belongs to.
func payoutByID(ctx context.Context, db bun.IDB, id uuid.UUID) (model.Payout, error) {
	var row model.Payout
	err := db.NewSelect().Model(&row).Where("id = ?", id).Scan(ctx)
	return row, store.Wrap(err)
}

// payoutByFiatTransfer returns the payout paid through the given outgoing fiat transfer.
func payoutByFiatTransfer(ctx context.Context, db bun.IDB, appID int, fiatTransferID uuid.UUID) (model.Payout, error) {
	var row model.Payout
	err := db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("fiat_transfer_id = ?", fiatTransferID).Scan(ctx)
	return row, store.Wrap(err)
}

// PayoutFilter narrows a list of payouts; empty fields match everything.
type PayoutFilter struct {
	AppID  *int
	Status string
	Window httpapi.Window
}

// listPayouts returns one page of the payouts matching f, newest first, with one extra row for the cursor.
func listPayouts(ctx context.Context, db bun.IDB, f PayoutFilter, page store.Page) ([]model.Payout, error) {
	var rows []model.Payout
	q := db.NewSelect().Model(&rows).OrderExpr("id desc").Limit(int64(page.Limit + 1))
	if f.AppID != nil {
		q = q.Where("app_id = ?", *f.AppID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	q = f.Window.Narrow(q, "created_at")
	if page.After != uuid.Nil {
		q = q.Where("id < ?", page.After)
	}
	return rows, store.Wrap(q.Scan(ctx))
}

// lockPayout locks one payout that is still in one of the given statuses; found is false when it is not, or another worker holds it.
func lockPayout(ctx context.Context, db bun.IDB, appID int, id uuid.UUID, statuses ...string) (model.Payout, bool, error) {
	return selectPayoutFor(ctx, db, "update skip locked", appID, id, statuses)
}

// waitPayout locks one payout that is still in one of the given statuses, waiting for any other worker holding it; found is false when it is not in them.
func waitPayout(ctx context.Context, db bun.IDB, appID int, id uuid.UUID, statuses ...string) (model.Payout, bool, error) {
	return selectPayoutFor(ctx, db, "update", appID, id, statuses)
}

// selectPayoutFor reads one payout in one of the given statuses under the given row lock.
func selectPayoutFor(ctx context.Context, db bun.IDB, lock string, appID int, id uuid.UUID, statuses []string) (model.Payout, bool, error) {
	var row model.Payout
	err := db.NewSelect().Model(&row).Where("app_id = ?", appID).Where("id = ?", id).
		Where("status in (?)", bun.In(statuses)).For(lock).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, store.Wrap(err)
}

// setPayoutStatus moves a payout from one of the given statuses to a new one and reports whether it moved.
func setPayoutStatus(ctx context.Context, db bun.IDB, p model.Payout, to string, from ...string) (bool, error) {
	q := db.NewUpdate().Model((*model.Payout)(nil)).Set("status = ?", to).Set("updated_at = now()").
		Where("app_id = ?", p.AppID).Where("id = ?", p.ID).Where("status in (?)", bun.In(from))
	if to == statusCompleted {
		q = q.Set("completed_at = now()")
	}
	if closedStatuses[to] {
		q = q.Set("closed_at = now()")
	}
	if p.FailureCode != nil {
		q = q.Set("failure_code = ?", *p.FailureCode)
	}
	if p.FiatTransferID != nil {
		q = q.Set("fiat_transfer_id = ?", *p.FiatTransferID)
	}
	return changed(q.Exec(ctx))
}

// restampStranded marks a bank payout still waiting for its provider answer as retried now, if its wait ran out before olderThan.
func restampStranded(ctx context.Context, db bun.IDB, p model.Payout, olderThan time.Time) (bool, error) {
	return changed(db.NewUpdate().Model((*model.Payout)(nil)).Set("updated_at = now()").
		Where("app_id = ?", p.AppID).Where("id = ?", p.ID).Where("status = ?", statusSending).
		Where("fiat_transfer_id is null").Where("updated_at < ?", olderThan).Exec(ctx))
}

// readyPayouts returns ids of requested payouts whose app may sign and that wait for no approval, oldest first.
func readyPayouts(ctx context.Context, db bun.IDB, limit int) ([]model.Payout, error) {
	var rows []model.Payout
	err := db.NewSelect().Model(&rows).Column("payout.app_id", "payout.id").
		Join("join app on app.app_id = payout.app_id").
		Where("payout.status = ?", statusRequested).Where("app.signing_paused_at is null").
		Where("(payout.approvals_required = 0 or payout.approved_at is not null)").
		Apply(waitedOut).OrderExpr("payout.created_at").Limit(int64(limit)).Scan(ctx)
	return rows, store.Wrap(err)
}

// strandedFiatPayouts returns ids of bank payouts marked sending whose provider answer was never recorded.
func strandedFiatPayouts(ctx context.Context, db bun.IDB, olderThan time.Time, limit int) ([]model.Payout, error) {
	var rows []model.Payout
	err := db.NewSelect().Model(&rows).Column("payout.app_id", "payout.id").
		Join("join payout_destination as d on d.app_id = payout.app_id and d.id = payout.payout_destination_id").
		Where("payout.status = ?", statusSending).Where("d.kind = ?", kindBank).
		Where("payout.fiat_transfer_id is null").Where("payout.updated_at < ?", olderThan).
		Apply(waitedOut).OrderExpr("payout.created_at").Limit(int64(limit)).Scan(ctx)
	return rows, store.Wrap(err)
}

// waitedOut leaves out payouts still waiting out a dispatch failure.
func waitedOut(q *bun.SelectQuery) *bun.SelectQuery {
	return backoff.Ready(q, dispatchWork, "payout.id")
}

// activeWallet returns the oldest active platform wallet with the given role on a chain.
func activeWallet(ctx context.Context, db bun.IDB, role, chainID string) (model.PlatformWallet, bool, error) {
	var row model.PlatformWallet
	err := db.NewSelect().Model(&row).Where("role = ?", role).Where("chain_id = ?", chainID).
		Where("status = 'active'").OrderExpr("created_at").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, store.Wrap(err)
}

// activeLimit returns the live spending limit that lets a till pull an asset from its reserve.
func activeLimit(ctx context.Context, db bun.IDB, tillID uuid.UUID, assetID int) (model.ReserveSpendingLimit, bool, error) {
	var row model.ReserveSpendingLimit
	err := db.NewSelect().Model(&row).Where("till_wallet_id = ?", tillID).Where("asset_id = ?", assetID).
		Where("status = 'active'").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, store.Wrap(err)
}

// getAsset returns one asset.
func getAsset(ctx context.Context, db bun.IDB, id int) (model.Asset, error) {
	var row model.Asset
	err := db.NewSelect().Model(&row).Where("id = ?", id).Scan(ctx)
	return row, store.Wrap(err)
}

// insertMovement writes the payout's movement, or reads back the one already written under its key.
func insertMovement(ctx context.Context, db bun.IDB, mv *model.Movement) error {
	_, err := db.NewInsert().Model(mv).ExcludeColumn("created_at", "updated_at", "completed_at").
		On("conflict (idempotency_key) do nothing").Exec(ctx)
	if err != nil {
		return store.Wrap(err)
	}
	return store.Wrap(db.NewSelect().Model(mv).Where("idempotency_key = ?", mv.IdempotencyKey).Scan(ctx))
}

// cancelQueuedMovement cancels the payout's movement if nothing has been signed for it yet, and reports whether it did.
func cancelQueuedMovement(ctx context.Context, db bun.IDB, p model.Payout) (bool, error) {
	res, err := db.NewUpdate().Model((*model.Movement)(nil)).Set("status = 'cancelled'").Set("updated_at = now()").
		Where("app_id = ?", p.AppID).Where("payout_id = ?", p.ID).Where("status in ('requested','queued')").
		Where("not exists (select 1 from movement_leg l where l.movement_id = movement.id)").
		Exec(ctx)
	return changed(res, err)
}

// liveMovement reports whether the payout has a movement that is not cancelled, failed or finished.
func liveMovement(ctx context.Context, db bun.IDB, p model.Payout) (bool, error) {
	n, err := db.NewSelect().Model((*model.Movement)(nil)).
		Where("app_id = ?", p.AppID).Where("payout_id = ?", p.ID).Where("status not in ('cancelled','failed','completed')").
		Count(ctx)
	return n > 0, store.Wrap(err)
}

// changed reports whether a write touched at least one row.
func changed(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, store.Wrap(err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// openPayouts returns up to limit of the app's payouts still requested, held or sending, newest first.
func openPayouts(ctx context.Context, db bun.IDB, appID int, limit int) ([]model.Payout, error) {
	var rows []model.Payout
	err := db.NewSelect().Model(&rows).Where("app_id = ?", appID).
		Where("status in (?)", bun.In([]string{statusRequested, statusHeld, statusSending})).
		OrderExpr("id desc").Limit(int64(limit)).Scan(ctx)
	return rows, store.Wrap(err)
}

// payoutProposals returns the reserve proposal of each given payout that has one, with the signers its reserve needs, oldest first.
func payoutProposals(ctx context.Context, db bun.IDB, appID int, payoutIDs []uuid.UUID) ([]proposalRow, error) {
	var rows []proposalRow
	err := db.NewRaw(`
		SELECT m.payout_id, p.id AS proposal_id, p.status, w.threshold
		FROM movement AS m
		JOIN reserve_proposal AS p ON p.movement_id = m.id
		JOIN platform_wallet AS w ON w.id = p.platform_wallet_id
		WHERE m.app_id = ? AND m.payout_id IN (?)
		ORDER BY p.id`, appID, bun.In(payoutIDs)).Scan(ctx, &rows)
	return rows, store.Wrap(err)
}

// signatureCounts returns how many signers approved each given reserve proposal.
func signatureCounts(ctx context.Context, db bun.IDB, proposalIDs []uuid.UUID) (map[uuid.UUID]int, error) {
	var rows []struct {
		ProposalID uuid.UUID `bun:"reserve_proposal_id"`
		Signatures int       `bun:"signatures"`
	}
	err := db.NewRaw(`
		SELECT reserve_proposal_id, count(*) AS signatures
		FROM reserve_proposal_signature
		WHERE reserve_proposal_id IN (?)
		GROUP BY reserve_proposal_id`, bun.In(proposalIDs)).Scan(ctx, &rows)
	out := make(map[uuid.UUID]int, len(rows))
	for _, r := range rows {
		out[r.ProposalID] = r.Signatures
	}
	return out, store.Wrap(err)
}

// getPolicy returns the app's payout approval policy and whether it saved one; with none saved it returns the policy with approvals off.
func getPolicy(ctx context.Context, db bun.IDB, appID int) (model.PayoutApprovalPolicy, bool, error) {
	row := model.PayoutApprovalPolicy{AppID: appID}
	err := db.NewSelect().Model(&row).Where("app_id = ?", appID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return model.PayoutApprovalPolicy{AppID: appID}, false, nil
	}
	return row, err == nil, store.Wrap(err)
}

// savePolicy writes the app's payout approval policy over the one it had, if any.
func savePolicy(ctx context.Context, db bun.IDB, row *model.PayoutApprovalPolicy) error {
	_, err := db.NewInsert().Model(row).ExcludeColumn("created_at").
		On("conflict (app_id) do update").
		Set("threshold_usd = excluded.threshold_usd").
		Set("approvals_required = excluded.approvals_required").
		Set("admins_may_approve = excluded.admins_may_approve").
		Set("updated_by = excluded.updated_by").
		Set("updated_at = excluded.updated_at").
		Exec(ctx)
	return store.Wrap(err)
}

// decisionBy returns the decision one person made on a payout and whether they made one.
func decisionBy(ctx context.Context, db bun.IDB, p model.Payout, userID uuid.UUID) (model.PayoutDecision, bool, error) {
	var row model.PayoutDecision
	err := db.NewSelect().Model(&row).Where("app_id = ?", p.AppID).Where("payout_id = ?", p.ID).Where("console_user_id = ?", userID).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, store.Wrap(err)
}

// insertDecision writes one person's decision on a payout.
func insertDecision(ctx context.Context, db bun.IDB, d *model.PayoutDecision) error {
	_, err := db.NewInsert().Model(d).ExcludeColumn("created_at").Exec(ctx)
	return store.Wrap(err)
}

// countApprovals returns how many people approved a payout.
func countApprovals(ctx context.Context, db bun.IDB, p model.Payout) (int, error) {
	n, err := db.NewSelect().Model((*model.PayoutDecision)(nil)).
		Where("app_id = ?", p.AppID).Where("payout_id = ?", p.ID).Where("decision = ?", decisionApproved).Count(ctx)
	return int(n), store.Wrap(err)
}

// markApproved stamps a payout as approved once, so the dispatcher may send it.
func markApproved(ctx context.Context, db bun.IDB, p model.Payout) error {
	_, err := db.NewUpdate().Model((*model.Payout)(nil)).Set("approved_at = now()").Set("updated_at = now()").
		Where("app_id = ?", p.AppID).Where("id = ?", p.ID).Where("approved_at is null").Exec(ctx)
	return store.Wrap(err)
}

// payoutDecisions returns every decision made on the given payouts of one app, oldest first.
func payoutDecisions(ctx context.Context, db bun.IDB, appID int, payoutIDs []uuid.UUID) ([]model.PayoutDecision, error) {
	var rows []model.PayoutDecision
	err := db.NewSelect().Model(&rows).Where("app_id = ?", appID).Where("payout_id in (?)", bun.In(payoutIDs)).
		OrderExpr("created_at, console_user_id").Scan(ctx)
	return rows, store.Wrap(err)
}
