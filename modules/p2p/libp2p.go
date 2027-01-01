package libp2p

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"vsc-node/lib/utils"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/aggregate"
	"vsc-node/modules/common"
	"vsc-node/modules/common/common_types"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/witnesses"
	start_status "vsc-node/modules/start-status"

	"github.com/chebyrash/promise"
	"github.com/ipfs/go-cid"
	libp2p "github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	kadDht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/routing"
	"github.com/libp2p/go-libp2p/p2p/host/autorelay"
	rhost "github.com/libp2p/go-libp2p/p2p/host/routed"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	quic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	multiaddr "github.com/multiformats/go-multiaddr"
	"github.com/robfig/cron/v3"

	// rpc "github.com/libp2p/go-libp2p-gorpc"
	// p "vsc-node/lib/pubsub"
	// "vsc-node/modules/aggregate"

	drouting "github.com/libp2p/go-libp2p/p2p/discovery/routing"
	dutil "github.com/libp2p/go-libp2p/p2p/discovery/util"
)

var log = vsclog.Module("p2p")

// bootnodeDialTimeout caps each bootstrap-peer connect. Dialing a peer whose
// address is unknown triggers a full Kademlia lookup that can otherwise run
// several minutes per peer; the connectRegisteredPeers cron retries every 5m.
var bootnodeDialTimeout = 60 * time.Second

type P2PServer struct {
	witnessDb    WitnessGetter
	idConfig     common.IdentityConfig
	systemConfig systemconfig.SystemConfig
	config       P2PConfig

	host   host.Host
	dht    *kadDht.IpfsDHT
	pubsub *pubsub.PubSub
	cron   *cron.Cron

	// gater: pentest finding N-L6. Lazy-initialised; access via
	// p2pServer.connectionGater().
	gater *p2pConnectionGater

	startStatus start_status.StartStatus
	blockStatus common_types.BlockStatusGetter

	reachabilityStatus network.Reachability

	bgCancel context.CancelFunc // cancels background goroutines on Stop()

	// keyNodeMembers returns the peer IDs of the current and previous
	// committee for the key-node gate (row 5c guard 1); set by the node's
	// wiring, which holds the election and witness stores.
	keyNodeMembers func() ([]string, error)
}

// SetKeyNodeMembersSource gives the key-node gate its committee peer IDs
// (row 5c guard 1). Call before Start.
func (p2ps *P2PServer) SetKeyNodeMembersSource(fn func() ([]string, error)) {
	p2ps.keyNodeMembers = fn
}

// keyNodeRefreshEvery is how often a gated node reloads the committee it
// admits. An election can land at any point of the 100-block reshare cycle (it
// is timed from the previous election), so a newly elected member can be in a
// TSS session before a gated node has reloaded. TSS retries a failed message 3
// times on a 3 s ticker (about 9 s, modules/tss), so the reload must come
// sooner than that or the new member's messages are dropped, the session times
// out and blame can name an innocent member. Mainnet conditions, 11-30.
const keyNodeRefreshEvery = 5 * time.Second

// peerIDOf reads a base58 peer ID or a multiaddr ending in /p2p/<id>.
func peerIDOf(s string) (peer.ID, error) {
	s = strings.TrimSpace(s)
	if pid, err := peer.Decode(s); err == nil {
		return pid, nil
	}
	maddr, err := multiaddr.NewMultiaddr(s)
	if err != nil {
		return "", err
	}
	info, err := peer.AddrInfoFromP2pAddr(maddr)
	if err != nil {
		return "", err
	}
	return info.ID, nil
}

// refreshKeyNodeMembers loads the committee peer IDs into the gate.
func (p2ps *P2PServer) refreshKeyNodeMembers() {
	ids, err := p2ps.keyNodeMembers()
	if err != nil {
		log.Warn("p2p: key-node gate could not load the committee; keeping the previous set", "err", err)
		return
	}
	parsed := make([]peer.ID, 0, len(ids))
	for _, s := range ids {
		if pid, err := peerIDOf(s); err == nil {
			parsed = append(parsed, pid)
		}
	}
	if len(parsed) == 0 {
		return // keep the previous set (or stay open until the committee is known)
	}
	p2ps.connectionGater().setAllowedMembers(parsed)
	log.Debug("p2p: key-node gate committee", "peers", len(parsed))
}

var _ aggregate.Plugin = &P2PServer{}
var _ start_status.Starter = &P2PServer{}

type WitnessGetter interface {
	GetLastestWitnesses(...witnesses.SearchOption) ([]witnesses.Witness, error)
}

func New(
	witnessDb WitnessGetter,
	config P2PConfig,
	idConfig common.IdentityConfig,
	sconf systemconfig.SystemConfig,
	blockStatus common_types.BlockStatusGetter,
) *P2PServer {
	return &P2PServer{
		witnessDb:    witnessDb,
		idConfig:     idConfig,
		cron:         cron.New(),
		startStatus:  start_status.New(),
		blockStatus:  blockStatus,
		config:       config,
		systemConfig: sconf,
	}
}

func (p2p *P2PServer) topicName() string {
	return p2p.systemConfig.PubSubTopicPrefix() + "/multicast"
}

// Finds VSC peers through DHT
func bootstrapVSCPeers(ctx context.Context, p2p *P2PServer) {
	h := p2p.host

	routingDiscovery := drouting.NewRoutingDiscovery(p2p.dht)
	dutil.Advertise(ctx, routingDiscovery, p2p.topicName())

	// Look for others who have announced and attempt to connect to them
	anyConnected := false
	for !anyConnected {
		peerChan, err := routingDiscovery.FindPeers(ctx, p2p.topicName())
		if err != nil {
			// Pentest finding N-L5: panic on transient discovery
			// failure killed the whole node — peer discovery
			// errors should be retried, not fatal.
			log.Warn("FindPeers failed during bootstrap discovery", "err", err)
			time.Sleep(2 * time.Second)
			continue
		}
		for peer := range peerChan {
			if peer.ID == h.ID() {
				continue // No self connection
			}
			err := h.Connect(ctx, peer)
			if err == nil {
				anyConnected = true
			}
		}
		time.Sleep(30 * time.Second)
	}
	log.Info("bootstrap discovery complete")
}

// Started implements start_status.Starter.
func (p2pServer *P2PServer) Started() *promise.Promise[any] {
	return p2pServer.startStatus.Started()
}

// =================================
// ===== Plugin Implementation =====
// =================================

// Init implements aggregate.Plugin.
func (p2pServer *P2PServer) Init() error {
	//Future initialize using a configuration object with more detailed info
	key, err := p2pServer.idConfig.Libp2pPrivateKey()
	if err != nil {
		return err
	}

	ctx := context.Background()

	bootstrapPeers := []peer.AddrInfo{}
	//fill it up from system config
	for _, peerStr := range p2pServer.GetBootnodes() {
		peerId, err := peer.AddrInfoFromString(peerStr)
		if err != nil {
			log.Warn("error parsing bootstrap peer", "peer", peerStr, "err", err)
			continue
		}
		bootstrapPeers = append(bootstrapPeers, *peerId)
	}
	kadOptions := []kadDht.Option{
		kadDht.ProtocolPrefix(protocol.ID("/vsc.network/" + p2pServer.systemConfig.NetId())),
		kadDht.BootstrapPeers(bootstrapPeers...),
	}

	if p2pServer.config.Get().ServerMode {
		kadOptions = append(kadOptions, kadDht.Mode(kadDht.ModeServer))
	}

	relayResources := relay.DefaultResources()
	relayResources.MaxCircuits = 128
	relayResources.ReservationTTL = 8 * time.Hour

	port := p2pServer.config.Get().Port

	// Pentest finding N-L6: seed the ConnectionGater deny lists from
	// the node's p2p config before the host is built. Without this the
	// gater is allow-all dead code with no caller. Malformed entries
	// are logged and skipped so one bad line can't block startup.
	gater := p2pServer.connectionGater()
	nPeers, nSubnets, gaterErrs := gater.applyConfig(
		p2pServer.config.Get().BlockedPeers,
		p2pServer.config.Get().BlockedSubnets,
	)
	for _, gErr := range gaterErrs {
		log.Warn("p2p: skipping malformed connection-gater deny entry", "error", gErr)
	}
	if nPeers > 0 || nSubnets > 0 {
		log.Info("p2p: connection gater active", "blockedPeers", nPeers, "blockedSubnets", nSubnets)
	}
	// Row 5c guard 1: on a key-holding node that opts in, only known peers
	// connect: the bootstrap peers, GateAllowPeers and the committee
	// (refreshed from Start).
	if p2pServer.config.Get().KeyNodeGate {
		var static []peer.ID
		for _, s := range append(append([]string{}, p2pServer.GetBootnodes()...), p2pServer.config.Get().GateAllowPeers...) {
			if pid, err := peerIDOf(s); err == nil {
				static = append(static, pid)
			} else {
				log.Warn("p2p: key-node gate: skipping malformed peer entry", "entry", s, "error", err)
			}
		}
		gater.enableAllowMode(static)
		log.Info("p2p: key-node gate on: only bootstrap, GateAllowPeers and committee peers may connect", "static", len(static))
	}
	// P2P-START-1: no connection in or out until Start. Gossipsub registers at the end
	// of this Init and bitswap in the datalayer's Init; a peer that connects before
	// both exist is left unable to gossip to this node or serve it blocks.
	gater.holdUntilStart()

	var idht *dht.IpfsDHT
	options := []libp2p.Option{
		libp2p.ListenAddrStrings(
			fmt.Sprint("/ip4/0.0.0.0/udp/", port, "/quic-v1"),
			fmt.Sprint("/ip4/0.0.0.0/tcp/", port),
			fmt.Sprint("/ip6/::/udp/", port, "/quic-v1"),
			fmt.Sprint("/ip6/::/tcp/", port),
		),
		// Only what this node listens on. Without these the library also dials WebRTC,
		// WebTransport and WebSocket addresses, which have no use here.
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Transport(quic.NewTransport),
		libp2p.Identity(key),
		libp2p.EnableNATService(),
		// Pentest finding N-M3: relay.WithInfiniteLimits() removed.
		// relay.DefaultResources() (used to seed relayResources above)
		// already has Duration / Data / MaxCircuits caps; the previous
		// WithInfiniteLimits overrode all of them, making the node an
		// unmetered relay — a bandwidth amplification vector.
		libp2p.EnableRelayService(relay.WithResources(relayResources)),
		// Pentest finding N-M4: enforce connection caps so the host
		// can't accept unbounded peers under attack. Low/high water
		// 200/400 with 30s grace, matching common libp2p defaults.
		libp2p.ConnectionManager(p2pConnectionManager()),
		// Pentest finding N-L6: install a ConnectionGater so
		// operators can ban specific peer IDs or address ranges.
		// Deny lists are loaded above from the p2p config
		// (BlockedPeers / BlockedSubnets); editing the config and
		// restarting bans a peer. Default is allow-all (matches
		// prior behaviour). BlockPeer / UnblockPeer / BlockSubnet
		// remain available for programmatic runtime bans.
		libp2p.ConnectionGater(gater),
		libp2p.NATPortMap(),
		libp2p.EnableAutoNATv2(),
		libp2p.EnableHolePunching(),
		libp2p.EnableAutoRelayWithPeerSource(func(ctx context.Context, numPeers int) <-chan peer.AddrInfo {
			c := make(chan peer.AddrInfo, numPeers)

			if p2pServer.host != nil {
				for _, peer := range p2pServer.host.Network().Peers() {
					addrInfo := p2pServer.host.Peerstore().PeerInfo(peer)
					var goodPeer bool
					for _, a := range addrInfo.Addrs {
						if p2pServer.config.Get().AllowPrivate || IsPublicAddr(a) {
							goodPeer = true
						}
					}

					if goodPeer {
						c <- addrInfo
					}
				}
			}

			return c
		}, autorelay.WithMaxCandidateAge(5*time.Minute)),
		libp2p.Routing(func(h host.Host) (routing.PeerRouting, error) {
			idht, err = kadDht.New(context.Background(), h, kadOptions...)
			return idht, err
		}),
		libp2p.AddrsFactory(p2pServer.addrFactory),
	}

	p2p, err := libp2p.New(options...)
	if err != nil {
		return err
	}

	routedHost := rhost.Wrap(p2p, idht)
	p2pServer.host = routedHost
	p2pServer.dht = idht
	log.Info("p2p host ready", "peer_id", p2pServer.GetPeerId(), "addrs", p2pServer.Addrs())

	go func() {
		cSub, _ := p2pServer.host.EventBus().Subscribe(new(event.EvtLocalReachabilityChanged))
		defer cSub.Close()

		select {
		case stat := <-cSub.Out():

			log.Info("NAT status", "reachability", stat.(event.EvtLocalReachabilityChanged).Reachability)
			p2pServer.reachabilityStatus = stat.(event.EvtLocalReachabilityChanged).Reachability
		case <-time.After(30 * time.Second):

		}
	}()

	//Setup pubsub
	ps, err := pubsub.NewGossipSub(
		ctx,
		p2p,
		pubsub.WithDiscovery(drouting.NewRoutingDiscovery(p2pServer.dht)),
		pubsub.WithPeerExchange(true),
	)
	if err != nil {
		return err
	}

	p2pServer.pubsub = ps

	return nil
}

// Start implements aggregate.Plugin.
func (p2ps *P2PServer) Start() *promise.Promise[any] {
	// P2P-START-1: every plugin's Init has run (the aggregate Inits all plugins before
	// it Starts any), so every stream handler registered there exists. Open the gate
	// before the dials below.
	if p2ps.connectionGater().releaseHold() {
		log.Info("p2p: accepting connections", "protocols", len(p2ps.host.Mux().Protocols()))
	}

	p2ps.cron.AddFunc("@every 30m", func() {
		p2ps.discoverPeers()
	})

	p2ps.cron.AddFunc("@every 15m", func() {
		p2ps.advertiseSelf()
	})

	p2ps.cron.AddFunc("@every 5m", func() {
		p2ps.connectRegisteredPeers()
	})

	if p2ps.config.Get().KeyNodeGate && p2ps.keyNodeMembers != nil {
		p2ps.refreshKeyNodeMembers()
		p2ps.cron.AddFunc("@every "+keyNodeRefreshEvery.String(), p2ps.refreshKeyNodeMembers)
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	p2ps.bgCancel = bgCancel

	go func() {
		select {
		case <-time.After(1 * time.Minute):
			p2ps.advertiseSelf()
		case <-bgCtx.Done():
			return
		}
	}()

	uniquePeers := make(map[string]struct{})
	uniquePeersMu := sync.Mutex{}

	if !p2ps.systemConfig.OnMocknet() {
		// Dialing a bootnode whose address is unknown triggers a full
		// Kademlia lookup (RoutedHost.Connect → FindPeer → query.run), which
		// can run for minutes against a dead peer and is only bounded by the
		// ctx passed in. Dialing all mainnet bootnodes sequentially under
		// context.Background() therefore wedged Start() — the aggregate Start
		// loop could not reach its shutdown race, so a SIGINT during early
		// startup left the node running until the 30s backstop. Dial from a
		// goroutine bounded by bgCtx (canceled on Stop) so Start stays
		// non-blocking; the connectRegisteredPeers cron still re-attempts
		// unreachable bootnodes every 5 minutes.
		for _, peerStr := range p2ps.GetBootnodes() {
			peerId, err := peer.AddrInfoFromString(peerStr)
			if err != nil {
				log.Warn("bootstrap peer addr parse failed", "peer", peerStr, "err", err)
				continue
			}

			go func(peerId peer.ID, addrInfo peer.AddrInfo) {
				connectCtx, connectCancel := context.WithTimeout(bgCtx, bootnodeDialTimeout)
				defer connectCancel()

				if err := p2ps.host.Connect(connectCtx, addrInfo); err != nil {
					if bgCtx.Err() != nil {
						return
					}
					if connectCtx.Err() != nil {
						log.Warn("bootstrap peer dial timed out", "peer", peerId)
						return
					}
					log.Warn("failed to connect bootstrap peer", "peer", peerId, "err", err)
					return
				}

				uniquePeersMu.Lock()
				uniquePeers[peerId.String()] = struct{}{}
				uniquePeersMu.Unlock()
				p2ps.host.Peerstore().AddAddrs(peerId, addrInfo.Addrs, peerstore.ConnectedAddrTTL)
			}(peerId.ID, *peerId)
		}
	}

	if err := p2ps.dht.Bootstrap(context.Background()); err != nil {
		log.Warn("DHT bootstrap error", "err", err)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		for {
			peerLen := len(p2ps.host.Network().Peers())
			log.Info("connected peers", "count", peerLen)
			if log.Enabled(context.Background(), vsclog.LevelVerbose) {
				peerNames := make([]string, peerLen)
				for i, peer := range p2ps.host.Network().Peers() {
					peerNames[i] = peer.String()
				}
				log.Verbose("all peers", "ids", p2ps.host.Network().Peers())
			}

			uniquePeersMu.Lock()
			wantPeers := len(uniquePeers)
			uniquePeersMu.Unlock()

			if peerLen >= wantPeers-1 {
				p2ps.startStatus.TriggerStart()
			}

			select {
			case <-time.After(60 * time.Second):
			case <-bgCtx.Done():
				return
			}
		}
	}()

	p2ps.cron.Start()

	return utils.PromiseResolve[any](nil) //FIXME make this wait sub services to close
}

// Stop implements aggregate.Plugin.
func (p2p *P2PServer) Stop() error {
	if p2p.bgCancel != nil {
		p2p.bgCancel()
	}
	p2p.cron.Stop()
	return nil
}

func (pg *P2PServer) GetPeerId() string {
	return pg.host.ID().String()
}

func (pg *P2PServer) GetPeerAddr() multiaddr.Multiaddr {
	addrs := pg.host.Addrs()
	return addrs[0]
}
func (pg *P2PServer) GetPeerAddrs() []multiaddr.Multiaddr {
	addrs := pg.host.Addrs()
	return addrs
}

func (p2p *P2PServer) GetStatus() network.Reachability {
	return p2p.reachabilityStatus
}

func (p2p *P2PServer) GetBootnodes() []string {
	confNodes := p2p.config.Get().Bootnodes
	if len(confNodes) > 0 {
		return confNodes
	}
	return p2p.systemConfig.BootstrapPeers()
}

func (p2p *P2PServer) BroadcastCidWithContext(ctx context.Context, cid cid.Cid) error {
	return p2p.dht.Provide(ctx, cid, true)
}

func (p2p *P2PServer) BroadcastCid(cid cid.Cid) error {
	return p2p.BroadcastCidWithContext(p2p.dht.Context(), cid)
}

// func (p2p *P2PServer) BroadcastCid(cid cid.Cid) error {
// 	return p2p.Dht.Provide(p2p.Dht.Context(), cid, true)
// }

// FindProvidersAsync implements routing.ContentDiscovery.
func (p2pServer *P2PServer) FindProvidersAsync(ctx context.Context, cid cid.Cid, count int) <-chan peer.AddrInfo {
	return p2pServer.dht.FindProvidersAsync(ctx, cid, count)
}

// Provide implements provider.Provide.
func (p2pServer *P2PServer) Provide(ctx context.Context, cid cid.Cid, broadcast bool) error {
	return p2pServer.dht.Provide(ctx, cid, broadcast)
}

// Addrs implements host.Host.
func (p2pServer *P2PServer) Addrs() []multiaddr.Multiaddr {
	return p2pServer.host.Addrs()
}

// Close implements host.Host.
func (p2pServer *P2PServer) Close() error {
	return p2pServer.host.Close()
}

// ConnManager implements host.Host.
func (p2pServer *P2PServer) ConnManager() connmgr.ConnManager {
	return p2pServer.host.ConnManager()
}

// Connect implements host.Host.
func (p2pServer *P2PServer) Connect(ctx context.Context, pi peer.AddrInfo) error {
	return p2pServer.host.Connect(ctx, pi)
}

// EventBus implements host.Host.
func (p2pServer *P2PServer) EventBus() event.Bus {
	return p2pServer.host.EventBus()
}

// ID implements host.Host.
func (p2pServer *P2PServer) ID() peer.ID {
	return p2pServer.host.ID()
}

// Mux implements host.Host.
func (p2pServer *P2PServer) Mux() protocol.Switch {
	return p2pServer.host.Mux()
}

// Network implements host.Host.
func (p2pServer *P2PServer) Network() network.Network {
	return p2pServer.host.Network()
}

// NewStream implements host.Host.
func (p2pServer *P2PServer) NewStream(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
	return p2pServer.host.NewStream(ctx, p, pids...)
}

// Peerstore implements host.Host.
func (p2pServer *P2PServer) Peerstore() peerstore.Peerstore {
	return p2pServer.host.Peerstore()
}

// RemoveStreamHandler implements host.Host.
func (p2pServer *P2PServer) RemoveStreamHandler(pid protocol.ID) {
	p2pServer.host.RemoveStreamHandler(pid)
}

// SetStreamHandler implements host.Host.
func (p2pServer *P2PServer) SetStreamHandler(pid protocol.ID, handler network.StreamHandler) {
	p2pServer.host.SetStreamHandler(pid, handler)
}

// SetStreamHandlerMatch implements host.Host.
func (p2pServer *P2PServer) SetStreamHandlerMatch(
	pid protocol.ID,
	matcher func(protocol.ID) bool,
	handler network.StreamHandler,
) {
	p2pServer.host.SetStreamHandlerMatch(pid, matcher, handler)
}

func (p2p *P2PServer) addrFactory(addrs []multiaddr.Multiaddr) []multiaddr.Multiaddr {
	// If announce addresses are explicitly configured, use them exclusively
	if announceAddrs := p2p.config.Get().AnnounceAddrs; len(announceAddrs) > 0 {
		result := make([]multiaddr.Multiaddr, 0, len(announceAddrs))
		for _, addrStr := range announceAddrs {
			ma, err := multiaddr.NewMultiaddr(addrStr)
			if err != nil {
				continue
			}
			result = append(result, ma)
		}
		return result
	}

	filteredAddrs := make([]multiaddr.Multiaddr, 0)
	port := p2p.config.Get().Port

	for _, addr := range addrs {
		// Always include circuit addresses
		if isCircuitAddr(addr) {
			filteredAddrs = append(filteredAddrs, addr)
		}

		// Check if we have any public addresses and add both IPv4 and IPv6 listen addresses
		if p2p.config.Get().AllowPrivate || IsPublicAddr(addr) {
			// Check for IPv4
			ipAddr, err := addr.ValueForProtocol(multiaddr.P_IP4)
			if err == nil {
				ma1, _ := multiaddr.NewMultiaddr("/ip4/" + ipAddr + "/tcp/" + strconv.Itoa(port))
				filteredAddrs = append(filteredAddrs, ma1)
				ma2, _ := multiaddr.NewMultiaddr("/ip4/" + ipAddr + "/udp/" + strconv.Itoa(port) + "/quic-v1")
				filteredAddrs = append(filteredAddrs, ma2)
			}

			// Check for IPv6
			ipAddr6, err := addr.ValueForProtocol(multiaddr.P_IP6)
			if err == nil {
				ma1, _ := multiaddr.NewMultiaddr("/ip6/" + ipAddr6 + "/tcp/" + strconv.Itoa(port))
				filteredAddrs = append(filteredAddrs, ma1)
				ma2, _ := multiaddr.NewMultiaddr("/ip6/" + ipAddr6 + "/udp/" + strconv.Itoa(port) + "/quic-v1")
				filteredAddrs = append(filteredAddrs, ma2)
			}
		}
	}

	return filteredAddrs
}

func (p2p *P2PServer) connectRegisteredPeers() {
	opts := []witnesses.SearchOption{}

	witnesses, _ := p2p.witnessDb.GetLastestWitnesses(opts...)

	for _, witness := range witnesses {
		if witness.PeerId == "" {
			continue
		}
		witnessTime, _ := time.Parse(time.RFC3339, witness.Ts)
		//Check if witnessTime is 4 days old or longer
		if time.Since(witnessTime) > time.Hour*24*4 {
			continue
		}
		mp, err := multiaddr.NewMultiaddr("/p2p/" + witness.PeerId)

		if err != nil {
			continue
		}

		var selectedAddr []multiaddr.Multiaddr
		//Select
		for _, peer := range witness.PeerAddrs {
			m, err := multiaddr.NewMultiaddr(peer)
			if err != nil || m == nil {
				continue
			}

			if isCircuitAddr(m) {
				selectedAddr = append(selectedAddr, m.Encapsulate(mp))
				continue
			}

			if p2p.config.Get().AllowPrivate || IsPublicAddr(m) {
				selectedAddr = append(selectedAddr, m.Encapsulate(mp))
				continue
			}
		}

		peerId, _ := peer.AddrInfoFromString("/p2p/" + witness.PeerId)

		for _, peer := range p2p.host.Network().Peers() {
			if peer.String() == peerId.ID.String() {
				p2p.host.Peerstore().AddAddrs(peerId.ID, peerId.Addrs, peerstore.ConnectedAddrTTL)
				p2p.host.Connect(context.Background(), *peerId)
			}
		}
		addrInfo, err := peer.AddrInfosFromP2pAddrs(selectedAddr...)
		if err == nil && len(addrInfo) > 0 {
			p2p.host.Connect(context.Background(), addrInfo[0])
		}
	}
}

func (p2p *P2PServer) discoverPeers() {
	log.Verbose("discovering peers")
	if len(p2p.host.Network().Peers()) < 2 {
		if !p2p.systemConfig.OnMocknet() {
			for _, peerStr := range p2p.GetBootnodes() {
				peerId, _ := peer.AddrInfoFromString(peerStr)

				p2p.host.Connect(context.Background(), *peerId)
			}
		}
	}

	ctx := context.Background()

	h := p2p.host

	routingDiscovery := drouting.NewRoutingDiscovery(p2p.dht)

	// Look for others who have announced and attempt to connect to them
	peerChan, err := routingDiscovery.FindPeers(ctx, p2p.topicName())
	if err != nil {
		// Pentest finding N-L5: panic on transient discovery
		// failure killed the whole node. Log and bail out of
		// this discovery cycle; the caller will try again.
		log.Warn("FindPeers failed during reconnect cycle", "err", err)
		return
	}
	for {
		peer := <-peerChan
		if peer.ID == h.ID() {
			continue // No self connection
		}
		if peer.ID == "" {
			break
		}

		err := h.Connect(ctx, peer)
		if err == nil {
			p2p.host.Peerstore().AddAddrs(peer.ID, peer.Addrs, peerstore.ConnectedAddrTTL)
		}
	}

}

func (p2p *P2PServer) advertiseSelf() {
	routingDiscovery := drouting.NewRoutingDiscovery(p2p.dht)
	routingDiscovery.Advertise(context.Background(), p2p.topicName())
}

// =================================
// ===== PubSub Implementation =====
// =================================

// Peers implements pubsub.PubSub: the peers this node is connected to, none
// before Init has created the host.
func (l *P2PServer) Peers() []peer.ID {
	if l.host == nil {
		return nil
	}
	return l.host.Network().Peers()
}

// SendTo implements pubsub.PubSub.
func (l *P2PServer) SendTo(topic string, message []byte, recipients []peer.ID) {
	panic("unimplemented")
}

// SendToAll implements pubsub.PubSub.
func (l *P2PServer) SendToAll(topic string, message []byte) {
	panic("unimplemented")
}

func (l *P2PServer) Host() host.Host {
	if l.host == nil {
		panic("Host is not initialized")
	}
	return l.host
}
