// The Signer interface and SignAndSend, which has a signer sign a transaction, checks it, and broadcasts it.
// The signer gets the serialized unsigned transaction and returns it signed; Privy implements it elsewhere.
// SignAndSend refuses a signed transaction whose message differs from the one we built or that lacks a signature;
// SignFor checks only the one signer's signature, for a transaction another party co-signs.

package solana

import (
	"bytes"
	"context"
	"fmt"

	sol "github.com/gagliardetto/solana-go"
)

// Signer signs a serialized Solana transaction for one of our wallet addresses.
type Signer interface {
	SignTransaction(ctx context.Context, address string, unsignedTx []byte) ([]byte, error)
}

// SignAndSend has the signer sign a transaction as the given address, checks the result and broadcasts it.
func (c *Client) SignAndSend(ctx context.Context, s Signer, address string, tx *sol.Transaction) (string, error) {
	signed, err := Sign(ctx, s, address, tx)
	if err != nil {
		return "", err
	}
	return c.Send(ctx, signed)
}

// Sign has the signer sign a transaction and returns it only if the message is unchanged and every signature is present.
func Sign(ctx context.Context, s Signer, address string, tx *sol.Transaction) (*sol.Transaction, error) {
	signed, err := signUnchanged(ctx, s, address, tx)
	if err != nil {
		return nil, err
	}
	if len(signed.Signatures) == 0 {
		return nil, ErrNotSigned
	}
	for _, sig := range signed.Signatures {
		if sig.IsZero() {
			return nil, ErrNotSigned
		}
	}
	return signed, nil
}

// SignFor has the signer sign a transaction someone else also signs, and returns it only if the message is unchanged
// and address's own signature is present; the other signatures are left for their owners.
func SignFor(ctx context.Context, s Signer, address string, tx *sol.Transaction) (*sol.Transaction, error) {
	signed, err := signUnchanged(ctx, s, address, tx)
	if err != nil {
		return nil, err
	}
	signers := signed.Message.Signers()
	for i, key := range signers {
		if key.String() == address && i < len(signed.Signatures) && !signed.Signatures[i].IsZero() {
			return signed, nil
		}
	}
	return nil, ErrNotSigned
}

// signUnchanged has the signer sign a transaction and refuses the result if its message differs from the one sent.
func signUnchanged(ctx context.Context, s Signer, address string, tx *sol.Transaction) (*sol.Transaction, error) {
	unsigned, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("solana: encode transaction: %w", err)
	}
	raw, err := s.SignTransaction(ctx, address, unsigned)
	if err != nil {
		return nil, fmt.Errorf("solana: sign transaction: %w", err)
	}
	signed, err := sol.TransactionFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("solana: decode signed transaction: %w", err)
	}
	want, err := tx.Message.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("solana: encode message: %w", err)
	}
	got, err := signed.Message.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("solana: encode signed message: %w", err)
	}
	if !bytes.Equal(want, got) {
		return nil, ErrSignerAltered
	}
	return signed, nil
}
