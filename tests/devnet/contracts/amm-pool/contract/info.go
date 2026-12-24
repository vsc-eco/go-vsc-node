//go:build contractinfo

package main

import "amm-pool/sdk"

// Built only by `make build-info`: a module that imports contracts.info does not
// instantiate below consensus 0.21.0, so the plain amm-pool must not import it.

//go:wasmimport sdk contracts.info
func contractInfo(contractId *string) *string

// askInfo stores what the node says about the contract named in the input under
// "info", so a test can compare the answer on every node.
//
//go:wasmexport askInfo
func askInfo(id *string) *string {
	res := contractInfo(id)
	sdk.StateSetObject("info", *res)
	return res
}
