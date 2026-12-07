// Package fiat records money crossing between a bank and USDC through a fiat
// provider, in either direction. No provider is chosen yet, so every provider
// is reached through the Provider interface. A provider's CreatePayout
// returns a RejectedError (see Rejected) only when it refused a payout for
// good; anything else is an unknown outcome the payout worker retries.
//
// # How it works
//
// Every transfer is one fiat_transfer row, unique on the provider and its own
// reference, so the same transfer reported twice is stored once. Webhooks go
// through Webhook: the provider checks the signature and parses the event,
// then one transaction applies it, moving the status only forward. A repeated
// event finds the status already moved and does nothing.
//
//   - A completed deposit records the USDC amount and rate. The treasury is
//     credited by CreditDeposit, called by the chain reader when that USDC is
//     seen arriving in the reserve (fiat_deposit, deposit.credited).
//   - A deposit returned after it was credited posts fiat_return: from the
//     treasury as far as it goes, the rest as a receivable from the business.
//   - An outgoing transfer belongs to a payout; its outcome is passed to the
//     PayoutSettler, which completes or fails the payout.
package fiat
