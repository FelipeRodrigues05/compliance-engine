package messaging

import (
	"context"
	"errors"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/FelipeRodrigues05/compliance-engine/internal/compliance"
	"github.com/FelipeRodrigues05/compliance-engine/internal/events"
)

// consumeEvents projects the bank's events. A failing event is retried a few times
// with backoff and then dead-lettered to compliance-engine.events.dlq; an event that
// can never succeed (malformed, unknown type) is dead-lettered at once.
func (b *Broker) consumeEvents(ctx context.Context, conn *amqp.Connection) error {
	return consume(ctx, conn, events.EventsQueue, b.cfg.EventConcurrency, func(d amqp.Delivery) {
		hctx, cancel := b.handlerContext(ctx)
		defer cancel()

		event, err := events.Decode(d.Body)
		if err != nil {
			b.log.Error("dead-lettering malformed event", "messageId", d.MessageId, "error", err)
			b.metrics.EventsConsumed.WithLabelValues("unknown", "dead-lettered").Inc()
			_ = d.Nack(false, false)
			return
		}
		log := b.log.With("eventId", event.EventID, "eventType", event.EventType, "correlationId", event.CorrelationID)

		backoff := 500 * time.Millisecond
		for attempt := 1; ; attempt++ {
			err = b.svc.HandleBankEvent(hctx, event)
			if err == nil {
				b.metrics.EventsConsumed.WithLabelValues(event.EventType, "ok").Inc()
				_ = d.Ack(false)
				return
			}
			if errors.Is(err, compliance.ErrUnsupportedEvent) || attempt >= b.cfg.EventMaxAttempts {
				break
			}
			log.Warn("event failed, retrying", "attempt", attempt, "error", err)
			if !sleep(hctx, backoff) {
				break
			}
			backoff *= 2
		}
		log.Error("dead-lettering event", "error", err)
		b.metrics.EventsConsumed.WithLabelValues(event.EventType, "dead-lettered").Inc()
		_ = d.Nack(false, false)
	})
}

// sleep waits d, or returns false early when ctx ends.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
