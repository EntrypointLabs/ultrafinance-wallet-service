// Reads HyperCore through pkg/hyperliquid's ledger updates. A "block" is a millisecond timestamp whose hash is made
// from that number, so it never reorganises. A send with a nonce is named hl:<sender>:<nonce>, the reference our
// movement legs store; one without is named by its hash. USDC sends (internalTransfer, send, spotTransfer of USDC)
// become transfers in base units of the HyperCore USDC asset, rounded toward zero; other tokens and sends that
// round to zero are ignored. Addresses are lower case.

package chainreader

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/hyperliquid"
)

// hyperCoreLag keeps the reader this far behind the clock, so updates still being written are not skipped.
const hyperCoreLag = 5 * time.Second

// HyperCoreChain is the part of pkg/hyperliquid's client the reader needs.
type HyperCoreChain interface {
	LedgerUpdates(ctx context.Context, account string, start, end time.Time) ([]hyperliquid.LedgerUpdate, error)
}

// HyperCoreSource reads USDC sends between HyperCore accounts.
type HyperCoreSource struct {
	chain    HyperCoreChain
	token    string
	decimals int16
	now      func() time.Time
}

// NewHyperCoreSource returns a Source for HyperCore; token and decimals are the HyperCore USDC asset's contract_address and decimals.
func NewHyperCoreSource(chain HyperCoreChain, token string, decimals int16, now func() time.Time) *HyperCoreSource {
	if now == nil {
		now = time.Now
	}
	return &HyperCoreSource{chain: chain, token: token, decimals: decimals, now: now}
}

// Head returns the current time, less a small lag, as the newest block.
func (s *HyperCoreSource) Head(_ context.Context) (Block, error) {
	ms := s.now().Add(-hyperCoreLag).UnixMilli()
	return Block{Number: ms, Hash: timeHash(ms)}, nil
}

// BlockHash returns the made-up hash of a millisecond timestamp.
func (s *HyperCoreSource) BlockHash(_ context.Context, number int64) (string, error) {
	return timeHash(number), nil
}

// Transfers returns USDC sends between from and to milliseconds, inclusive, that have one of addrs on either side.
func (s *HyperCoreSource) Transfers(ctx context.Context, from, to int64, addrs []string) ([]Observed, error) {
	var out []Observed
	seen := map[string]bool{}
	for _, account := range addrs {
		updates, err := s.chain.LedgerUpdates(ctx, account, time.UnixMilli(from), time.UnixMilli(to))
		if err != nil {
			return nil, err
		}
		for _, u := range updates {
			o, ok := s.observe(u)
			if !ok || seen[o.TxHash] || o.BlockNumber < from || o.BlockNumber > to {
				continue
			}
			seen[o.TxHash] = true
			out = append(out, o)
		}
	}
	return out, nil
}

// sendDelta holds the fields of the ledger update kinds that move USDC between accounts.
type sendDelta struct {
	Type        string `json:"type"`
	USDC        string `json:"usdc"`
	Token       string `json:"token"`
	Amount      string `json:"amount"`
	User        string `json:"user"`
	Destination string `json:"destination"`
}

// observe turns one ledger update into a transfer, if it is a USDC send between two accounts.
func (s *HyperCoreSource) observe(u hyperliquid.LedgerUpdate) (Observed, bool) {
	var d sendDelta
	if err := json.Unmarshal(u.Delta, &d); err != nil {
		return Observed{}, false
	}
	raw := ""
	switch d.Type {
	case "internalTransfer":
		raw = d.USDC
	case "send", "spotTransfer":
		if d.Token == "USDC" {
			raw = d.Amount
		}
	}
	amount, err := model.ParseUnitsDown(raw, s.decimals)
	if raw == "" || err != nil || amount.Sign() <= 0 || d.User == "" || d.Destination == "" {
		return Observed{}, false
	}
	return Observed{
		TxHash: u.ActionRef(), EventIndex: 0, BlockNumber: u.Time, BlockHash: timeHash(u.Time),
		Token: s.token, Amount: amount.BigInt(), From: lower(d.User), To: lower(d.Destination),
	}, true
}

// timeHash names a HyperCore millisecond the way a block hash names a block.
func timeHash(ms int64) string {
	return "t" + strconv.FormatInt(ms, 10)
}
