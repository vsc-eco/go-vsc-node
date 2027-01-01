package data_availability_server

import (
	"context"
	"fmt"
	"math"
	"vsc-node/lib/dids"
	"vsc-node/modules/common/common_types"
	data_availability_spec "vsc-node/modules/data-availability/spec"
	"vsc-node/modules/db/vsc/elections"
	libp2p "vsc-node/modules/p2p"

	"github.com/libp2p/go-libp2p/core/peer"
)

type p2pSpec struct {
	data_availability_spec.P2pSpec
	elections elections.Elections
}

type p2pMessage = data_availability_spec.P2pMessage

var _ libp2p.PubSubServiceParams[p2pMessage] = p2pSpec{}

func (d *DataAvailability) startP2P() error {
	var err error
	d.service, err = libp2p.NewPubSubService(d.p2p, p2pSpec{data_availability_spec.New(d.conf, d.dl), d.elections})
	return err
}

func (d *DataAvailability) stopP2P() error {
	if d.service == nil {
		return nil
	}
	return d.service.Close()
}

// HandleMessage implements libp2p.PubSubServiceParams.
func (s p2pSpec) HandleMessage(ctx context.Context, from peer.ID, msg p2pMessage, send libp2p.SendFunc[p2pMessage]) error {
	switch msg.Type() {
	case data_availability_spec.P2pMessageData:
		c, err := s.Datalayer().PutRaw(msg.Data(), common_types.PutRawOptions{Pin: true})
		if err != nil {
			return fmt.Errorf("failed to create cid: %w", err)
		}

		var committee dids.VoteKeys
		if election, err := s.elections.GetElectionByHeight(math.MaxInt64 - 1); err == nil {
			committee = election.VoteKeys()
		}
		sig, err := s.Conf().SignVote(*c, committee)
		if err != nil {
			return fmt.Errorf("failed to sign data: %w", err)
		}

		return send(data_availability_spec.NewP2pMessage(data_availability_spec.P2pMessageSignature, sig))
	}
	return nil
}
