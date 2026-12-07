package libp2p

import (
	"context"
	"io"
	"sync"
	"time"
	start_status "vsc-node/modules/start-status"

	"vsc-node/lib/utils"

	"github.com/chebyrash/promise"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

type SendFunc[Msg any] func(msg Msg) error

type PubSubServiceParams[Msg any] interface {
	Topic() string

	ValidateMessage(ctx context.Context, from peer.ID, msg *pubsub.Message, parsedMsg Msg) bool
	HandleMessage(ctx context.Context, from peer.ID, msg Msg, send SendFunc[Msg]) error
	HandleRawMessage(ctx context.Context, rawMsg *pubsub.Message, send SendFunc[Msg]) error

	ParseMessage(data []byte) (Msg, error)
	SerializeMessage(msg Msg) []byte
}

type PubSubService[Msg any] = *pubSubService[Msg]

type pubSubService[Msg any] struct {
	topic       *pubsub.Topic
	cancelRelay pubsub.RelayCancelFunc
	sub         *pubsub.Subscription

	params PubSubServiceParams[Msg]

	ctx       context.Context
	cancelCtx context.CancelFunc

	startStatus start_status.StartStatus

	// semaphore limits concurrent message handler goroutines to prevent DoS
	semaphore chan struct{}
}

var _ io.Closer = &pubSubService[any]{}
var _ start_status.Starter = &pubSubService[any]{}

// Started implements io.Closer.
func (p *pubSubService[Msg]) Close() error {
	p.cancelRelay()
	p.sub.Cancel()
	p.cancelCtx()
	return p.topic.Close()
}

func (p *pubSubService[Msg]) Send(msg Msg) error {
	b := p.params.SerializeMessage(msg)
	return p.topic.Publish(p.ctx, b)
}

// TopicPeers is how many connected peers are subscribed to this service's topic.
func (p *pubSubService[Msg]) TopicPeers() int {
	return len(p.topic.ListPeers())
}

func (p *pubSubService[Msg]) Context() context.Context {
	return p.ctx
}

// Started implements start_status.Starter.
func (p *pubSubService[Msg]) Started() *promise.Promise[any] {
	return p.startStatus.Started()
}

func NewPubSubService[Msg any](p2p *P2PServer, service PubSubServiceParams[Msg]) (PubSubService[Msg], error) {
	topicName := p2p.systemConfig.PubSubTopicPrefix() + service.Topic()
	topic, err := p2p.pubsub.Join(topicName)
	if err != nil {
		return nil, err
	}

	cancelRelay, err := topic.Relay()
	if err != nil {
		return nil, err
	}

	// Invalid messages are not relayed nor processed by subscribers
	err = p2p.pubsub.RegisterTopicValidator(topicName, guardedValidator(topicName, service))
	if err != nil {
		return nil, err
	}

	sub, err := topic.Subscribe(pubsub.WithBufferSize(p2p.config.Get().PubsubBufferSize))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.TODO())

	startStatus := start_status.New()

	res := &pubSubService[Msg]{
		topic:       topic,
		cancelRelay: cancelRelay,
		sub:         sub,
		params:      service,
		ctx:         ctx,
		cancelCtx:   cancel,
		startStatus: startStatus,
		semaphore:   make(chan struct{}, p2p.config.Get().PubsubConcurrencyLimit),
	}

	go func() {
		_, err := promise.All(ctx,
			p2p.Started(),
			promise.New(func(resolve func(any), reject func(error)) {
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						// peers := topic.ListPeers()
						resolve(nil)
						// fmt.Println(p2p.PeerInfo().GetPeerId(), "pubsub", service.Topic(), "peers:", len(peers))
						// if len(peers) > 0 {
						// 	return
						// }
					}
				}
			}),
		).Await(ctx)
		if err != nil {
			startStatus.TriggerStartFailure(err)
			return
		}
		startStatus.TriggerStart()
	}()

	go func() {
		for {
			msg, err := sub.Next(ctx)
			if err != nil {
				log.Warn("subscription error", "topic", service.Topic(), "err", err)
				res.Close()
				return
			}

			// TODO isn't this already run internally by libp2p?
			// if !service.ValidateMessage(ctx, msg.GetFrom(), msg) {
			// 	continue
			// }

			// Attempt to acquire semaphore; drop message if at capacity
			select {
			case res.semaphore <- struct{}{}:
			default:
				log.Warn("pubsub: dropping message, concurrency limit reached", "topic", service.Topic())
				continue
			}

			// N-L4: each dispatch goroutine processes untrusted P2P
			// input. Wrap in recover so a panic in a handler (or in
			// any library it calls) does not kill the process.
			go utils.RecoverGoroutine("pubsub.dispatch."+service.Topic(), func() {
				defer func() { <-res.semaphore }()

				parsedMsg, err := service.ParseMessage(msg.GetData())
				if err != nil {
					//TODO handle error
					return
				}

				var wg sync.WaitGroup
				wg.Add(2)

				go utils.RecoverGoroutine("pubsub.handleRaw."+service.Topic(), func() {
					defer wg.Done()
					err := service.HandleRawMessage(ctx, msg, res.Send)
					if err != nil {
						//TODO handle error
						return
					}
				})

				go utils.RecoverGoroutine("pubsub.handleMessage."+service.Topic(), func() {
					defer wg.Done()
					err := service.HandleMessage(ctx, msg.GetFrom(), parsedMsg, res.Send)
					if err != nil {
						//TODO handle error
						log.Verbose("pubsub handling error", "topic", service.Topic(), "err", err)
						return
					}
				})

				wg.Wait()
			})
		}
	}()

	return res, nil
}

// guardedValidator is the topic validator: parse, then validate. A panic in
// either rejects the message instead of crashing the node. go-libp2p-pubsub
// v0.11.0 runs validators on its own goroutines with no recover, and a gossip
// message reaches every node, so one message that makes a parser or
// validator panic would otherwise take the whole network down at once
// (hardening, incident-shape run 11-30). Every node rejects the same message,
// so they stay consistent; a message that does not panic is handled exactly
// as before.
func guardedValidator[Msg any](topicName string, service PubSubServiceParams[Msg]) func(context.Context, peer.ID, *pubsub.Message) bool {
	return func(ctx context.Context, from peer.ID, msg *pubsub.Message) (ok bool) {
		defer func() {
			if r := recover(); r != nil {
				log.Error("p2p topic validator panicked; message rejected", "topic", topicName, "from", from, "panic", r)
				ok = false
			}
		}()
		parsedMsg, err := service.ParseMessage(msg.GetData())
		if err != nil {
			return false
		}
		return service.ValidateMessage(ctx, from, msg, parsedMsg)
	}
}
