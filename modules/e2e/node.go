package e2e

import (
	"fmt"
	"time"
	DataLayer "vsc-node/lib/datalayer"
	"vsc-node/lib/hive"
	"vsc-node/lib/utils"
	"vsc-node/modules/aggregate"
	"vsc-node/modules/announcements"
	blockproducer "vsc-node/modules/block-producer"
	"vsc-node/modules/common"
	"vsc-node/modules/common/common_types"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc"
	"vsc-node/modules/db/vsc/consensus_state"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	governance_db "vsc-node/modules/db/vsc/governance"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	"vsc-node/modules/db/vsc/nonces"
	"vsc-node/modules/db/vsc/poaseats"
	"vsc-node/modules/db/vsc/pendulum_settlements"
	rc_db "vsc-node/modules/db/vsc/rcs"
	"vsc-node/modules/db/vsc/transactions"
	tss_db "vsc-node/modules/db/vsc/tss"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"
	"vsc-node/modules/db/vsc/witnesses"
	election_proposer "vsc-node/modules/election-proposer"
	"vsc-node/modules/gateway"
	"vsc-node/modules/gql"
	"vsc-node/modules/gql/gqlgen"
	blockconsumer "vsc-node/modules/hive/block-consumer"
	"vsc-node/modules/hive/streamer"
	p2pInterface "vsc-node/modules/p2p"
	stateEngine "vsc-node/modules/state-processing"
	transactionpool "vsc-node/modules/transaction-pool"
	"vsc-node/lib/test_utils"
	"vsc-node/modules/tss"

	data_availability "vsc-node/modules/data-availability/server"

	wasm_runtime "vsc-node/modules/wasm/runtime_ipc"

	"github.com/chebyrash/promise"
	flatfs "github.com/ipfs/go-ds-flatfs"
	"github.com/vsc-eco/hivego"
)

type Node struct {
	Aggregate *aggregate.Aggregate

	StateEngine      *stateEngine.StateEngine
	P2P              *p2pInterface.P2PServer
	HiveConsumer     *blockconsumer.HiveConsumer
	ElectionProposer election_proposer.ElectionProposer

	TxPool *transactionpool.TransactionPool

	announcementsManager *announcements.AnnouncementsManager

	MockHiveBlocks   *test_utils.MockHiveBlockDb
	electionDb       elections.Elections
	contractsDb      contracts.Contracts
	balanceDb        ledger_db.Balances
	ledgerDb         ledger_db.Ledger
	interestClaimsDb ledger_db.InterestClaims
	nonceDb          nonces.Nonces
	rcDb             rc_db.RcDb
	transactionDb    transactions.Transactions
	tssCommitmentsDb tss_db.TssCommitments
	tssKeysDb        tss_db.TssKeys
	tssRequestsDb    tss_db.TssRequests
}

func (n *Node) Init() error {
	return nil
}

func (n *Node) Start() *promise.Promise[any] {
	// n.announcementsManager.Announce()
	return utils.PromiseResolve[any](nil)
}

func (n *Node) Stop() error {
	return nil
}

type MakeNodeInput struct {
	Username  string
	Runner    *E2ERunner
	BrcstFunc func(tx hivego.HiveTransaction) error
	Primary   bool
	Port      int
}

const SEED_PREFIX = "MOCK_SEED-"

func MakeNode(input MakeNodeInput) *Node {
	dataDir := "data-" + input.Username
	dbConf := db.NewDbConfig(dataDir)
	identityConfig := common.NewIdentityConfig(dataDir)
	p2pConfig := p2pInterface.NewConfig(dataDir)
	gqlConfig := gql.NewGqlConfig(dataDir)
	aggregate.New([]aggregate.Plugin{dbConf, identityConfig, p2pConfig, gqlConfig}).Init()
	dbConf.SetDbName("go-vsc-" + input.Username)
	identityConfig.SetUsername(input.Username)
	p2pConfig.SetOptions(p2pInterface.P2POpts{
		Port:                   input.Port,
		ServerMode:             true,
		AllowPrivate:           true,
		Bootnodes:              []string{},
		PubsubBufferSize:       4096,
		PubsubConcurrencyLimit: 4096,
	})
	gqlConfig.SetHostAddr("0.0.0.0:7080")

	db := db.New(dbConf)
	vscDb := vsc.New(db, dbConf)
	hiveBlocks := &test_utils.MockHiveBlockDb{}
	vscBlocks := vscBlocks.New(vscDb)
	witnessesDb := witnesses.New(vscDb)
	electionDb := elections.New(vscDb)
	contractDb := contracts.New(vscDb)
	txDb := transactions.New(vscDb)
	ledgerDb := ledger_db.New(vscDb)
	balanceDb := ledger_db.NewBalances(vscDb)
	actionsDb := ledger_db.NewActionsDb(vscDb)
	interestClaims := ledger_db.NewInterestClaimDb(vscDb)
	contractState := contracts.NewContractState(vscDb)
	rcDb := rc_db.New(vscDb)
	nonceDb := nonces.New(vscDb)

	tssRequests := tss_db.NewRequests(vscDb)
	tssCommitments := tss_db.NewCommitments(vscDb)
	tssKeys := tss_db.NewKeys(vscDb)
	governanceDb := governance_db.New(vscDb)
	// POA seat registry — the on-chain allowlist of vetted operator accounts
	// eligible for election. Inert until the consensus floor reaches 0.7.0.
	poaSeatsDb := poaseats.New(vscDb)
	pendulumSettlementsDb := pendulum_settlements.New(vscDb)
	consensusStateDb := consensus_state.New(vscDb)

	sysConfig := systemconfig.MocknetConfig()
	kp := HashSeed([]byte(SEED_PREFIX + input.Username))

	hiveClient := hivego.NewHiveRpc(streamer.DefaultHiveURIs)
	hiveClient.ChainID = sysConfig.HiveChainId()

	brcst := hive.MockTransactionBroadcaster{
		KeyPair:  kp,
		Callback: input.BrcstFunc,
	}

	txCreator := hive.MockTransactionCreator{
		MockTransactionBroadcaster: brcst,
		TransactionCrafter:         hive.TransactionCrafter{},
	}

	hrpc := &MockHiveRpcClient{}

	var blockStatus common_types.BlockStatusGetter = nil
	p2p := p2pInterface.New(witnessesDb, p2pConfig, identityConfig, sysConfig, blockStatus)

	announcementsManager, _ := announcements.New(hrpc, identityConfig, sysConfig, p2pConfig, time.Hour*24, &txCreator, p2p)
	announcementsManager.SetElections(electionDb)

	datalayer := DataLayer.New(p2p, dataDir)
	wasm := wasm_runtime.New()

	se := stateEngine.New(
		sysConfig,
		datalayer,
		witnessesDb,
		electionDb,
		contractDb,
		contractState,
		txDb,
		ledgerDb,
		balanceDb,
		hiveBlocks,
		interestClaims,
		vscBlocks,
		actionsDb,
		rcDb,
		nonceDb,
		tssKeys,
		tssCommitments,
		tssRequests,
		governanceDb,
		poaSeatsDb,
		pendulumSettlementsDb,
		consensusStateDb,
		wasm,
		identityConfig,
	)

	blockConsumer := blockconsumer.New(se)

	txpool := transactionpool.New(p2p, txDb, nonceDb, electionDb, hiveBlocks, datalayer, identityConfig, se.RcSystem, se, sysConfig.NetId())

	dbNuker := NewDbNuker(vscDb)

	ep := election_proposer.New(
		p2p,
		witnessesDb,
		electionDb,
		poaSeatsDb,
		vscBlocks,
		balanceDb,
		datalayer,
		&txCreator,
		identityConfig,
		sysConfig,
		se,
		blockConsumer,
	)

	bp := blockproducer.New(
		p2p,
		blockConsumer,
		se,
		identityConfig,
		sysConfig,
		&txCreator,
		datalayer,
		electionDb,
		vscBlocks,
		txDb,
		se.RcSystem,
		nonceDb,
	)

	multisig := gateway.New(
		sysConfig,
		witnessesDb,
		electionDb,
		actionsDb,
		balanceDb,
		&txCreator,
		blockConsumer,
		p2p,
		se,
		identityConfig,
		hiveClient,
	)

	dataAvailability := data_availability.New(p2p, identityConfig, datalayer, electionDb)

	sr := streamer.NewStreamReader(hiveBlocks, blockConsumer.ProcessBlock, se.SaveBlockHeight, 0)

	ds, err := flatfs.CreateOrOpen(dataDir+"/keys", flatfs.Prefix(1), false)
	if err != nil {
		panic(err)
	}
	tssManager := tss.New(
		p2p,
		tssKeys,
		tssRequests,
		tssCommitments,
		witnessesDb,
		electionDb,
		blockConsumer,
		se,
		identityConfig,
		sysConfig,
		ds,
		&txCreator,
		contractState,
		datalayer,
	)

	plugins := make([]aggregate.Plugin, 0)
	plugins = append(plugins,
		dbConf,
		db,
		identityConfig,
		announcementsManager,
		vscDb,
		dbNuker,
		witnessesDb,
		p2p,
		datalayer,
		electionDb,
		contractDb,
		hiveBlocks,
		vscBlocks,
		txDb,
		ledgerDb,
		actionsDb,
		balanceDb,
		interestClaims,
		contractState,
		rcDb,
		nonceDb,
		poaSeatsDb,
		tssCommitments,
		tssKeys,
		tssRequests,
		governanceDb,
		pendulumSettlementsDb,
		consensusStateDb,
		dataAvailability,
		blockConsumer,
		wasm,
		se,
		bp,
		ep,
		txpool,
		multisig,
		sr,
		tssManager,
	)

	if input.Primary {
		gqlManager := gql.New(gqlgen.NewExecutableSchema(gqlgen.Config{Resolvers: &gqlgen.Resolver{
			Witnesses:      witnessesDb,
			TxPool:         txpool,
			Balances:       balanceDb,
			Ledger:         ledgerDb,
			Actions:        actionsDb,
			Elections:      electionDb,
			Transactions:   txDb,
			Nonces:         nonceDb,
			Rc:             rcDb,
			HiveBlocks:     hiveBlocks,
			StateEngine:    se,
			Da:             datalayer,
			Contracts:      contractDb,
			ContractsState: contractState,
			TssKeys:        tssKeys,
			TssCommitments: tssCommitments,
			TssRequests:    tssRequests,
			Governance:     governanceDb,
			InterestClaims: interestClaims,
		}}), gqlConfig)
		plugins = append(plugins, gqlManager)
	}

	if input.Runner != nil {

		fmt.Println("Setting r2e")
		input.Runner.Datalayer = datalayer
		input.Runner.Witnesses = witnessesDb
		input.Runner.HiveCreator = &txCreator

		input.Runner.ElectionProposer = ep
		input.Runner.HiveConsumer = blockConsumer
		input.Runner.P2pService = p2p
		input.Runner.IdentityConfig = identityConfig
		input.Runner.SystemConfig = systemconfig.MocknetConfig()
		input.Runner.TxDb = txDb
	}

	return &Node{
		Aggregate:        aggregate.New(plugins),
		StateEngine:      se,
		P2P:              p2p,
		HiveConsumer:     blockConsumer,
		ElectionProposer: ep,

		TxPool: txpool,

		announcementsManager: announcementsManager,

		MockHiveBlocks:   hiveBlocks,
		electionDb:       electionDb,
		contractsDb:      contractDb,
		balanceDb:        balanceDb,
		ledgerDb:         ledgerDb,
		interestClaimsDb: interestClaims,
		nonceDb:          nonceDb,
		rcDb:             rcDb,
		transactionDb:    txDb,
		tssCommitmentsDb: tssCommitments,
		tssKeysDb:        tssKeys,
		tssRequestsDb:    tssRequests,
	}
}

type MakeClientInput struct {
	BrcstFunc func(tx hivego.HiveTransaction) error
}

type NodeClient struct {
	Plugins    []aggregate.Plugin
	P2PService *p2pInterface.P2PServer
	Identity   common.IdentityConfig
	System     systemconfig.SystemConfig
}

func MakeClient(input MakeClientInput) NodeClient {
	dataDir := "data-mock-client"
	identityConfig := common.NewIdentityConfig(dataDir)

	identityConfig.Init()
	identityConfig.SetUsername("mock-client")

	p2pConfig := p2pInterface.NewConfig(dataDir)
	p2pConfig.Init()
	p2pConfig.SetOptions(p2pInterface.P2POpts{
		Port:                   0,
		ServerMode:             false,
		AllowPrivate:           true,
		Bootnodes:              []string{},
		PubsubBufferSize:       4096,
		PubsubConcurrencyLimit: 4096,
	})

	sysConfig := systemconfig.MocknetConfig()
	wits := witnesses.NewEmptyWitnesses()
	p2p := p2pInterface.New(wits, p2pConfig, identityConfig, sysConfig, nil)

	plugins := make([]aggregate.Plugin, 0)
	plugins = append(plugins,
		identityConfig,
		p2p,
	)

	return NodeClient{
		Plugins:    plugins,
		P2PService: p2p,
		Identity:   identityConfig,
		System:     sysConfig,
	}
}
