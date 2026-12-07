// Tests the cctp package without a network: calldata selectors and layout,
// forwarding hook bytes, fee maths against Circle's worked example, message
// decoding, Solana instruction shape and decoding, what a burn to each kind of
// till carries, and the Iris client against httptest.

package cctp

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	sol "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/require"
)

// fakeSender records every transaction it is asked to send.
type fakeSender struct {
	sent []common.Address
}

// SendTransaction records the target and returns a hash derived from the call count.
func (f *fakeSender) SendTransaction(_ context.Context, to common.Address, _ []byte) (common.Hash, error) {
	f.sent = append(f.sent, to)
	return common.BigToHash(big.NewInt(int64(len(f.sent)))), nil
}

// selector returns the first four bytes of the keccak hash of a function signature.
func selector(sig string) []byte {
	return crypto.Keccak256([]byte(sig))[:4]
}

// sampleMessage builds a CCTP v2 burn message with the given amount and fee.
func sampleMessage(amount, fee int64) []byte {
	b := make([]byte, headerLen+burnBodyMinLen)
	binary.BigEndian.PutUint32(b[0:4], 1)
	binary.BigEndian.PutUint32(b[4:8], uint32(DomainBase))
	binary.BigEndian.PutUint32(b[8:12], uint32(DomainSolana))
	b[nonceOffset+31] = 7
	binary.BigEndian.PutUint32(b[minFinalityOffset:], uint32(FinalityFast))
	binary.BigEndian.PutUint32(b[execFinalityOffset:], uint32(FinalityFast))
	body := b[headerLen:]
	copy(body[4:36], common.LeftPadBytes(testnetAddresses.BaseUSDC.Bytes(), 32))
	big.NewInt(amount).FillBytes(body[68:100])
	big.NewInt(fee * 2).FillBytes(body[132:164])
	big.NewInt(fee).FillBytes(body[164:196])
	return b
}

// TestEVMCalldata checks the selectors and argument encoding of every EVM call.
func TestEVMCalldata(t *testing.T) {
	approve, err := ApproveCalldata(testnetAddresses.TokenMessengerV2, big.NewInt(5))
	require.NoError(t, err)
	require.Equal(t, "095ea7b3", hex.EncodeToString(approve[:4]))

	req := BurnRequest{
		Amount: big.NewInt(10_000_000), DestinationDomain: DomainHyperEVM,
		MintRecipient: AddressToBytes32(testnetAddresses.CctpForwarder), BurnToken: testnetAddresses.BaseUSDC,
		MaxFee: big.NewInt(1000), Finality: FinalityFast,
	}
	plain, err := DepositForBurnCalldata(req)
	require.NoError(t, err)
	require.Equal(t, selector("depositForBurn(uint256,uint32,bytes32,address,bytes32,uint256,uint32)"), plain[:4])
	require.Len(t, plain, 4+7*32)
	require.Equal(t, uint64(19), new(big.Int).SetBytes(plain[4+32:4+64]).Uint64())

	req.HookData = ForwardHookData(common.HexToAddress("0x1111111111111111111111111111111111111111"), HyperCoreDexPerp)
	hooked, err := DepositForBurnCalldata(req)
	require.NoError(t, err)
	require.Equal(t, selector("depositForBurnWithHook(uint256,uint32,bytes32,address,bytes32,uint256,uint32,bytes)"), hooked[:4])

	recv, err := ReceiveMessageCalldata([]byte{1}, []byte{2})
	require.NoError(t, err)
	require.Equal(t, "57ecfd28", hex.EncodeToString(recv[:4]))

	req.MaxFee = big.NewInt(10_000_000)
	_, err = DepositForBurnCalldata(req)
	require.ErrorIs(t, err, ErrFeeNotBelowAmount)
}

// TestEVMBurnerSendsApproveThenBurn checks the approve goes to the token and the burn to the messenger.
func TestEVMBurnerSendsApproveThenBurn(t *testing.T) {
	s := &fakeSender{}
	b := NewEVMBurner(s, testnetAddresses.TokenMessengerV2)
	res, err := b.Burn(context.Background(), HyperCoreDeposit{
		Amount: big.NewInt(5_000_000), BurnToken: testnetAddresses.BaseUSDC,
		Recipient: common.HexToAddress("0x2222222222222222222222222222222222222222"),
		MaxFee:    big.NewInt(300_000), Finality: FinalityStandard,
	}.BurnRequest(testnetAddresses))
	require.NoError(t, err)
	require.Equal(t, []common.Address{testnetAddresses.BaseUSDC, testnetAddresses.TokenMessengerV2}, s.sent)
	require.NotEqual(t, res.ApproveTx, res.BurnTx)
}

// TestForwardHookData checks the hook bytes against Circle's documented layout.
func TestForwardHookData(t *testing.T) {
	got := ForwardHookData(common.HexToAddress("0xAbCdEf0123456789aBcDeF0123456789AbCdEf01"), HyperCoreDexSpot)
	want := hex.EncodeToString([]byte("cctp-forward")) + "000000000000000000000000" +
		"00000000" + "00000018" + "abcdef0123456789abcdef0123456789abcdef01" + "ffffffff"
	require.Equal(t, want, hex.EncodeToString(got))
}

// TestMaxFee reproduces Circle's 10 USDC Ethereum to HyperCore example.
func TestMaxFee(t *testing.T) {
	require.Equal(t, "217109", MaxFee(big.NewInt(10_000_000), 1, big.NewInt(216_109), 0).String())
	require.Equal(t, "1200", MaxFee(big.NewInt(10_000_000), 1, nil, 20).String())
	require.Equal(t, "0", MaxFee(big.NewInt(10_000_000), 0, nil, 20).String())
}

// TestDecodeMessage checks header and burn body fields come back out.
func TestDecodeMessage(t *testing.T) {
	m, err := DecodeMessage(sampleMessage(10_000_000, 1000))
	require.NoError(t, err)
	require.Equal(t, DomainBase, m.SourceDomain)
	require.Equal(t, DomainSolana, m.DestinationDomain)
	require.Equal(t, FinalityFast, m.FinalityThresholdExecuted)
	require.Equal(t, "1000", m.FeeExecuted.String())
	require.Equal(t, "9999000", m.MintedAmount().String())
	_, err = DecodeMessage(make([]byte, 10))
	require.ErrorIs(t, err, ErrShortMessage)
}

// TestSolanaInstructions checks discriminators, signers and data length of both Solana instructions.
func TestSolanaInstructions(t *testing.T) {
	owner, event := sol.NewWallet().PublicKey(), sol.NewWallet().PublicKey()
	ix, err := SolanaDepositForBurn(testnetAddresses, SolanaBurn{
		Owner: owner, EventRentPayer: owner, BurnTokenAccount: sol.NewWallet().PublicKey(), MessageSentEventData: event,
		Amount: 1_000_000, DestinationDomain: DomainHyperEVM, MaxFee: 0, Finality: FinalityStandard,
		HookData: ForwardHookData(common.HexToAddress("0x01"), HyperCoreDexPerp),
	})
	require.NoError(t, err)
	data, _ := ix.Data()
	require.Equal(t, anchorDiscriminator("deposit_for_burn_with_hook"), data[:8])
	require.Len(t, data, 8+8+4+32+32+8+4+4+56)
	require.Len(t, ix.Accounts(), 18)
	require.True(t, ix.Accounts()[11].IsSigner)
	require.Equal(t, testnetAddresses.SolanaTokenMessenger, ix.ProgramID())

	recv, err := SolanaReceiveMessage(testnetAddresses, SolanaReceive{
		Payer: owner, Caller: owner, Message: sampleMessage(1_000_000, 0), Attestation: []byte{1},
		RecipientTokenAccount: sol.NewWallet().PublicKey(), FeeRecipientTokenAccount: sol.NewWallet().PublicKey(),
	})
	require.NoError(t, err)
	require.Equal(t, testnetAddresses.SolanaMessageTransmitter, recv.ProgramID())
	require.Len(t, recv.Accounts(), 20)
}

// fakeAccounts serves account data by address, standing in for a Solana RPC.
type fakeAccounts map[string][]byte

// AccountData returns the stored bytes for an address, or nil when there are none.
func (f fakeAccounts) AccountData(_ context.Context, address string) ([]byte, error) {
	return f[address], nil
}

// TestSolanaBurnPlanFeeRecipientAndReclaim checks the fresh event signer, the fee recipient read and the reclaim layout.
func TestSolanaBurnPlanFeeRecipientAndReclaim(t *testing.T) {
	owner := sol.NewWallet().PublicKey()
	burn := SolanaBurn{
		Owner: owner, EventRentPayer: owner, BurnTokenAccount: sol.NewWallet().PublicKey(),
		Amount: 5_000_000, DestinationDomain: DomainBase, MaxFee: 0, Finality: FinalityStandard,
	}
	a, err := PrepareSolanaBurn(testnetAddresses, burn)
	require.NoError(t, err)
	b, err := PrepareSolanaBurn(testnetAddresses, burn)
	require.NoError(t, err)
	require.NotEqual(t, a.EventAccount.PublicKey(), b.EventAccount.PublicKey())
	event := a.Instruction.Accounts()[11]
	require.Equal(t, a.EventAccount.PublicKey(), event.PublicKey)
	require.True(t, event.IsSigner)
	require.True(t, event.IsWritable)
	data, _ := a.Instruction.Data()
	require.Equal(t, anchorDiscriminator("deposit_for_burn"), data[:8])

	feeOwner := sol.NewWallet().PublicKey()
	account := make([]byte, feeRecipientOffset+32+32+4)
	copy(account, anchorAccountDiscriminator("TokenMessenger"))
	copy(account[feeRecipientOffset:], feeOwner.Bytes())
	tm := mustPDA(testnetAddresses.SolanaTokenMessenger, []byte("token_messenger"))
	got, err := SolanaFeeRecipientTokenAccount(context.Background(), fakeAccounts{tm.String(): account}, testnetAddresses)
	require.NoError(t, err)
	want, _, _ := sol.FindAssociatedTokenAddress(feeOwner, testnetAddresses.SolanaUSDC)
	require.Equal(t, want, got)
	_, err = SolanaFeeRecipientTokenAccount(context.Background(), fakeAccounts{}, testnetAddresses)
	require.ErrorIs(t, err, ErrNoTokenMessenger)
	account[0] ^= 0xff
	_, err = SolanaFeeRecipientTokenAccount(context.Background(), fakeAccounts{tm.String(): account}, testnetAddresses)
	require.ErrorIs(t, err, ErrNoTokenMessenger)

	_, err = SolanaReceiveMessage(testnetAddresses, SolanaReceive{
		Payer: owner, Caller: owner, Message: sampleMessage(1_000_000, 0), Attestation: []byte{1},
		RecipientTokenAccount: sol.NewWallet().PublicKey(),
	})
	require.Error(t, err)

	reclaim, err := SolanaReclaimEventAccount(testnetAddresses, SolanaReclaim{
		Payee: owner, EventAccount: a.EventAccount.PublicKey(), Attestation: []byte{1, 2}, DestinationMessage: []byte{3},
	})
	require.NoError(t, err)
	rd, _ := reclaim.Data()
	require.Equal(t, anchorDiscriminator("reclaim_event_account"), rd[:8])
	require.Len(t, rd, 8+4+2+4+1)
	require.Len(t, reclaim.Accounts(), 3)
	require.True(t, reclaim.Accounts()[0].IsSigner)
	require.Equal(t, testnetAddresses.SolanaMessageTransmitter, reclaim.ProgramID())
	_, err = SolanaReclaimEventAccount(testnetAddresses, SolanaReclaim{Payee: owner, EventAccount: owner})
	require.Error(t, err)
}

// TestForwardingHooks checks the header-only forward hook and the createATA hook from Circle's guides.
func TestForwardingHooks(t *testing.T) {
	require.Equal(t, "0x636374702d666f72776172640000000000000000000000000000000000000000", hexutil.Encode(ForwardOnlyHookData()))
	owner := sol.NewWallet().PublicKey()
	h := SolanaCreateATAHookData(owner)
	require.Len(t, h, 57)
	require.Equal(t, "636374702d666f7277617264000000000000000000000000", hex.EncodeToString(h[:24]))
	require.Equal(t, byte(0x01), h[24])
	require.Equal(t, owner.Bytes(), h[25:])
}

// TestIrisAllowanceReattestAndForwardState checks the allowance in base units, re-attestation and the forward states.
func TestIrisAllowanceReattestAndForwardState(t *testing.T) {
	var reattested atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/fastBurn/USDC/allowance":
			_, _ = w.Write([]byte(`{"allowance":123999.999999,"lastUpdated":"2025-01-23T10:00:00Z"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/reattest/234":
			reattested.Add(1)
			_, _ = w.Write([]byte(`{"message":"Re-attestation successfully requested for nonce.","nonce":"234"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/reattest/999":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"message":"Not found."}`))
		case r.URL.Path == "/v2/messages/6":
			_, _ = w.Write([]byte(`{"messages":[{"message":"0x01","attestation":"0x02","status":"complete","eventNonce":"9682",
				"forwardState":"COMPLETE","forwardTxHash":"0xab","destinationMintTxHash":"0xcd"}]}`))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", nil)
	ctx := context.Background()

	a, err := c.FastBurnAllowance(ctx)
	require.NoError(t, err)
	require.Equal(t, "123999999999", a.Amount.String())
	require.Equal(t, 2025, a.LastUpdated.Year())

	require.NoError(t, c.Reattest(ctx, "234"))
	require.EqualValues(t, 1, reattested.Load())
	require.ErrorIs(t, c.Reattest(ctx, "999"), ErrNotFound)
	require.Error(t, c.Reattest(ctx, ""))

	msgs, status, err := c.Messages(ctx, DomainBase, "0xabc")
	require.NoError(t, err)
	require.Equal(t, StatusComplete, status)
	require.Equal(t, ForwardComplete, msgs[0].ForwardState)
	require.True(t, msgs[0].Forwarded())
	require.False(t, IrisMessage{ForwardState: ForwardPending}.Forwarded())

	for in, want := range map[string]string{"1": "1000000", "0.5": "500000", "12.000001": "12000001"} {
		got, err := usdcUnits(in)
		require.NoError(t, err)
		require.Equal(t, want, got.String())
	}
	for _, bad := range []string{"", "-1", "1.0000001", "1e5", "abc"} {
		_, err := usdcUnits(bad)
		require.Error(t, err, bad)
	}
}

// TestIrisFees checks the fee path, query and both spellings of the medium estimate.
func TestIrisFees(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v2/burn/USDC/fees/6/19", r.URL.Path)
		require.Equal(t, "true", r.URL.Query().Get("hyperCoreDeposit"))
		_, _ = w.Write([]byte(`[{"finalityThreshold":1000,"minimumFee":1,"forwardFee":{"low":1,"med":216109,"high":3}},
			{"finalityThreshold":2000,"minimumFee":0,"forwardFee":{"low":1,"medium":200000,"high":3}}]`))
	}))
	defer srv.Close()
	fees, err := NewClient(srv.URL, "", nil).Fees(context.Background(), FeeQuery{Source: DomainBase, Destination: DomainHyperEVM, Forward: true, HyperCoreDeposit: true})
	require.NoError(t, err)
	fast, ok := FeeFor(fees, FinalityFast)
	require.True(t, ok)
	require.Equal(t, "216109", fast.ForwardFee.MediumUnits().String())
	std, _ := FeeFor(fees, FinalityStandard)
	require.Equal(t, "200000", std.ForwardFee.MediumUnits().String())
}

// TestIrisWaitForAttestation walks not found, pending and complete.
func TestIrisWaitForAttestation(t *testing.T) {
	var calls atomic.Int32
	msg := hexutil.Encode(sampleMessage(1_000_000, 0))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v2/messages/6", r.URL.Path)
		require.Equal(t, "0xabc", r.URL.Query().Get("transactionHash"))
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusNotFound)
		case 2:
			_, _ = w.Write([]byte(`{"messages":[{"message":"0x","attestation":"PENDING","status":"pending_confirmations","delayReason":"insufficient_fee"}]}`))
		default:
			_, _ = w.Write([]byte(`{"messages":[{"message":"` + msg + `","attestation":"0x01","status":"complete"}]}`))
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	msgs, err := NewClient(srv.URL, "", nil).WaitForAttestation(ctx, DomainBase, "0xabc", 10*time.Millisecond)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	raw, att, err := msgs[0].Bytes()
	require.NoError(t, err)
	require.Equal(t, []byte{1}, att)
	require.Len(t, raw, headerLen+burnBodyMinLen)
}

// TestAddressesAndDomains checks the network lookup and chain to domain mapping.
func TestAddressesAndDomains(t *testing.T) {
	a, ok := AddressesFor(Mainnet)
	require.True(t, ok)
	require.Equal(t, "https://iris-api.circle.com", a.IrisBaseURL)
	_, ok = AddressesFor("devnet")
	require.False(t, ok)
	d, ok := DomainForChain("hypercore")
	require.True(t, ok)
	require.Equal(t, DomainHyperEVM, d)
}

// TestDecodeSolanaDepositForBurn reads back every field of a burn and a hook burn, and refuses other data or trailing bytes.
func TestDecodeSolanaDepositForBurn(t *testing.T) {
	addrs, _ := AddressesFor(Testnet)
	owner := sol.NewWallet().PublicKey()
	mint, err := TillMintFor(addrs, "hypercore", "0x3333333333333333333333333333333333333333")
	if err != nil {
		t.Fatal(err)
	}
	for _, hook := range [][]byte{nil, mint.HookData} {
		ix, err := SolanaDepositForBurn(addrs, SolanaBurn{
			Owner: owner, EventRentPayer: owner, BurnTokenAccount: owner, MessageSentEventData: owner, Amount: 7_000_000,
			DestinationDomain: DomainHyperEVM, MintRecipient: mint.MintRecipient, DestinationCaller: mint.DestinationCaller,
			MaxFee: 3, Finality: FinalityFast, HookData: hook,
		})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := ix.Data()
		got, err := DecodeSolanaDepositForBurn(data)
		if err != nil {
			t.Fatal(err)
		}
		if got.Amount != 7_000_000 || got.DestinationDomain != DomainHyperEVM || got.MintRecipient != mint.MintRecipient ||
			got.DestinationCaller != mint.DestinationCaller || got.MaxFee != 3 || got.Finality != FinalityFast || string(got.HookData) != string(hook) {
			t.Fatalf("decoded %+v", got)
		}
		if _, err := DecodeSolanaDepositForBurn(append(data, 0)); err != ErrNotSolanaBurn {
			t.Fatalf("trailing byte: %v", err)
		}
	}
	if SolanaInstructionName([]byte("12345678")) != "" {
		t.Fatal("unknown data named")
	}
}

// TestTillMintFor pins a burn to an EVM till itself, a Solana till's USDC account with the owner calling, and HyperCore through the forwarder.
func TestTillMintFor(t *testing.T) {
	addrs, _ := AddressesFor(Testnet)
	evmTill := "0x2222222222222222222222222222222222222222"
	m, err := TillMintFor(addrs, "evm", evmTill)
	if err != nil || m.MintRecipient != AddressToBytes32(common.HexToAddress(evmTill)) || m.DestinationCaller != m.MintRecipient || m.HookData != nil {
		t.Fatalf("evm: %+v %v", m, err)
	}
	owner := sol.NewWallet().PublicKey()
	ata, _, _ := sol.FindAssociatedTokenAddress(owner, addrs.SolanaUSDC)
	m, err = TillMintFor(addrs, "solana", owner.String())
	if err != nil || m.MintRecipient != SolanaAddressToBytes32(ata) || m.DestinationCaller != SolanaAddressToBytes32(owner) {
		t.Fatalf("solana: %+v %v", m, err)
	}
	m, err = TillMintFor(addrs, "hypercore", evmTill)
	if err != nil || m.MintRecipient != AddressToBytes32(addrs.CctpForwarder) || len(m.HookData) == 0 {
		t.Fatalf("hypercore: %+v %v", m, err)
	}
	if _, err := TillMintFor(addrs, "bitcoin", evmTill); err == nil {
		t.Fatal("unknown family accepted")
	}
}
