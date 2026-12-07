// The slices of the Safe, SafeProxyFactory, MultiSend and Allowance Module ABIs this package calls,
// parsed once at start-up. Signatures were copied from the v1.4.1 and v0.1.1 deployment artifacts.

package safe

import (
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
)

// safeABI is the part of the Safe singleton ABI used here.
var safeABI = mustABI(`[
{"type":"function","name":"setup","inputs":[{"name":"_owners","type":"address[]"},{"name":"_threshold","type":"uint256"},{"name":"to","type":"address"},{"name":"data","type":"bytes"},{"name":"fallbackHandler","type":"address"},{"name":"paymentToken","type":"address"},{"name":"payment","type":"uint256"},{"name":"paymentReceiver","type":"address"}],"outputs":[]},
{"type":"function","name":"execTransaction","inputs":[{"name":"to","type":"address"},{"name":"value","type":"uint256"},{"name":"data","type":"bytes"},{"name":"operation","type":"uint8"},{"name":"safeTxGas","type":"uint256"},{"name":"baseGas","type":"uint256"},{"name":"gasPrice","type":"uint256"},{"name":"gasToken","type":"address"},{"name":"refundReceiver","type":"address"},{"name":"signatures","type":"bytes"}],"outputs":[{"name":"success","type":"bool"}]},
{"type":"function","name":"enableModule","inputs":[{"name":"module","type":"address"}],"outputs":[]},
{"type":"function","name":"nonce","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"getThreshold","inputs":[],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"getOwners","inputs":[],"outputs":[{"name":"","type":"address[]"}]},
{"type":"function","name":"isModuleEnabled","inputs":[{"name":"module","type":"address"}],"outputs":[{"name":"","type":"bool"}]}
]`)

// factoryABI is the part of the SafeProxyFactory ABI used here.
var factoryABI = mustABI(`[
{"type":"function","name":"createProxyWithNonce","inputs":[{"name":"_singleton","type":"address"},{"name":"initializer","type":"bytes"},{"name":"saltNonce","type":"uint256"}],"outputs":[{"name":"proxy","type":"address"}]}
]`)

// multiSendABI is the MultiSendCallOnly ABI.
var multiSendABI = mustABI(`[
{"type":"function","name":"multiSend","inputs":[{"name":"transactions","type":"bytes"}],"outputs":[]}
]`)

// allowanceABI is the part of the Allowance Module ABI used here.
var allowanceABI = mustABI(`[
{"type":"function","name":"addDelegate","inputs":[{"name":"delegate","type":"address"}],"outputs":[]},
{"type":"function","name":"setAllowance","inputs":[{"name":"delegate","type":"address"},{"name":"token","type":"address"},{"name":"allowanceAmount","type":"uint96"},{"name":"resetTimeMin","type":"uint16"},{"name":"resetBaseMin","type":"uint32"}],"outputs":[]},
{"type":"function","name":"deleteAllowance","inputs":[{"name":"delegate","type":"address"},{"name":"token","type":"address"}],"outputs":[]},
{"type":"function","name":"executeAllowanceTransfer","inputs":[{"name":"safe","type":"address"},{"name":"token","type":"address"},{"name":"to","type":"address"},{"name":"amount","type":"uint96"},{"name":"paymentToken","type":"address"},{"name":"payment","type":"uint96"},{"name":"delegate","type":"address"},{"name":"signature","type":"bytes"}],"outputs":[]},
{"type":"function","name":"getTokenAllowance","inputs":[{"name":"safe","type":"address"},{"name":"delegate","type":"address"},{"name":"token","type":"address"}],"outputs":[{"name":"","type":"uint256[5]"}]}
]`)

// mustABI parses an ABI literal, panicking at start-up if it is malformed.
func mustABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic(err)
	}
	return a
}
