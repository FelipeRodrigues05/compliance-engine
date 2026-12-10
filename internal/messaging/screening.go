package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/FelipeRodrigues05/compliance-engine/internal/events"
)

// serveScreening answers the bank's screening requests (request/reply). A request it
// cannot decide gets no reply: the bank times out and, failing closed, refuses the
// movement.
func (b *Broker) serveScreening(ctx context.Context, conn *amqp.Connection) error {
	replies, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open reply channel: %w", err)
	}
	defer func() { _ = replies.Close() }()
	var replyMu sync.Mutex

	return consume(ctx, conn, events.ScreeningQueue, b.cfg.ScreeningConcurrency, func(d amqp.Delivery) {
		hctx, cancel := b.handlerContext(ctx)
		defer cancel()
		log := b.log.With("messageId", d.MessageId)

		request, err := events.Decode(d.Body)
		switch {
		case err != nil:
			log.Error("dropping malformed screening request", "error", err)
			_ = d.Nack(false, false)
			return
		case request.EventType != events.ScreeningRequested:
			log.Error("dropping unexpected message on the screening queue", "eventType", request.EventType)
			_ = d.Nack(false, false)
			return
		case d.ReplyTo == "":
			log.Error("dropping screening request without reply-to", "eventId", request.EventID)
			_ = d.Nack(false, false)
			return
		case time.Since(request.OccurredAt) > b.cfg.ScreeningMaxAge:
			log.Warn("dropping stale screening request; the bank already refused it",
				"eventId", request.EventID, "age", time.Since(request.OccurredAt).Round(time.Millisecond))
			_ = d.Nack(false, false)
			return
		}

		started := time.Now()
		decision, err := b.svc.Screen(hctx, request)
		if err != nil {
			log.Error("screening failed; the bank will refuse the movement on timeout",
				"eventId", request.EventID, "correlationId", request.CorrelationID, "error", err)
			_ = d.Nack(false, false)
			return
		}
		b.metrics.ScreeningSeconds.Observe(time.Since(started).Seconds())
		b.metrics.Screenings.WithLabelValues(decision.Decision).Inc()
		b.metrics.ScreeningScore.Observe(float64(decision.Score))

		reply, err := events.New(events.ScreeningDecided, decision, &request)
		if err == nil {
			var body []byte
			if body, err = json.Marshal(reply); err == nil {
				replyMu.Lock()
				err = replies.PublishWithContext(hctx, "", d.ReplyTo, false, false, amqp.Publishing{
					ContentType:   "application/json",
					CorrelationId: d.CorrelationId,
					MessageId:     reply.EventID.String(),
					Type:          reply.EventType,
					Timestamp:     reply.OccurredAt,
					Body:          body,
				})
				replyMu.Unlock()
			}
		}
		if err != nil {
			// The decision is stored; a redelivery would get the same answer, but the
			// bank has a single timeout window, so do not requeue.
			log.Error("could not send screening reply", "eventId", request.EventID, "error", err)
			_ = d.Nack(false, false)
			return
		}
		_ = d.Ack(false)
	})
}
