// Reads Solana through pkg/solana. SPL tokens move between token accounts, not wallets, so for every wallet
// address we watch and every mint we know, the reader lists the transactions of that wallet's associated token
// account and keeps the transfers whose sending or receiving owner is one of ours. Only known mints are seen;
// a token we have no asset row for never reaches the associated accounts we look at. Owners are base58 and
// case sensitive, so they are kept as they are.

package chainreader

import (
	"context"
	"errors"
	"slices"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
)

// signaturePage is how many transactions are asked for at once per token account.
const signaturePage = 1000

// SkippedHash is the hash stored for a Solana slot that produced no block.
const SkippedHash = "skipped"

// SolanaChain is the part of pkg/solana's client the reader needs.
type SolanaChain interface {
	Slot(ctx context.Context) (uint64, error)
	Block(ctx context.Context, slot uint64) (solana.BlockRef, error)
	Signatures(ctx context.Context, address, before, until string, limit int) ([]solana.SignatureRef, error)
	Transfers(ctx context.Context, signature string, mints []string) ([]solana.TokenTransfer, error)
}

// SolanaSource reads token transfers of the given mints from Solana.
type SolanaSource struct {
	chain SolanaChain
	mints []string
}

// NewSolanaSource returns a Source for Solana that watches the given token mints.
func NewSolanaSource(chain SolanaChain, mints []string) *SolanaSource {
	return &SolanaSource{chain: chain, mints: mints}
}

// Head returns the newest slot and its block hash.
func (s *SolanaSource) Head(ctx context.Context) (Block, error) {
	slot, err := s.chain.Slot(ctx)
	if err != nil {
		return Block{}, err
	}
	hash, err := s.BlockHash(ctx, int64(slot))
	if err != nil {
		return Block{}, err
	}
	return Block{Number: int64(slot), Hash: hash}, nil
}

// BlockHash returns the block hash of a slot, or SkippedHash when the slot has no block.
func (s *SolanaSource) BlockHash(ctx context.Context, number int64) (string, error) {
	b, err := s.chain.Block(ctx, uint64(number))
	if errors.Is(err, solana.ErrBlockSkipped) {
		return SkippedHash, nil
	}
	if err != nil {
		return "", err
	}
	return b.Hash, nil
}

// Transfers returns the transfers of known mints in slots from to to, inclusive, whose sending or receiving owner is in addrs.
func (s *SolanaSource) Transfers(ctx context.Context, from, to int64, addrs []string) ([]Observed, error) {
	var out []Observed
	seen := map[string]bool{}
	hashes := map[uint64]string{}
	for _, owner := range addrs {
		for _, mint := range s.mints {
			ata, err := solana.FindATA(owner, mint, sol.TokenProgramID.String())
			if err != nil {
				continue
			}
			sigs, err := s.signaturesIn(ctx, ata, from, to)
			if err != nil {
				return nil, err
			}
			for _, sig := range sigs {
				if seen[sig.Signature] {
					continue
				}
				seen[sig.Signature] = true
				found, err := s.transfersOf(ctx, sig, addrs, hashes)
				if err != nil {
					return nil, err
				}
				out = append(out, found...)
			}
		}
	}
	return out, nil
}

// signaturesIn pages back through a token account's transactions and keeps the successful ones in the slot range.
func (s *SolanaSource) signaturesIn(ctx context.Context, account string, from, to int64) ([]solana.SignatureRef, error) {
	var out []solana.SignatureRef
	before := ""
	for {
		page, err := s.chain.Signatures(ctx, account, before, "", signaturePage)
		if err != nil {
			return nil, err
		}
		for _, sig := range page {
			if !sig.Failed && int64(sig.Slot) >= from && int64(sig.Slot) <= to {
				out = append(out, sig)
			}
		}
		if len(page) < signaturePage || int64(page[len(page)-1].Slot) < from {
			return out, nil
		}
		before = page[len(page)-1].Signature
	}
}

// transfersOf reads one transaction and keeps its transfers that have one of our owners on either side.
func (s *SolanaSource) transfersOf(ctx context.Context, sig solana.SignatureRef, addrs []string, hashes map[uint64]string) ([]Observed, error) {
	found, err := s.chain.Transfers(ctx, sig.Signature, s.mints)
	if err != nil {
		return nil, err
	}
	var out []Observed
	for _, t := range found {
		if !slices.Contains(addrs, t.FromOwner) && !slices.Contains(addrs, t.ToOwner) {
			continue
		}
		hash, ok := hashes[t.Slot]
		if !ok {
			if hash, err = s.BlockHash(ctx, int64(t.Slot)); err != nil {
				return nil, err
			}
			hashes[t.Slot] = hash
		}
		out = append(out, Observed{
			TxHash: t.Signature, EventIndex: t.Position, BlockNumber: int64(t.Slot), BlockHash: hash,
			Token: t.Mint, Amount: t.Amount, From: t.FromOwner, To: t.ToOwner,
		})
	}
	return out, nil
}
