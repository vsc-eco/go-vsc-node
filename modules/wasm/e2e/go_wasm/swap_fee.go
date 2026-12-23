//go:build swapfee

package main

//go:wasmimport sdk system.pendulum_apply_swap_fees
func pendulumApplySwapFees(payload *string) *string

// swapFee asks for the swap fee the way a pool does. In a build of its own so
// the default test contract stays as it was.
//
//go:wasmexport swapFee
func SwapFee(payload *string) *string {
	return pendulumApplySwapFees(payload)
}
