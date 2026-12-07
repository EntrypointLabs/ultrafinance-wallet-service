// Reads back the CCTP instructions this package builds for Solana: which one an instruction's data is, and what a
// deposit_for_burn carries. Code that must check a transaction before it is signed uses these to see exactly where a
// burn sends its coins.

package cctp

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// These are the Solana CCTP instructions a till's transaction may name.
const (
	SolanaIxDepositForBurn         = "deposit_for_burn"
	SolanaIxDepositForBurnWithHook = "deposit_for_burn_with_hook"
	SolanaIxReceiveMessage         = "receive_message"
	SolanaIxReclaimEventAccount    = "reclaim_event_account"
)

var ErrNotSolanaBurn = errors.New("cctp: data is not a Solana deposit_for_burn")

// SolanaInstructionName returns which of the known Solana CCTP instructions data is, or "" for any other.
func SolanaInstructionName(data []byte) string {
	if len(data) < 8 {
		return ""
	}
	for _, name := range []string{SolanaIxDepositForBurn, SolanaIxDepositForBurnWithHook, SolanaIxReceiveMessage, SolanaIxReclaimEventAccount} {
		if bytes.Equal(data[:8], anchorDiscriminator(name)) {
			return name
		}
	}
	return ""
}

// DecodeSolanaDepositForBurn reads a deposit_for_burn's arguments, with or without a hook, and refuses any bytes left over.
func DecodeSolanaDepositForBurn(data []byte) (SolanaBurn, error) {
	name := SolanaInstructionName(data)
	if name != SolanaIxDepositForBurn && name != SolanaIxDepositForBurnWithHook {
		return SolanaBurn{}, ErrNotSolanaBurn
	}
	const fixed = 8 + 8 + 4 + 32 + 32 + 8 + 4
	if len(data) < fixed {
		return SolanaBurn{}, ErrNotSolanaBurn
	}
	var b SolanaBurn
	at := 8
	b.Amount = binary.LittleEndian.Uint64(data[at:])
	at += 8
	b.DestinationDomain = Domain(binary.LittleEndian.Uint32(data[at:]))
	at += 4
	copy(b.MintRecipient[:], data[at:at+32])
	at += 32
	copy(b.DestinationCaller[:], data[at:at+32])
	at += 32
	b.MaxFee = binary.LittleEndian.Uint64(data[at:])
	at += 8
	b.Finality = Finality(binary.LittleEndian.Uint32(data[at:]))
	at += 4
	if name == SolanaIxDepositForBurnWithHook {
		if len(data) < at+4 {
			return SolanaBurn{}, ErrNotSolanaBurn
		}
		n := int(binary.LittleEndian.Uint32(data[at:]))
		at += 4
		if n == 0 || len(data) < at+n {
			return SolanaBurn{}, ErrNotSolanaBurn
		}
		b.HookData = append([]byte(nil), data[at:at+n]...)
		at += n
	}
	if at != len(data) {
		return SolanaBurn{}, ErrNotSolanaBurn
	}
	return b, nil
}
