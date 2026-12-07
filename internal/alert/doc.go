// Package alert tells platform staff when the wallet service needs a person.
//
// # How it works
//
// Staff implements the alerter interfaces of the float, reconcile, fees and
// transit packages. Every alert is logged at error level first, so it reaches the
// log pipeline even when nothing else is set up. When a staff address is
// configured, the alert is also emailed through the kit's email package
// under an idempotency key built from the alert itself: a mismatch is keyed
// by its reconciliation result, and a till that stays short is keyed by
// till, asset, alert code and day, and a leg stuck waiting on Circle by leg,
// code and day, so staff get one email a day per problem
// rather than one per check. A failed email is logged and does not fail the
// worker that raised the alert.
package alert
