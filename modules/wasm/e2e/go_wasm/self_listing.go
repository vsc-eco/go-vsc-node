//go:build selflisting

package main

import (
	"strconv"
	"strings"
)

// The host function of consensus 0.21.0, in a build of its own: a module that
// imports contracts.info does not instantiate below that line, so the default
// build, which every other test runs at older lines, must not import it.

//go:wasmimport sdk contracts.info
func contractInfo(contractId *string) *string

// info returns contracts.info of the contract named in the payload.
//
//go:wasmexport info
func Info(id *string) *string {
	return contractInfo(id)
}

// infoTimes asks contracts.info as often as the payload says: "<times>,<id>".
//
//go:wasmexport infoTimes
func InfoTimes(arg *string) *string {
	times, id, _ := strings.Cut(*arg, ",")
	n, _ := strconv.Atoi(times)
	var last *string
	for i := 0; i < n; i++ {
		last = contractInfo(&id)
	}
	return last
}
