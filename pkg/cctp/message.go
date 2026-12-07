// Decodes a CCTP v2 message and its burn message body from raw bytes, using the
// fixed offsets in Circle's technical guide. The decoded fee is what Circle
// actually kept, which the ledger books as circle_fee.

package cctp

import (
	"encoding/binary"
	"errors"
	"math/big"
)

// Byte offsets of the message header and the burn message body.
const (
	headerLen          = 148
	burnBodyMinLen     = 228
	nonceOffset        = 12
	senderOffset       = 44
	recipientOffset    = 76
	destCallerOffset   = 108
	minFinalityOffset  = 140
	execFinalityOffset = 144
)

// ErrShortMessage means the bytes are too short to be a CCTP v2 burn message.
var ErrShortMessage = errors.New("cctp: message too short")

// Message is a decoded CCTP v2 burn message.
type Message struct {
	Version                   uint32
	SourceDomain              Domain
	DestinationDomain         Domain
	Nonce                     [32]byte
	Sender                    [32]byte
	Recipient                 [32]byte
	DestinationCaller         [32]byte
	MinFinalityThreshold      Finality
	FinalityThresholdExecuted Finality
	BurnToken                 [32]byte
	MintRecipient             [32]byte
	Amount                    *big.Int
	MessageSender             [32]byte
	MaxFee                    *big.Int
	FeeExecuted               *big.Int
	ExpirationBlock           *big.Int
	HookData                  []byte
}

// DecodeMessage parses a CCTP v2 message whose body is a burn message.
func DecodeMessage(b []byte) (Message, error) {
	if len(b) < headerLen+burnBodyMinLen {
		return Message{}, ErrShortMessage
	}
	body := b[headerLen:]
	m := Message{
		Version:                   binary.BigEndian.Uint32(b[0:4]),
		SourceDomain:              Domain(binary.BigEndian.Uint32(b[4:8])),
		DestinationDomain:         Domain(binary.BigEndian.Uint32(b[8:12])),
		MinFinalityThreshold:      Finality(binary.BigEndian.Uint32(b[minFinalityOffset:execFinalityOffset])),
		FinalityThresholdExecuted: Finality(binary.BigEndian.Uint32(b[execFinalityOffset:headerLen])),
		Amount:                    new(big.Int).SetBytes(body[68:100]),
		MaxFee:                    new(big.Int).SetBytes(body[132:164]),
		FeeExecuted:               new(big.Int).SetBytes(body[164:196]),
		ExpirationBlock:           new(big.Int).SetBytes(body[196:228]),
		HookData:                  append([]byte(nil), body[228:]...),
	}
	copy(m.Nonce[:], b[nonceOffset:senderOffset])
	copy(m.Sender[:], b[senderOffset:recipientOffset])
	copy(m.Recipient[:], b[recipientOffset:destCallerOffset])
	copy(m.DestinationCaller[:], b[destCallerOffset:minFinalityOffset])
	copy(m.BurnToken[:], body[4:36])
	copy(m.MintRecipient[:], body[36:68])
	copy(m.MessageSender[:], body[100:132])
	return m, nil
}

// MintedAmount is what the mint recipient receives: the burned amount less the fee Circle kept.
func (m Message) MintedAmount() *big.Int {
	return new(big.Int).Sub(m.Amount, m.FeeExecuted)
}
