// The shapes a chain is read through. A Source turns one chain's own records into Observed transfers with a
// block number and hash, so the reader never knows which chain it is reading. A Handler is called for every
// confirmed transfer that no movement of ours explains.

package chainreader

import (
	"context"
	"math/big"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// Block is one block of a chain, named by its number and hash.
type Block struct {
	Number int64
	Hash   string
}

// Observed is one token transfer as a chain reports it, before we decide whose it is.
type Observed struct {
	TxHash      string
	EventIndex  int
	BlockNumber int64
	BlockHash   string
	Token       string
	Amount      *big.Int
	From        string
	To          string
}

// Source reads one chain: its newest block, the hash of any block, and the transfers touching a set of addresses.
type Source interface {
	Head(ctx context.Context) (Block, error)
	BlockHash(ctx context.Context, number int64) (string, error)
	Transfers(ctx context.Context, from, to int64, addrs []string) ([]Observed, error)
}

// Handler decides what a confirmed transfer that matches none of our movement legs means, inside the confirming transaction.
type Handler interface {
	OnConfirmed(ctx context.Context, tx bun.Tx, t model.OnchainTransfer) error
}
