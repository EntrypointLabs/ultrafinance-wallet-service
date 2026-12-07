// Reads an EVM chain (Base, HyperEVM) through pkg/evm. Every ERC-20 Transfer log, of any token, that has one of
// our addresses as sender or receiver is a transfer; wrong tokens are kept so they can be shown as unattributed.
// Addresses and hashes are lower case, the form the database stores.

package chainreader

import (
	"context"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/evm"
)

// EVMChain is the part of pkg/evm's client the reader needs.
type EVMChain interface {
	Head(ctx context.Context) (evm.BlockRef, error)
	BlockAt(ctx context.Context, n uint64) (evm.BlockRef, error)
	TransfersTouching(ctx context.Context, from, to uint64, tokens, addrs []common.Address) ([]evm.Transfer, error)
}

// EVMSource reads token transfers from an EVM chain.
type EVMSource struct {
	chain EVMChain
}

// NewEVMSource returns a Source for an EVM chain.
func NewEVMSource(chain EVMChain) *EVMSource {
	return &EVMSource{chain: chain}
}

// Head returns the chain's newest block.
func (s *EVMSource) Head(ctx context.Context) (Block, error) {
	b, err := s.chain.Head(ctx)
	if err != nil {
		return Block{}, err
	}
	return Block{Number: int64(b.Number), Hash: lower(b.Hash.Hex())}, nil
}

// BlockHash returns the hash of the block at number.
func (s *EVMSource) BlockHash(ctx context.Context, number int64) (string, error) {
	b, err := s.chain.BlockAt(ctx, uint64(number))
	if err != nil {
		return "", err
	}
	return lower(b.Hash.Hex()), nil
}

// Transfers returns every token transfer between from and to, inclusive, that has one of addrs on either side.
func (s *EVMSource) Transfers(ctx context.Context, from, to int64, addrs []string) ([]Observed, error) {
	if len(addrs) == 0 {
		return nil, nil
	}
	list := make([]common.Address, 0, len(addrs))
	for _, a := range addrs {
		list = append(list, common.HexToAddress(a))
	}
	found, err := s.chain.TransfersTouching(ctx, uint64(from), uint64(to), nil, list)
	if err != nil {
		return nil, err
	}
	out := make([]Observed, 0, len(found))
	for _, t := range found {
		out = append(out, Observed{
			TxHash:      lower(t.TxHash.Hex()),
			EventIndex:  int(t.LogIndex),
			BlockNumber: int64(t.BlockNumber),
			BlockHash:   lower(t.BlockHash.Hex()),
			Token:       lower(t.Token.Hex()),
			Amount:      t.Amount,
			From:        lower(t.From.Hex()),
			To:          lower(t.To.Hex()),
		})
	}
	return out, nil
}

// lower returns s in lower case, the form addresses and hashes are stored in.
func lower(s string) string {
	return strings.ToLower(s)
}
