// Hands out EVM transaction numbers from the wallet_nonce table, one writer per sending address. Take hands out
// the next number and moves the counter on in one upsert, which holds the row lock until the caller's
// transaction ends, so two sends from the same address can never get the same number. AtLeast raises the
// counter to the chain's own pending count when we fall behind it, and never lowers it.

package nonce

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

// Take returns the next transaction number for the address and reserves it; call it inside the transaction that records the leg.
func Take(ctx context.Context, tx bun.Tx, chainID, address string) (int64, error) {
	var next int64
	err := tx.QueryRowContext(ctx, `
		insert into wallet_nonce as w (chain_id, address, next_nonce)
		values (?, ?, 1)
		on conflict (chain_id, address)
		do update set next_nonce = w.next_nonce + 1, updated_at = now()
		returning w.next_nonce`, chainID, address).Scan(&next)
	if err != nil {
		return 0, fmt.Errorf("nonce: take for %s on %s: %w", address, chainID, err)
	}
	return next - 1, nil
}

// AtLeast makes sure the next number handed out for the address is no lower than pending, the chain's own count.
func AtLeast(ctx context.Context, db bun.IDB, chainID, address string, pending int64) error {
	_, err := db.ExecContext(ctx, `
		insert into wallet_nonce as w (chain_id, address, next_nonce)
		values (?, ?, ?)
		on conflict (chain_id, address)
		do update set next_nonce = greatest(w.next_nonce, excluded.next_nonce), updated_at = now()`, chainID, address, pending)
	if err != nil {
		return fmt.Errorf("nonce: sync %s on %s: %w", address, chainID, err)
	}
	return nil
}
