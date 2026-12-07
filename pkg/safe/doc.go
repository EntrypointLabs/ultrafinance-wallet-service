// Package safe builds everything the wallet service needs to run the Base
// reserve as a Safe{Wallet} 2-of-3 multisig, without holding any signer key.
//
// # How it works
//
// Deployment holds the verified contract addresses per chain: Safe v1.4.1
// (SafeL2 singleton, SafeProxyFactory, CompatibilityFallbackHandler,
// MultiSendCallOnly) and the Allowance Module v0.1.1, the same addresses on
// Base and Base Sepolia.
//
// Deploying: SetupData encodes the Safe's setup call with the owners sorted,
// SaltNonce turns platform_wallet.deploy_salt into the CREATE2 salt nonce, and
// PredictAddress computes the address createProxyWithNonce will produce. The
// same owners, threshold and salt always give the same address, so a retried
// deployment finds the Safe it already made instead of making a second one.
//
// Staff transactions: Transaction is a SafeTx. Hash gives the EIP-712 digest
// the signers sign on their own devices, VerifySignature checks each returned
// signature, PackSignatures orders them by signer as the Safe requires, and
// ExecTransactionData encodes the final execTransaction call anyone can send.
//
// Spending limit: SetupAllowanceTx batches enabling the Allowance Module,
// adding the till as delegate and setting its allowance into one SafeTx for
// staff to sign once. The till then pulls with ExecuteAllowanceTransferData,
// sending the transaction itself with an empty signature (the module accepts
// msg.sender as the delegate). The module does not restrict the recipient: the
// till's Privy policy must only allow executeAllowanceTransfer with to set to
// the till itself.
//
// Reader reads a deployed Safe (nonce, owners, threshold, modules) and the
// till's current allowance through any Caller, such as evm.Client.
package safe
