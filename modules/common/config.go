package common

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"vsc-node/lib/dids"
	"vsc-node/modules/common/delegationmode"
	"vsc-node/modules/config"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/crypto"
	blsu "github.com/protolambda/bls12-381-util"
	"github.com/vsc-eco/hivego"
)

type identityConfig struct {
	BlsPrivKeySeed string
	HiveActiveKey  string
	HiveUsername   string
	Libp2pPrivKey  string
	// DelegationMode is the operator's consensus-delegation policy for their
	// node, published in the node announcement and stored on the witness record
	// (consensus 0.5.0+). One of delegationmode.{Deactivated,Share,Custom}; an
	// empty / unrecognized value is treated as Deactivated (delegation is strict
	// opt-in). See modules/common/delegationmode.
	DelegationMode string
}

// DelegationMode returns the operator's configured consensus-delegation mode,
// normalized to a known value (defaults to delegationmode.Deactivated). Read at
// announcement time to publish the operator's policy on-chain.
func (ac *identityConfigStruct) DelegationMode() string {
	return delegationmode.Normalize(ac.Get().DelegationMode)
}

// SetDelegationMode persists the operator's consensus-delegation policy. The
// value is normalized to a known mode (delegationmode.{Deactivated,Share,Custom});
// an empty / unrecognized input is stored as Deactivated so a typo fails safe to
// the opt-in default rather than silently enabling delegation.
func (ac *identityConfigStruct) SetDelegationMode(mode string) error {
	return ac.Update(func(dc *identityConfig) {
		dc.DelegationMode = delegationmode.Normalize(mode)
	})
}

func (ac *identityConfigStruct) SetUsername(username string) error {
	if username == "" {
		return fmt.Errorf("empty username")
	}
	return ac.Update(func(dc *identityConfig) {
		dc.HiveUsername = username
	})
}

func (ac *identityConfigStruct) SetActiveKey(wif string) error {
	if wif == "" {
		return fmt.Errorf("empty wif")
	}
	return ac.Update(func(dc *identityConfig) {
		dc.HiveActiveKey = wif
	})
}

// SetBlsPrivKeySeed overrides the BLS private-key seed (32-byte hex string).
// This exists ONLY for the devnet integration harness: cmd/devnet-setup uses it,
// gated behind DEVNET_DETERMINISTIC_BLS=1, to derive a DETERMINISTIC per-witness
// seed so a test can re-derive the matching gateway multisig keypair WITHOUT ever
// reading identityConfig.json. Production code paths never call this (random seed
// from NewIdentityConfig stands). Mirrors SetActiveKey/SetUsername: same Update
// pattern, same 0600 file write.
func (ac *identityConfigStruct) SetBlsPrivKeySeed(seedHex string) error {
	if len(seedHex) != 64 {
		return fmt.Errorf("bls priv seed hex must be 64 chars (32 bytes), got %d", len(seedHex))
	}
	if _, err := hex.DecodeString(seedHex); err != nil {
		return fmt.Errorf("bls priv seed hex invalid: %w", err)
	}
	return ac.Update(func(dc *identityConfig) {
		dc.BlsPrivKeySeed = seedHex
	})
}

// HasPrivateKey returns true when the Hive active key has been configured
// (not empty and not the default sentinel placeholder).
func (ac *identityConfigStruct) HasPrivateKey() bool {
	key := ac.Get().HiveActiveKey
	return key != "" && key != "ADD_YOUR_PRIVATE_WIF"
}

func (ac *identityConfigStruct) HiveActiveKeyPair() (*hivego.KeyPair, error) {
	wif := ac.Get().HiveActiveKey
	return hivego.KeyPairFromWif(wif)
}

func (ac *identityConfigStruct) Libp2pPrivateKey() (crypto.PrivKey, error) {
	wif := ac.Get().Libp2pPrivKey
	b, err := hex.DecodeString(wif)
	if err != nil {
		return nil, err
	}
	return crypto.UnmarshalEd25519PrivateKey(b)
}

func (ac *identityConfigStruct) blsPrivateKey() (*dids.BlsPrivKey, error) {
	blsPrivKey := &dids.BlsPrivKey{}
	var arr [32]byte
	blsPrivSeedHex := ac.Get().BlsPrivKeySeed
	blsPrivSeed, err := hex.DecodeString(blsPrivSeedHex)
	if err != nil {
		return nil, fmt.Errorf("failed to decode bls priv seed: %w", err)
	}
	if len(blsPrivSeed) != 32 {
		return nil, fmt.Errorf("bls priv seed must be 32 bytes")
	}

	copy(arr[:], blsPrivSeed)
	if err = blsPrivKey.Deserialize(&arr); err != nil {
		return nil, fmt.Errorf("failed to deserialize bls priv key: %w", err)
	}

	return blsPrivKey, nil
}

func (ac *identityConfigStruct) BlsProvider() (dids.BlsProvider, error) {
	blsPrivKey, err := ac.blsPrivateKey()
	if err != nil {
		return nil, err
	}

	provider, err := dids.NewBlsProvider(blsPrivKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create bls provider: %w", err)
	}

	return provider, nil
}

func (ac *identityConfigStruct) BlsDID() (dids.BlsDID, error) {
	blsPrivKey, err := ac.blsPrivateKey()
	if err != nil {
		return "", err
	}

	pubKey, err := blsu.SkToPk(blsPrivKey)
	if err != nil {
		return "", fmt.Errorf("failed to get bls pub key: %w", err)
	}

	// gens the BlsDID from the pub key
	blsDid, err := dids.NewBlsDID(pubKey)
	if err != nil {
		return "", fmt.Errorf("failed to create bls did: %w", err)
	}

	return blsDid, nil
}

type identityConfigStruct struct {
	*config.Config[identityConfig]
}

type IdentityConfig = *identityConfigStruct

func NewIdentityConfig(dataDir ...string) IdentityConfig {
	// gen a random seed for the BLS key
	var seed [32]byte
	_, err := rand.Read(seed[:])
	if err != nil {
		panic(fmt.Errorf("failed to generate random seed: %w", err))
	}

	var dataDirPtr *string
	if len(dataDir) > 0 {
		dataDirPtr = &dataDir[0]
	}

	// crypto.UnmarshalEd25519PrivateKey()
	privKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		panic(err)
	}

	privKeyBytes, err := privKey.Raw()
	if err != nil {
		panic(err)
	}

	// defaults now for our config if not already provided

	return &identityConfigStruct{config.New(
		identityConfig{
			BlsPrivKeySeed: hex.EncodeToString(seed[:]),
			HiveActiveKey:  "ADD_YOUR_PRIVATE_WIF",
			HiveUsername:   "ADD_YOUR_USERNAME",
			Libp2pPrivKey:  hex.EncodeToString(privKeyBytes),
			DelegationMode: delegationmode.Deactivated,
		},
		dataDirPtr,
	)}
}

// GatewayKeyFromBlsSeed derives the gateway key of the nodes up to 0.22:
// sha256(seed || "gateway_key").
func GatewayKeyFromBlsSeed(blsSeed string) (*hivego.KeyPair, error) {
	seed, err := hex.DecodeString(blsSeed)
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256(append(seed, "gateway_key"...))
	return hivego.KeyPairFromBytes(key[:]), nil
}

// GatewayKeys returns the node's gateway keys: today's, and the one that follows
// it. The new one is made from the BLS seed and the node's libp2p key.
func (ac *identityConfigStruct) GatewayKeys() (old, next *hivego.KeyPair, err error) {
	if old, err = GatewayKeyFromBlsSeed(ac.Get().BlsPrivKeySeed); err != nil {
		return nil, nil, err
	}
	seed, _ := hex.DecodeString(ac.Get().BlsPrivKeySeed)
	peerKey, err := ac.Libp2pPrivateKey()
	if err != nil {
		return nil, nil, fmt.Errorf("gateway key: libp2p key: %w", err)
	}
	raw, err := peerKey.Raw()
	if err != nil {
		return nil, nil, fmt.Errorf("gateway key: libp2p key: %w", err)
	}
	key, err := hkdf.Key(sha256.New, append(seed, raw...), nil, "magi gateway key v2", 32)
	if err != nil {
		return nil, nil, err
	}
	return old, hivego.KeyPairFromBytes(key), nil
}

// SignVote signs msg as a member of a committee (dids.VerifyVote): with the BLS
// key and, when the committee lists one of this node's gateway keys, with that.
func (ac *identityConfigStruct) SignVote(msg cid.Cid, committee dids.VoteKeys) ([]byte, error) {
	provider, err := ac.BlsProvider()
	if err != nil {
		return nil, err
	}
	sig, err := provider.SignRaw(msg)
	if err != nil || len(committee) == 0 {
		return sig[:], err
	}
	old, next, err := ac.GatewayKeys()
	if err != nil {
		return nil, err
	}
	for _, kp := range []*hivego.KeyPair{next, old} {
		if slices.Contains(committee, *kp.GetPublicKeyString()) {
			secp, err := dids.SignVoteSecp(kp, msg)
			return append(sig[:], secp...), err
		}
	}
	return sig[:], nil
}
