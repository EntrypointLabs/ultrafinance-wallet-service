// Package nonce gives each EVM sending address its transaction numbers, so
// two sends from the same address never collide.
//
// # How it works
//
// The next number for every (chain, address) lives in one wallet_nonce row.
// Take upserts that row, returns the number it held and stores the one after
// it. The upsert keeps the row locked until the caller's transaction ends, so
// a second sender for the same address waits, and if the first transaction
// rolls back the number is handed out again.
//
// When the chain's pending count is ahead of ours (a send made outside this
// service, or a fresh address), AtLeast moves the counter up to it. It never
// moves it down. Every resend is a new movement_leg attempt with its own
// number from Take, or the same number when replacing a stuck transaction.
package nonce
