// Package referral works out what each referral link earns and pays it.
//
// # Where the rules come from
//
// The vendoring service keeps each business's referral rules (referral_settings, one immutable row per version),
// the codes customers share (referral_code) and who referred whom (referral). This package only reads them. The
// amounts a link earns and how long its fee share lasts come from the settings version in force when the link was
// made, with any rate set on the code it used taking the place of the setting; a code rate of 0 switches that
// reward off for the code. Whether the program is on, how long rewards are held, the caps and who pays all come
// from the version in force now.
//
// # What earns a reward
//
//   - signup: the link itself.
//   - deposit: the referee's first allocation of at least the minimum, made after the link.
//   - trade: the referee's first trading result, venue fee or business fee posted after the link.
//   - fee_share: every business fee posted for the referee inside the share window, at the share rate; this goes
//     to the referrer alone.
//
// Fixed bonuses go to the referrer, the referee or both, as the settings say. Only links in status active earn;
// a link in review earns nothing until the business makes it active, and then picks up what it missed. Voiding a
// link cancels every reward of it that is not yet paid or handed over.
//
// # Caps, hold and payment
//
// Each reward is recorded under a transaction advisory lock per business, so the referrer's lifetime cap and the
// business's calendar-month cap (UTC) are checked against everything already recorded. A cap that leaves less than
// the full amount records what is left, with the original in capped_from; one that leaves nothing records a
// cancelled reward of 0. A reward is held for hold_days, during which the business may cancel it.
//
// After the hold, in auto mode the reward is paid like an allocation: one transaction posts referral_reward (the
// business's fee revenue first, then its treasury, into the recipient's customer balance) and queues a fund_customer
// movement to their HyperCore account. If the business cannot cover it the reward becomes payable, waits with
// backoff, and the business (webhook referral.reward.unfunded) and staff are told once. If the transfer fails, the
// movement's own completer gives the money back to the treasury and the reward goes back to payable for another
// try. In business mode the reward is released to the business (webhook referral.reward.due), which pays its
// customer itself and may then mark it paid.
//
// # Safe to repeat
//
// Each event can be rewarded once: referral_reward is unique on link, recipient, trigger and source. Payment is
// keyed by the reward and its attempt number, so replicas racing on one reward create one movement and one post.
// Every status change checks the status it read. Rows are never deleted.
package referral
