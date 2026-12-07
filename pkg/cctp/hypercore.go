// Builds the hook data Circle's Forwarding Service reads. Deposits into HyperCore
// burn with hook data addressed to the CctpForwarder on HyperEVM; plain forwarded
// transfers carry only the header; HyperCore withdrawals to Solana carry the
// createATA hook. The withdrawal action itself lives in pkg/hyperliquid.

package cctp

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	sol "github.com/gagliardetto/solana-go"
)

// forwardMagic is the ASCII prefix the CctpForwarder looks for, zero padded to 24 bytes.
const forwardMagic = "cctp-forward"

// HyperCoreDeposit describes a burn that should land in one HyperCore account.
type HyperCoreDeposit struct {
	Amount    *big.Int
	BurnToken common.Address
	Recipient common.Address
	Dex       uint32
	MaxFee    *big.Int
	Finality  Finality
}

// ForwardHookData encodes the CctpForwarder hook that deposits into recipient's HyperCore balance on dex.
func ForwardHookData(recipient common.Address, dex uint32) []byte {
	out := make([]byte, 56)
	copy(out, forwardMagic)
	binary.BigEndian.PutUint32(out[24:28], 0)
	binary.BigEndian.PutUint32(out[28:32], 24)
	copy(out[32:52], recipient.Bytes())
	binary.BigEndian.PutUint32(out[52:56], dex)
	return out
}

// ForwardOnlyHookData is the version 0 header alone, which asks Circle to mint on the destination with no extra hook.
func ForwardOnlyHookData() []byte {
	out := make([]byte, 32)
	copy(out, forwardMagic)
	return out
}

// SolanaCreateATAHookData is the hook a HyperCore withdrawal to Solana carries so Circle creates the owner's USDC account if missing.
func SolanaCreateATAHookData(owner sol.PublicKey) []byte {
	out := make([]byte, 24, 57)
	copy(out, forwardMagic)
	out = append(out, 0x01)
	return append(out, owner.Bytes()...)
}

// BurnRequest turns a HyperCore deposit into a burn whose mint recipient and caller are both the CctpForwarder.
func (d HyperCoreDeposit) BurnRequest(addrs Addresses) BurnRequest {
	forwarder := AddressToBytes32(addrs.CctpForwarder)
	return BurnRequest{
		Amount:            d.Amount,
		DestinationDomain: DomainHyperEVM,
		MintRecipient:     forwarder,
		BurnToken:         d.BurnToken,
		DestinationCaller: forwarder,
		MaxFee:            d.MaxFee,
		Finality:          d.Finality,
		HookData:          ForwardHookData(d.Recipient, d.Dex),
	}
}
