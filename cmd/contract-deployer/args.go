package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

// stringList collects a flag that may be repeated, and also accepts several
// comma-separated values per occurrence. Used for -signature, because an
// N-of-M authority needs more than one.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

type args struct {
	network       string
	wasmPath      string
	name          string
	description   string
	owner         string
	isInit        bool
	gqlUrl        string
	dataDir       string
	sysconfigPath string

	// update contract args
	contractId string

	// cancel a pending (timelocked) contract update
	cancelUpdate bool
	cancelTxId   string

	// offline-signing args (Ledger / hardware-wallet flow)
	noBroadcast     bool
	out             string
	expiration      int
	broadcastSigned string
	signatures      stringList
	signBundle      string

	// one-shot Ledger signing: prepare -> sign via external command -> broadcast
	ledgerSignCmd string
	ledgerPath    string
}

func ParseArgs() (args, error) {
	flag.Usage = func() {
		fmt.Printf("Deploy or update a WASM contract on Magi.\n\n")
		fmt.Printf("Usage: %s [options]\n", os.Args[0])
		flag.PrintDefaults()
	}
	network := flag.String("network", "mainnet", "Network to deploy contract to")
	wasmPath := flag.String("wasmPath", "", "Path to compiled WASM bytecode")
	name := flag.String("name", "", "Name of the contract")
	desc := flag.String("description", "", "Description of the contract")
	owner := flag.String("owner", "", "Owner of the contract (defaults to contract deployer)")
	isInit := flag.Bool("init", false, "Generate credentials config files")
	gqlUrl := flag.String(
		"gqlUrl",
		"https://api.vsc.eco/api/v1/graphql",
		"GraphQL API URL for fetching latest election",
	)
	dataDir := flag.String("data-dir", "data", "Data directory for config")
	contractId := flag.String(
		"contractId",
		"",
		"Existing contract ID to update contract. Omit to deploy a new contract.",
	)
	sysconfigPath := flag.String("sysconfig", "", "Path to JSON file with system config overrides")
	cancelUpdate := flag.Bool(
		"cancel-update",
		false,
		"Cancel a pending (timelocked) contract update for -contractId instead of deploying/updating. Owner-only.",
	)
	cancelTxId := flag.String(
		"cancel-tx",
		"",
		"With -cancel-update: tx id of the specific queued update to cancel. Omit to cancel all pending updates for the contract.",
	)
	noBroadcast := flag.Bool(
		"no-broadcast",
		false,
		"Build and print the unsigned transaction + signing digest instead of broadcasting. Use to sign externally (e.g. a Ledger), then submit with -broadcast-signed.",
	)
	out := flag.String("out", "", "When used with -no-broadcast, also write the signing bundle JSON to this file path.")
	expiration := flag.Int(
		"expiration",
		1800,
		"Seconds until the prepared transaction expires (max 3600). Larger values give more time to confirm on a hardware wallet. Only used with -no-broadcast.",
	)
	broadcastSigned := flag.String(
		"broadcast-signed",
		"",
		"Path to a signing bundle previously produced by -no-broadcast. Broadcasts it using the signatures from -signature plus any already stored in the bundle. Requires no private key and no WASM proof.",
	)
	var signatures stringList
	flag.Var(
		&signatures,
		"signature",
		"Hex-encoded signature to attach when broadcasting with -broadcast-signed. Repeat the flag, or comma-separate, to satisfy an N-of-M authority; signatures already present in the bundle count too.",
	)
	signBundle := flag.String(
		"sign-bundle",
		"",
		"Path to a signing bundle produced by -no-broadcast. Adds one signature to it and broadcasts nothing: use for each member of an N-of-M authority. Signs with the local active key, or with -ledger-sign-cmd via that signer. Prints the signature hex; with -out, writes a copy of the bundle with the signature appended, so one bundle can travel from signer to signer.",
	)
	ledgerSignCmd := flag.String(
		"ledger-sign-cmd",
		"",
		"External command that signs the active authority (e.g. the bundled ledger-signer after 'pnpm install': \"node cmd/contract-deployer/ledger-signer/dist/sign.js\"). Run via 'sh -c'; receives the signing request JSON on stdin and must print the signature hex on stdout. When set, the tool prepares, signs, and broadcasts in one run.",
	)
	ledgerPath := flag.String(
		"ledger-path",
		"m/48'/13'/1'/0'/0'",
		"BIP32 (SLIP-0048) derivation path passed to the external signer. Only used with -ledger-sign-cmd.",
	)
	flag.Parse()

	parsed := args{
		network:         *network,
		wasmPath:        *wasmPath,
		name:            *name,
		description:     *desc,
		owner:           *owner,
		isInit:          *isInit,
		gqlUrl:          *gqlUrl,
		dataDir:         *dataDir,
		sysconfigPath:   *sysconfigPath,
		contractId:      *contractId,
		cancelUpdate:    *cancelUpdate,
		cancelTxId:      *cancelTxId,
		noBroadcast:     *noBroadcast,
		out:             *out,
		expiration:      *expiration,
		broadcastSigned: *broadcastSigned,
		signatures:      signatures,
		signBundle:      *signBundle,
		ledgerSignCmd:   *ledgerSignCmd,
		ledgerPath:      *ledgerPath,
	}

	if parsed.expiration <= 0 || parsed.expiration > 3600 {
		return parsed, fmt.Errorf(
			"-expiration must be between 1 and 3600 seconds (Hive's maximum), got %d",
			parsed.expiration,
		)
	}
	if parsed.broadcastSigned != "" {
		if parsed.noBroadcast {
			return parsed, fmt.Errorf("-broadcast-signed cannot be combined with -no-broadcast")
		}
		if parsed.ledgerSignCmd != "" {
			return parsed, fmt.Errorf("-broadcast-signed cannot be combined with -ledger-sign-cmd")
		}
		if parsed.signBundle != "" {
			return parsed, fmt.Errorf("-broadcast-signed cannot be combined with -sign-bundle")
		}
		if parsed.wasmPath != "" {
			return parsed, fmt.Errorf(
				"-broadcast-signed re-sends the operations already in the bundle; -wasmPath would be ignored",
			)
		}
		// Signatures may come from -signature, from the bundle's own
		// "signatures" array, or both; the count is checked once the bundle is
		// read, in broadcastSignedBundle.
	}
	if parsed.signBundle != "" {
		if parsed.noBroadcast {
			return parsed, fmt.Errorf("-sign-bundle cannot be combined with -no-broadcast")
		}
		if len(parsed.signatures) > 0 {
			return parsed, fmt.Errorf(
				"-sign-bundle produces a signature; pass other members' signatures to -broadcast-signed instead",
			)
		}
	}
	if parsed.ledgerSignCmd != "" && parsed.noBroadcast {
		return parsed, fmt.Errorf("-ledger-sign-cmd cannot be combined with -no-broadcast")
	}

	return parsed, nil
}
