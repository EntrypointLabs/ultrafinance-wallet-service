// What a Hyperliquid builder fee needs: the approveBuilderFee action a customer's wallet signs once to let our
// builder charge up to a rate, the info queries for the approved rate and the builder's unclaimed rewards, and the
// claimRewards action the builder signs to collect them. claimRewards is an L1 action, so it is packed with msgpack
// and signed as an "Agent" message like a trade; approveBuilderFee is user-signed like usdSend.

package hyperliquid

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	rhl "github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/shopspring/decimal"
)

// approveBuilderFeeSpec matches the field list of Hyperliquid's own SDK for approveBuilderFee.
var approveBuilderFeeSpec = actionSpec{"approveBuilderFee", "HyperliquidTransaction:ApproveBuilderFee", []field{
	{"hyperliquidChain", "string"}, {"maxFeeRate", "string"}, {"builder", "address"}, {"nonce", "uint64"},
}, "nonce"}

// FeeRatePercent writes a fee in tenths of a basis point as the percent string approveBuilderFee carries, such as "0.1%" for 100.
func FeeRatePercent(tenthBps int) string {
	return decimal.New(int64(tenthBps), -3).String() + "%"
}

// ApproveBuilderFee builds the action by which account from lets builder charge it up to tenthBps tenths of a basis point.
func (c *Client) ApproveBuilderFee(from, builder string, tenthBps int, nonce int64) (Action, error) {
	if !common.IsHexAddress(builder) {
		return Action{}, fmt.Errorf("%w: builder is not an address", venue.ErrInvalidOrder)
	}
	if tenthBps < 1 || tenthBps > MaxBuilderFeeTenthBps {
		return Action{}, fmt.Errorf("%w: builder fee must be 1 to %d tenths of a basis point", venue.ErrInvalidOrder, MaxBuilderFeeTenthBps)
	}
	return c.build(approveBuilderFeeSpec, from, nonce, map[string]any{
		"maxFeeRate": FeeRatePercent(tenthBps), "builder": strings.ToLower(builder),
	})
}

// MaxBuilderFee returns the highest fee, in tenths of a basis point, that user has approved builder to charge; 0 means none.
func (c *Client) MaxBuilderFee(ctx context.Context, user, builder string) (int, error) {
	var out int
	err := c.info(ctx, map[string]any{"type": "maxBuilderFee", "user": strings.ToLower(user), "builder": strings.ToLower(builder)}, &out)
	return out, err
}

// UnclaimedRewards returns the USDC an account has earned as referrer or builder and not yet claimed, as Hyperliquid writes it.
func (c *Client) UnclaimedRewards(ctx context.Context, account string) (string, error) {
	var out struct {
		UnclaimedRewards string `json:"unclaimedRewards"`
	}
	if err := c.info(ctx, map[string]any{"type": "referral", "user": strings.ToLower(account)}, &out); err != nil {
		return "", err
	}
	if out.UnclaimedRewards == "" {
		return "0", nil
	}
	return out.UnclaimedRewards, nil
}

// claimRewardsAction is the L1 action that moves an account's unclaimed rewards into its balance.
type claimRewardsAction struct {
	Type string `json:"type" msgpack:"type"`
}

// L1Action is an L1 action ready to be signed as an Agent message and submitted.
type L1Action struct {
	Signer       string
	Nonce        int64
	ConnectionID string
	TypedData    []byte
	body         any
}

// ClaimRewards builds the claimRewards action for account at nonce, with the Agent message its wallet signs.
func (c *Client) ClaimRewards(account string, nonce int64) (L1Action, error) {
	if !common.IsHexAddress(account) || nonce <= 0 {
		return L1Action{}, fmt.Errorf("%w: claim needs an account and a positive nonce", venue.ErrInvalidOrder)
	}
	action := claimRewardsAction{Type: "claimRewards"}
	packed, err := rhl.PackAction(action)
	if err != nil {
		return L1Action{}, err
	}
	hash := rhl.PackedActionHash(packed, "", nonce)
	payload, err := rhl.PhantomAgentTypedData(hash, c.mainnet)
	if err != nil {
		return L1Action{}, err
	}
	return L1Action{Signer: strings.ToLower(account), Nonce: nonce, ConnectionID: hexutil.Encode(hash), TypedData: payload, body: action}, nil
}

// SubmitL1 posts a signed L1 action to /exchange; venue.ErrUnconfirmed means it may have gone through.
func (c *Client) SubmitL1(ctx context.Context, a L1Action, sig Signature) error {
	return c.exchange(ctx, map[string]any{"action": a.body, "nonce": a.Nonce, "signature": sig, "vaultAddress": json.RawMessage("null")})
}
