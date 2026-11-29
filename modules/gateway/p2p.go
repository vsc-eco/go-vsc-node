package gateway

import (
	"context"
	"encoding/json"
	"vsc-node/modules/common"
	libp2p "vsc-node/modules/p2p"
	"vsc-node/modules/p2p/admission"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

type p2pMessage struct {
	Type    string `json:"type"`
	Version string `json:"v"`
	Op      string `json:"op"`
	Data    string `json:"data"`
}

type signRequest struct {
	TxId        string `json:"tx_id"`
	BlockHeight uint64 `json:"block_height"`
}

type signResponse struct {
	TxId string `json:"tx_id"`
	Sig  string `json:"sig"`
}

type p2pSpec struct {
	conf common.IdentityConfig

	ms *MultiSig
}

// ValidateMessage rejects sign_request messages from peers not in the current
// election. Prevents unauthenticated peers from triggering expensive signing
// work on every witness (finding S7).
//
// NEW-GW-5 (SIGN-RESPONSE-FLOOD-FREEZE): sign_response used to be admitted from
// ANY peer at any rate. A devnet rogue witness sending ~7,500 junk responses/s
// kept every node's handler busy and froze Hive payouts for as long as it
// flooded (baseline paid in 1m25s; flooded: not paid in 6 min). Now a
// sign_response must be authored (StrictSign: msg.GetFrom() cannot be spoofed;
// relays forward the author unchanged) by a registered witness, and each
// author is rate capped. An honest member answers one sign_request per batch
// (at most a few a minute); the cap is far above that. Before this node has
// built its election map (nil) a sign_response is still admitted, as before,
// so a node that just started never drops honest signatures; HandleMessage
// then takes at most ONE response per author per txId (signer dedup), so even
// an admitted flooder costs the collector one verification per batch.
func (s p2pSpec) ValidateMessage(ctx context.Context, from peer.ID, msg *pubsub.Message, parsedMsg p2pMessage) bool {
	switch parsedMsg.Type {
	case "sign_request":
		if !signRequestLimiter.Allow(msg.GetFrom(), 1) {
			return false
		}
		allowed := s.ms.electionPeerIDs.Load()
		if allowed == nil {
			return false
		}
		return (*allowed)[from.String()]
	case "sign_response":
		author := msg.GetFrom()
		if !signResponseLimiter.Allow(author, 1) {
			return false
		}
		// Any REGISTERED witness, not only the current election: the signers
		// that count are the holders of the gateway's current keys, which stay
		// the old committee's until a key rotation lands, and that rotation
		// itself needs their signatures. Restricting to the current election
		// could wedge the gateway after a committee change.
		allowed := s.ms.witnessPeerIDs.Load()
		if allowed == nil {
			return true
		}
		return (*allowed)[author.String()]
	}
	return false
}

// Per-author caps for the gateway topic (ValidateMessage). An honest leader
// sends a sign_request per batch (actions, rotation, fr_sync: a few a minute)
// and an honest member one sign_response per request.
var (
	signRequestLimiter  = admission.NewLimiter(1, 30).Named("gateway sign_request")
	signResponseLimiter = admission.NewLimiter(1, 30).Named("gateway sign_response")
)

func (s p2pSpec) HandleMessage(ctx context.Context, from peer.ID, msg p2pMessage, send libp2p.SendFunc[p2pMessage]) error {
	if msg.Type == "sign_request" {
		if s.ms.bh == 0 {
			return nil
		}
		if msg.Op == "key_rotation" {
			var signReq signRequest
			err := json.Unmarshal([]byte(msg.Data), &signReq)
			if err != nil {
				return nil
			}

			err = s.ms.waitCheckBh(ROTATION_INTERVAL, signReq.BlockHeight)

			if err != nil {
				return nil
			}

			signPkg, err := s.ms.keyRotation(signReq.BlockHeight)

			if err != nil {
				return nil
			}

			if signPkg.TxId == signReq.TxId {
				kp := s.ms.getSigningKp()
				if kp == nil {
					return nil
				}
				sig, err := signPkg.Tx.Sign(*kp, s.ms.hiveClient.ChainID)
				if err != nil {
					return nil
				}

				resp := signResponse{
					TxId: signPkg.TxId,
					Sig:  sig,
				}

				data, _ := json.Marshal(resp)

				send(p2pMessage{
					Type:    "sign_response",
					Version: "1",
					Op:      "key_rotation",
					Data:    string(data),
				})
			}
		} else if msg.Op == "execute_actions" {

			var signReq signRequest
			err := json.Unmarshal([]byte(msg.Data), &signReq)
			if err != nil {
				return nil
			}

			err = s.ms.waitCheckBh(ACTION_INTERVAL, signReq.BlockHeight)

			if err != nil {
				return nil
			}

			signPkg, err := s.ms.executeActions(signReq.BlockHeight)

			log.Verbose("executeActions signPkg", "txId", signPkg.TxId)

			if err != nil {
				return nil
			}

			if signPkg.TxId == signReq.TxId {
				kp := s.ms.getSigningKp()
				if kp == nil {
					return nil
				}
				sig, err := signPkg.Tx.Sign(*kp, s.ms.hiveClient.ChainID)
				if err != nil {
					return nil
				}

				resp := signResponse{
					TxId: signPkg.TxId,
					Sig:  sig,
				}

				data, _ := json.Marshal(resp)

				send(p2pMessage{
					Type:    "sign_response",
					Version: "1",
					Op:      "execute_actions",
					Data:    string(data),
				})
			}
		} else if msg.Op == "fr_sync" {
			var signReq signRequest
			err := json.Unmarshal([]byte(msg.Data), &signReq)
			if err != nil {
				return nil
			}

			err = s.ms.waitCheckBh(SYNC_INTERVAL, signReq.BlockHeight)

			if err != nil {
				return nil
			}

			signPkg, err := s.ms.syncBalance(signReq.BlockHeight)

			if err != nil {
				return nil
			}

			if signPkg.TxId == signReq.TxId {
				kp := s.ms.getSigningKp()
				if kp == nil {
					return nil
				}
				sig, err := signPkg.Tx.Sign(*kp, s.ms.hiveClient.ChainID)
				if err != nil {
					return nil
				}

				resp := signResponse{
					TxId: signPkg.TxId,
					Sig:  sig,
				}

				data, _ := json.Marshal(resp)

				send(p2pMessage{
					Type:    "sign_response",
					Version: "1",
					Op:      "fr_sync",
					Data:    string(data),
				})
			}
		}
		// s.ms.executeActions()
		// sig, err := s.ms.signRequest(ctx, signReq)
		// if err != nil {
		// 	return err
		// }
		// resp := signResponse{
		// 	TxId: signReq.TxId,
		// 	Sig:  sig,
		// }
		// data, _ := json.Marshal(resp)
		// msg := p2pMessage{
		// 	Type:    "sign_response",
		// 	Version: "1",
		// 	Data:    string(data),
		// }
		// send(msg)
	} else if msg.Type == "sign_response" {
		var signResp signResponse
		err := json.Unmarshal([]byte(msg.Data), &signResp)
		if err != nil {
			return nil
		}
		// Guarded read + non-blocking send. The collector goroutine in
		// waitForSigs exits on its ctx timeout, so a blocking send here could
		// hang the pubsub dispatch goroutine forever on a full buffer with no
		// reader. Dropping a late signature is harmless — collection is
		// best-effort and the action is retried on the next tick.
		if ch := s.ms.getMsgChan(signResp.TxId); ch != nil {
			// NEW-GW-5: one response per author per txId reaches the
			// collector, however many that author sends.
			if !sigRespSeen.First(signResp.TxId, from) {
				return nil
			}
			select {
			case ch <- &msg:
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

func (p2pSpec) ParseMessage(data []byte) (p2pMessage, error) {
	res := p2pMessage{}
	json.Unmarshal(data, &res)
	return res, nil
}

func (p2pSpec) SerializeMessage(msg p2pMessage) []byte {
	ff, _ := json.Marshal(msg)
	return ff
}

func (p2pSpec) Topic() string {
	return "/gateway/v1"
}

var _ libp2p.PubSubServiceParams[p2pMessage] = p2pSpec{}

type p2pService struct {
}

func (ms *MultiSig) startP2P() error {
	service, err := libp2p.NewPubSubService(ms.p2p, p2pSpec{
		ms: ms,
	})
	if err != nil {
		return err
	}
	ms.service = service
	return nil
}

func (ms *MultiSig) stopP2P() error {
	if ms.service == nil {
		return nil
	}
	return ms.service.Close()
}
