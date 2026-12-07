// Package cctp moves USDC between chains with Circle's Cross-Chain Transfer
// Protocol, version 2, and holds no database state of its own.
//
// # How it works
//
// A transfer burns USDC on the source chain and mints it on the destination
// once Circle's attestation service (Iris) has signed the burn. This package
// gives the pieces each step needs:
//
//   - network.go: CCTP domain ids and the verified contract, program and
//     USDC addresses for mainnet and testnet.
//   - evm.go: calldata for approve, depositForBurn, depositForBurnWithHook and
//     receiveMessage, and an EVMBurner that sends approve then burn through
//     any EVMSender, so signing and nonces stay with the caller.
//   - solana.go: deposit_for_burn (with its one-off event account signer),
//     receive_message (with the fee recipient read from chain) and
//     reclaim_event_account instructions for the Solana programs.
//   - hypercore.go: the Forwarding Service hooks: the CctpForwarder hook that
//     lands a burn straight in a HyperCore account, the header-only forward
//     hook, and the createATA hook for HyperCore withdrawals to Solana. The
//     sendToEvmWithData withdrawal action itself lives in pkg/hyperliquid.
//   - iris.go: the Iris API client for transfer fees, the fast transfer
//     allowance, polling a burn's messages and forwarding state, and
//     re-attesting an expired fast burn.
//   - message.go: decoding of an attested message, so the fee Circle actually
//     charged (feeExecuted) can be booked as a circle_fee.
//
// Fast transfers (finality 1000) carry a fee in basis points read from Iris;
// standard transfers (finality 2000) are free today but may not stay so. The
// fee is taken out of the minted amount, capped by maxFee.
package cctp
