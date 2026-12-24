package mapper

import (
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"vsc-node/lib/dids"
	"vsc-node/modules/config"

	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

type mappingBotConfig struct {
	ContractId string
	// ConnectedGraphQLAddrs is the ordered list of VSC node GraphQL endpoints.
	// The first entry is tried first (typically a local/docker-internal node);
	// subsequent entries are fallbacks used when the primary is unreachable.
	ConnectedGraphQLAddrs []string
	HttpPort              uint16
	// SignApiKey authenticates requests to the /sign endpoint only.
	// /sign submits backup Bitcoin signatures, so this is the highest-privilege
	// token and should be kept separate from the operational token below.
	// If empty, /sign is disabled.
	SignApiKey string
	// OpsApiKey authenticates requests to the /retry endpoint and unlocks the
	// per-tx detail in /health. It does NOT grant /sign access, so this token
	// is safe to share with a frontend or monitoring system.
	// If empty, /retry is disabled and /health omits failed-tx details.
	OpsApiKey string
	// RcLimit is the resource-credit limit attached to every VSC L2 transaction
	// the bot submits. The VSC node rejects the transaction if the caller's RC
	// balance is below this value, so set it high enough for your contract calls.
	RcLimit uint64
	// BotEthPrivKey is a hex-encoded secp256k1 private key used to sign
	// VSC L2 transactions (did:pkh:eip155 caller). It is auto-generated on
	// first run; the derived DID must be funded with HBD to pay for RCs.
	BotEthPrivKey string
	// Peers are sibling bot instances watching the same contract, for instruction
	// sync (BOT-PEER-SYNC-1). A deposit address is derived from its instruction,
	// and an instruction cannot be recovered from the chain (the script commits
	// only to sha256 of it), so an instance that never saw the request can never
	// map its deposit. Each entry is pulled from on an interval and pushed to as
	// requests arrive.
	Peers []PeerBot
	// PeerApiKey is the bearer token THIS bot requires on its own
	// GET /instructions. That response lists every deposit instruction, i.e. the
	// VSC account behind every deposit address handed out, so it is never public.
	// If empty, GET /instructions returns 403.
	PeerApiKey string
	// PeerSyncIntervalSecs is how often to pull each peer's instructions.
	// 0 uses defaultPeerSyncInterval. Pushes do not wait for it.
	PeerSyncIntervalSecs uint64
	// StandbyDelayBlocks holds this instance that many chain blocks behind the
	// tip, so a healthy primary maps a deposit first and this instance finds it
	// already observed and submits nothing (BOT-STANDBY-1). 0 = not a standby.
	StandbyDelayBlocks uint64
}

// PeerBot is a sibling instance to sync deposit instructions with.
type PeerBot struct {
	// Url is the peer's base URL, e.g. https://btc.example.com (no trailing path).
	Url string
	// ApiKey is the peer's PeerApiKey, presented to its GET /instructions.
	// Without it only pushes work, and this instance cannot catch up on what it
	// missed while it was down - which is the whole point of a standby.
	ApiKey string
}

type mappingBotConfigStruct struct {
	*config.Config[mappingBotConfig]
}

type MappingBotConfig = *mappingBotConfigStruct

func NewMappingBotConfig(dataDir ...string) *mappingBotConfigStruct {
	var dataDirPtr *string
	if len(dataDir) > 0 {
		dataDirPtr = &dataDir[0]
	}
	return &mappingBotConfigStruct{config.New(mappingBotConfig{
		ContractId:            "ADD_MAPPING_CONTRACT_ID",
		ConnectedGraphQLAddrs: []string{"http://0.0.0.0:8080/api/v1/graphql"},
		HttpPort:              8000,
		RcLimit:               10000,
	}, dataDirPtr)}
}

func (c *mappingBotConfigStruct) ContractId() string {
	return c.Get().ContractId
}

func (c *mappingBotConfigStruct) HttpPort() uint16 {
	return c.Get().HttpPort
}

func (c *mappingBotConfigStruct) SignApiKey() string {
	return c.Get().SignApiKey
}

func (c *mappingBotConfigStruct) OpsApiKey() string {
	return c.Get().OpsApiKey
}

func (c *mappingBotConfigStruct) RcLimit() uint64 {
	if v := c.Get().RcLimit; v > 0 {
		return v
	}
	return 10000
}

// Peers returns the configured sibling instances, skipping entries with no URL.
func (c *mappingBotConfigStruct) Peers() []PeerBot {
	var out []PeerBot
	for _, p := range c.Get().Peers {
		if strings.TrimSpace(p.Url) == "" {
			continue
		}
		p.Url = strings.TrimRight(strings.TrimSpace(p.Url), "/")
		out = append(out, p)
	}
	return out
}

func (c *mappingBotConfigStruct) PeerApiKey() string {
	return c.Get().PeerApiKey
}

// PeerSyncInterval is how often each peer's instructions are pulled.
func (c *mappingBotConfigStruct) PeerSyncInterval() time.Duration {
	if v := c.Get().PeerSyncIntervalSecs; v > 0 {
		return time.Duration(v) * time.Second
	}
	return defaultPeerSyncInterval
}

// StandbyDelayBlocks is how many blocks behind the chain tip this instance stays.
func (c *mappingBotConfigStruct) StandbyDelayBlocks() uint64 {
	return c.Get().StandbyDelayBlocks
}

func (c *mappingBotConfigStruct) SetHttpPort(port uint16) {
	c.Update(func(cfg *mappingBotConfig) {
		cfg.HttpPort = port
	})
}

// BotEthKey returns the secp256k1 private key used for L2 transaction signing.
// If the config has no key, a fresh one is generated, persisted, and returned —
// so the caller still needs to fund the derived DID before L2 submissions work.
func (c *mappingBotConfigStruct) BotEthKey() (*ecdsa.PrivateKey, bool, error) {
	cfg := c.Get()
	if cfg.BotEthPrivKey != "" {
		priv, err := ethCrypto.HexToECDSA(cfg.BotEthPrivKey)
		if err != nil {
			return nil, false, fmt.Errorf("decode BotEthPrivKey: %w", err)
		}
		return priv, false, nil
	}
	priv, err := ethCrypto.GenerateKey()
	if err != nil {
		return nil, false, fmt.Errorf("generate bot eth key: %w", err)
	}
	encoded := hex.EncodeToString(ethCrypto.FromECDSA(priv))
	if err := c.Update(func(dc *mappingBotConfig) {
		dc.BotEthPrivKey = encoded
	}); err != nil {
		return nil, false, fmt.Errorf("persist bot eth key: %w", err)
	}
	return priv, true, nil
}

// BotEthDID returns the did:pkh:eip155 DID derived from the bot's eth key.
func (c *mappingBotConfigStruct) BotEthDID(priv *ecdsa.PrivateKey) dids.EthDID {
	addr := ethCrypto.PubkeyToAddress(priv.PublicKey).Hex()
	return dids.NewEthDID(addr)
}
