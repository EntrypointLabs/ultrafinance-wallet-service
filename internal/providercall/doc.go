// Package providercall makes every call that creates or moves something at
// an outside provider safe to repeat after a crash.
//
// # How it works
//
// Before calling Privy, a venue, Safe, Squads, Circle or a fiat provider, the caller writes the intent with Begin,
// commits, and only then calls the provider, sending the same idempotency key
// the row holds. Begin either inserts the row or returns the one a crashed
// run left behind, so a retry always reuses the original key and the provider
// does the work once. A key reused for a different request is refused.
//
// After the call, MarkSucceeded stores the provider's id for the result,
// MarkFailed stores its refusal, and MarkUnknown records a timeout or broken
// connection. Open lists rows still pending or unknown for the reconciler,
// which asks the provider what happened and marks them.
//
// An intent with an app is a business's call and lives in 001's provider_call;
// one without is UltraFinance's own (the reserve, tills, gas wallets, refills,
// CCTP) and lives in the wallet service's platform_provider_call, with the same
// rules. Lock takes an advisory lock per intent so replicas making the same
// call queue instead of racing.
package providercall
