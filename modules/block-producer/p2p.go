package blockproducer

import (
	"context"
	"encoding/json"
	"fmt"
	"vsc-node/modules/common"

	libp2p "vsc-node/modules/p2p"
	"vsc-node/modules/p2p/admission"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

type p2pMessage struct {
	//Add more stuff later
	Type       string `json:"type"`
	SlotHeight uint64 `json:"block_height"`

	Data map[string]interface{} `json:"data"`
}

type sigMsg struct {
	Type string
	Msg  p2pMessage
}

type p2pSpec struct {
	conf common.IdentityConfig
	bp   *BlockProducer
}

// ValidateMessage is the block topic's flood guard (H21 BLOCK-TOPIC-FLOOD-1).
//
// Before it, every message was admitted and relayed, and the `producer` /
// `account` fields are unsigned, so any peer could send blocks "from" the
// scheduled producer for a future slot: each one held a pubsub dispatch slot
// for up to 10 s in HandleBlockMsg's wait, and at the topic's 256-slot cap
// pubsub drops everything, honest blocks and block_sigs included.
//
// Now: (1) a per-author rate cap (an honest producer sends one block per slot,
// an honest signer one block_sig per slot, ~one per 30 s; the caps are 15-30x
// that); (2) once this node has built the election member map, the
// authenticated author (StrictSign, msg.GetFrom()) must be the member whose
// account the message names: `producer` for a block, `account` for a
// block_sig. Until the map exists the old behaviour holds (fail open). It only
// drops messages; it decides nothing a block's CID depends on.
func (s p2pSpec) ValidateMessage(ctx context.Context, from peer.ID, msg *pubsub.Message, parsedMsg p2pMessage) bool {
	if s.bp == nil {
		return true
	}
	author := msg.GetFrom()
	var claimed string
	switch parsedMsg.Type {
	case "block":
		if !blockMsgLimiter.Allow(author, 1) {
			return false
		}
		claimed, _ = parsedMsg.Data["producer"].(string)
	case "block_sig":
		if !blockSigLimiter.Allow(author, 1) {
			return false
		}
		claimed, _ = parsedMsg.Data["account"].(string)
	default:
		return false
	}
	account, member, known := s.bp.memberPeers.Lookup(author)
	if !known {
		return true
	}
	return member && account == claimed
}

// Per-author caps for the block topic (see ValidateMessage). Package-level so
// every service instance in a process shares one budget per author.
var (
	blockMsgLimiter = admission.NewLimiter(0.5, 20).Named("block message")
	blockSigLimiter = admission.NewLimiter(1, 30).Named("block signature")
)

func (s p2pSpec) HandleMessage(
	ctx context.Context,
	from peer.ID,
	msg p2pMessage,
	send libp2p.SendFunc[p2pMessage],
) error {
	//Do something with the message
	if msg.Type == "block" {

		sig, err := s.bp.HandleBlockMsg(msg)

		if err != nil {
			return nil
		}

		send(p2pMessage{
			Type:       "block_sig",
			SlotHeight: msg.SlotHeight,

			Data: map[string]interface{}{
				"sig":     sig,
				"account": s.conf.Config.Get().HiveUsername,
			},
		})
	}

	if msg.Type == "block_sig" {
		s.bp.sigMu.RLock()
		ch := s.bp.sigChannels[msg.SlotHeight]
		s.bp.sigMu.RUnlock()
		if ch != nil {
			select {
			case ch <- sigMsg{
				Type: "sig",
				Msg:  msg,
			}:
			default:
			}
		}
	}
	return nil
}

func (p2pSpec) HandleRawMessage(ctx context.Context, rawMsg *pubsub.Message, send libp2p.SendFunc[p2pMessage]) error {
	// Not typically necessary to implement this method.
	return nil
}

// ParseMessage implements libp2p.PubSubServiceParams.
func (p2pSpec) ParseMessage(data []byte) (p2pMessage, error) {

	var res p2pMessage
	if err := json.Unmarshal(data, &res); err != nil {
		return res, fmt.Errorf("failed to unmarshal message: %w", err)
	}
	return res, nil
}
func (p2pSpec) SerializeMessage(msg p2pMessage) []byte {
	jsonBytes, _ := json.Marshal(msg)
	return jsonBytes
}

func (p2pSpec) Topic() string {
	return "/block-producer/v1"
}

var _ libp2p.PubSubServiceParams[p2pMessage] = p2pSpec{}

func (bp *BlockProducer) startP2P() error {
	var err error
	bp.service, err = libp2p.NewPubSubService(bp.p2p, p2pSpec{
		conf: bp.config,
		bp:   bp,
	})
	return err
}

func (bp *BlockProducer) stopP2P() error {
	if bp.service == nil {
		return nil
	}
	return bp.service.Close()
}
