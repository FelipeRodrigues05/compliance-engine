// Package messaging connects the engine to RabbitMQ: it answers the bank's screening
// requests, consumes the bank's events and relays the engine's outbox. A lost
// connection is re-established with backoff; readiness reports whether it is up.
package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"golang.org/x/sync/errgroup"

	"github.com/FelipeRodrigues05/compliance-engine/internal/compliance"
	"github.com/FelipeRodrigues05/compliance-engine/internal/events"
	"github.com/FelipeRodrigues05/compliance-engine/internal/observability"
	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
)

// Config tunes the broker side of the engine.
type Config struct {
	URL string
	// ScreeningConcurrency is how many screening requests are decided at once.
	ScreeningConcurrency int
	// ScreeningMaxAge drops requests older than this: the bank has already given up
	// on them (it rejects on timeout), so deciding them would only skew the history.
	ScreeningMaxAge time.Duration
	// EventConcurrency is how many bank events are projected at once.
	EventConcurrency int
	// EventMaxAttempts is how often a failing event is tried before it is dead-lettered.
	EventMaxAttempts int
	// HandlerTimeout bounds the work on one message, including during shutdown.
	HandlerTimeout time.Duration
	Outbox         OutboxConfig
}

// OutboxConfig tunes the relay.
type OutboxConfig struct {
	BatchSize      int
	PollInterval   time.Duration
	MaxBackoff     time.Duration
	ConfirmTimeout time.Duration
	Retention      time.Duration
}

// Broker runs every RabbitMQ worker of the engine.
type Broker struct {
	cfg       Config
	svc       *compliance.Service
	store     *postgres.Store
	metrics   *observability.Metrics
	log       *slog.Logger
	connected atomic.Bool
}

// NewBroker wires the broker; Run starts it.
func NewBroker(cfg Config, svc *compliance.Service, store *postgres.Store, metrics *observability.Metrics, log *slog.Logger) *Broker {
	return &Broker{cfg: cfg, svc: svc, store: store, metrics: metrics, log: log}
}

// Connected reports whether a session with RabbitMQ is up.
func (b *Broker) Connected() bool { return b.connected.Load() }

// Run keeps a session open until ctx is cancelled, reconnecting with backoff. It
// returns once in-flight messages are finished.
func (b *Broker) Run(ctx context.Context) error {
	const minBackoff, maxBackoff = time.Second, 30 * time.Second
	backoff := minBackoff
	for {
		started := time.Now()
		err := b.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(started) > maxBackoff {
			backoff = minBackoff // the last session was healthy for a while
		}
		b.log.Warn("RabbitMQ session ended, reconnecting", "error", err, "in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (b *Broker) session(ctx context.Context) error {
	conn, err := amqp.DialConfig(b.cfg.URL, amqp.Config{
		Heartbeat:  10 * time.Second,
		Properties: amqp.Table{"connection_name": "compliance-engine"},
	})
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	// Closing errors on the way out change nothing: the connection is gone either way.
	defer func() { _ = conn.Close() }()
	closed := conn.NotifyClose(make(chan *amqp.Error, 1))

	if err := declareTopology(conn); err != nil {
		return err
	}
	b.connected.Store(true)
	b.metrics.BrokerConnected.Set(1)
	defer func() {
		b.connected.Store(false)
		b.metrics.BrokerConnected.Set(0)
	}()
	b.log.Info("connected to RabbitMQ")

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return b.serveScreening(gctx, conn) })
	g.Go(func() error { return b.consumeEvents(gctx, conn) })
	g.Go(func() error { return b.relayOutbox(gctx, conn) })
	g.Go(func() error {
		select {
		case err := <-closed:
			return closeError("connection", err)
		case <-gctx.Done():
			return nil
		}
	})
	return g.Wait()
}

// closeError describes a closed connection or channel. A nil err means a clean close.
func closeError(what string, err *amqp.Error) error {
	if err == nil {
		return fmt.Errorf("%s closed", what)
	}
	return fmt.Errorf("%s closed: %w", what, err)
}

// declareTopology declares what this engine consumes. It is idempotent, and the bank
// declares the shared exchange the same way.
func declareTopology(conn *amqp.Connection) error {
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open topology channel: %w", err)
	}
	defer func() { _ = ch.Close() }()

	if err := ch.ExchangeDeclare(events.EventsExchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare %s: %w", events.EventsExchange, err)
	}
	if _, err := ch.QueueDeclare(events.EventsDLQ, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare %s: %w", events.EventsDLQ, err)
	}
	if _, err := ch.QueueDeclare(events.EventsQueue, true, false, false, false, amqp.Table{
		"x-dead-letter-exchange":    "",
		"x-dead-letter-routing-key": events.EventsDLQ,
	}); err != nil {
		return fmt.Errorf("declare %s: %w", events.EventsQueue, err)
	}
	for _, key := range []string{events.UserCreated, events.AccountOpened, events.AccountBalanceChanged} {
		if err := ch.QueueBind(events.EventsQueue, key, events.EventsExchange, false, nil); err != nil {
			return fmt.Errorf("bind %s to %s: %w", events.EventsQueue, key, err)
		}
	}
	// Requests the bank no longer waits for are worthless: expire them instead of
	// dead-lettering. The bank also sets a per-message expiration equal to its timeout.
	if _, err := ch.QueueDeclare(events.ScreeningQueue, true, false, false, false, amqp.Table{
		"x-message-ttl": int32(30_000),
	}); err != nil {
		return fmt.Errorf("declare %s: %w", events.ScreeningQueue, err)
	}
	return nil
}

// consume runs handle on up to concurrency deliveries at a time until ctx is cancelled
// (then it stops consuming and lets the handlers in flight finish) or the channel dies.
func consume(ctx context.Context, conn *amqp.Connection, queue string, concurrency int, handle func(amqp.Delivery)) error {
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open channel for %s: %w", queue, err)
	}
	defer func() { _ = ch.Close() }()
	if err := ch.Qos(concurrency*2, 0, false); err != nil {
		return fmt.Errorf("set prefetch for %s: %w", queue, err)
	}
	tag := "compliance-engine." + queue
	deliveries, err := ch.Consume(queue, tag, false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume %s: %w", queue, err)
	}

	var wg sync.WaitGroup
	for range concurrency {
		wg.Go(func() {
			for d := range deliveries {
				handle(d)
			}
		})
	}

	stopped := make(chan struct{})
	go func() {
		wg.Wait()
		close(stopped)
	}()
	select {
	case <-ctx.Done():
		// The server stops delivering; deliveries closes once the buffered ones are handled.
		_ = ch.Cancel(tag, false)
		<-stopped
		return nil
	case <-stopped:
		return errors.New("delivery channel of " + queue + " closed")
	}
}

// handlerContext outlives a shutdown signal, so a message being handled is finished
// (and acked) instead of being abandoned halfway.
func (b *Broker) handlerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), b.cfg.HandlerTimeout)
}
