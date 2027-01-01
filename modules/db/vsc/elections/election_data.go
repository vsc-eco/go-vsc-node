package elections

import (
	"slices"
	"vsc-node/lib/dids"
	"vsc-node/lib/utils"

	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/multiformats/go-multihash"
)

func (e ElectionData) Cid() (cid.Cid, error) {
	node, err := cbornode.WrapObject(e, multihash.SHA2_256, -1)
	if err != nil {
		return cid.Cid{}, err
	}

	return node.Cid(), nil
}

func (e ElectionData) Node() (*cbornode.Node, error) {
	node, err := cbornode.WrapObject(e, multihash.SHA2_256, -1)
	if err != nil {
		return nil, err
	}

	return node, nil
}

// VoteKeys returns the secp256k1 keys with which the members of this committee
// have to sign their votes too, none for a committee elected before 0.22.0.
func (e ElectionResult) VoteKeys() dids.VoteKeys {
	keys := utils.Map(e.Members, func(m ElectionMember) string { return m.GatewayKey })
	if !slices.ContainsFunc(keys, func(k string) bool { return k != "" }) {
		return nil
	}
	return keys
}

func (e ElectionData) MemberKeys() []dids.BlsDID {
	return utils.Map(e.Members, func(m ElectionMember) dids.BlsDID {
		return dids.BlsDID(m.Key)
	})
}
