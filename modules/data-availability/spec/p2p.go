package data_availability_spec

import (
	"context"
	"fmt"
	"vsc-node/lib/datalayer"
	"vsc-node/modules/common"
	libp2p "vsc-node/modules/p2p"
	"vsc-node/modules/p2p/admission"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

type p2pSpec struct {
	conf common.IdentityConfig
	dl   *datalayer.DataLayer
}

type P2pSpec = *p2pSpec

func New(conf common.IdentityConfig, dl *datalayer.DataLayer) P2pSpec {
	return &p2pSpec{
		conf,
		dl,
	}
}

func (s p2pSpec) Conf() common.IdentityConfig {
	return s.conf
}

func (s p2pSpec) Datalayer() *datalayer.DataLayer {
	return s.dl
}

type p2pMessageType byte

const (
	P2pMessageData p2pMessageType = iota
	P2pMessageSignature
)

func (mt p2pMessageType) String() string {
	switch mt {
	case P2pMessageData:
		return "Data"
	case P2pMessageSignature:
		return "Signature"
	default:
		panic("unknown message type")
	}
}

// A signature message is a vote (dids.VerifyVote): the 96 byte BLS signature,
// from 0.22.0 followed by the signer's 65 byte secp256k1 one.
const (
	signatureLength     = 96
	voteSignatureLength = 96 + 65
)

type P2pMessage struct {
	data []byte
}

func NewP2pMessage(Type p2pMessageType, data []byte) P2pMessage {
	return P2pMessage{
		data: append([]byte{byte(Type)}, data...),
	}
}

func (p P2pMessage) Data() []byte {
	return p.data[1:]
}

func (p P2pMessage) Type() p2pMessageType {
	return p2pMessageType(p.data[0])
}

func (p P2pMessage) Valid() bool {
	if len(p.data) == 0 {
		return false
	}
	switch p.Type() {
	case P2pMessageData:
		return len(p.Data()) > 0
	case P2pMessageSignature:
		return len(p.Data()) == signatureLength || len(p.Data()) == voteSignatureLength
	default:
		return false
	}
}

var _ libp2p.PubSubServiceParams[P2pMessage] = p2pSpec{}

// ValidateMessage implements libp2p.PubSubServiceParams.
// ValidateMessage is the DA topic's flood guard (H23 DA-PIN-FLOOD-1). Every
// data message a DA server accepts is pinned to disk and BLS-signed
// (server/p2p.go), and before this any peer could send ~1 MiB messages without
// limit and fill every DA node's disk. The topic must stay open to non-witness
// authors (cmd/contract-deployer posts contract code through it), so instead
// of a membership gate it caps BYTES: per authenticated author
// (msg.GetFrom(), StrictSign) and in total per node. A deploy is one message
// of at most the gossipsub size limit; the per-author budget allows several
// back to back, and the node-wide budget bounds what a flood under many
// fresh author keys can pin (about 340 MiB a day at the sustained rate; a
// flood now costs a node its DA availability for honest deployers while it
// lasts, instead of its disk). Signature messages are small and capped by
// count. It only drops messages and decides nothing consensus depends on.
func (p2pSpec) ValidateMessage(ctx context.Context, from peer.ID, msg *pubsub.Message, parsedMsg P2pMessage) bool {
	author := msg.GetFrom()
	switch parsedMsg.Type() {
	case P2pMessageData:
		n := float64(len(parsedMsg.Data()))
		if !daAuthorBytes.Allow(author, n) {
			return false
		}
		return daNodeBytes.Allow("", n)
	case P2pMessageSignature:
		return daSigCount.Allow(author, 1)
	}
	return false
}

var (
	// Per author: 4 MiB burst, 64 KiB/s sustained.
	daAuthorBytes = admission.NewLimiter(64*1024, 4*1024*1024).Named("DA bytes per author")
	// Per node, all authors together: 16 MiB burst, 4 KiB/s sustained (about
	// 340 MiB a day under a sustained flood; a 1 MiB deploy refills in ~4 min).
	daNodeBytes = admission.NewLimiter(4*1024, 16*1024*1024).Named("DA bytes per node")
	// Signature replies per author.
	daSigCount = admission.NewLimiter(2, 60).Named("DA signatures")
)

// HandleMessage implements libp2p.PubSubServiceParams.
func (s p2pSpec) HandleMessage(ctx context.Context, from peer.ID, msg P2pMessage, send libp2p.SendFunc[P2pMessage]) error {
	return nil
}

// HandleMessage implements libp2p.PubSubServiceParams.
func (p2pSpec) HandleRawMessage(ctx context.Context, rawMsg *pubsub.Message, send libp2p.SendFunc[P2pMessage]) error {
	// Not typically necessary to implement this method.
	return nil
}

// var count = atomic.Int32{}

// ParseMessage implements libp2p.PubSubServiceParams.
func (p2pSpec) ParseMessage(data []byte) (P2pMessage, error) {
	// fmt.Println("common message count:", count.Add(1))
	res := P2pMessage{data}
	if !res.Valid() {
		return res, fmt.Errorf("invalid message")
	}
	return res, nil
}

// SerializeMessage implements libp2p.PubSubServiceParams.
func (p2pSpec) SerializeMessage(msg P2pMessage) []byte {
	return msg.data
}

// Topic implements libp2p.PubSubServiceParams.
func (p2pSpec) Topic() string {
	return "/data-availability/v1"
}
