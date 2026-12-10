package messaging

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
)

// relayOutbox sends committed outbox events with publisher confirms and mandatory
// routing, and marks sent only what the broker acked and did not return. Rows are
// claimed with FOR UPDATE SKIP LOCKED, so several replicas never send the same row at
// once; delivery is at least once and consumers deduplicate by eventId.
func (b *Broker) relayOutbox(ctx context.Context, conn *amqp.Connection) error {
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open outbox channel: %w", err)
	}
	defer func() { _ = ch.Close() }()
	if err := ch.Confirm(false); err != nil {
		return fmt.Errorf("enable publisher confirms: %w", err)
	}
	returns := ch.NotifyReturn(make(chan amqp.Return, b.cfg.Outbox.BatchSize))
	chClosed := ch.NotifyClose(make(chan *amqp.Error, 1))

	cfg := b.cfg.Outbox
	delay := cfg.PollInterval
	nextPurge := time.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-chClosed:
			return closeError("outbox channel", err)
		case <-time.After(delay):
		}

		var batchErr error
		for {
			var sent int
			sent, batchErr = b.relayBatch(ctx, ch, returns)
			if batchErr != nil || sent < cfg.BatchSize || ctx.Err() != nil {
				break
			}
		}
		if batchErr != nil {
			delay = min(delay*2, cfg.MaxBackoff)
			b.log.Warn("outbox relay failed", "error", batchErr, "retryIn", delay)
			continue
		}
		delay = cfg.PollInterval

		if time.Now().After(nextPurge) {
			nextPurge = time.Now().Add(time.Hour)
			if n, err := b.store.Q().PurgeDelivered(ctx, cfg.Retention); err != nil {
				b.log.Warn("outbox purge failed", "error", err)
			} else if n > 0 {
				b.log.Info("purged delivered outbox events and processed-event ids", "rows", n)
			}
		}
	}
}

// relayBatch claims, sends and marks one batch, returning how many were delivered. It
// returns an error (after committing the bookkeeping) when any event was not delivered.
func (b *Broker) relayBatch(ctx context.Context, ch *amqp.Channel, returns <-chan amqp.Return) (int, error) {
	drain(returns) // returns of an earlier, timed-out batch

	var delivered int
	var failure error
	err := b.store.InTx(ctx, func(q *postgres.Queries) error {
		rows, err := q.ClaimOutbox(ctx, b.cfg.Outbox.BatchSize)
		if err != nil || len(rows) == 0 {
			return err
		}

		problems := make(map[uuid.UUID]string, len(rows))
		confirms := make([]*amqp.DeferredConfirmation, len(rows))
		for i, row := range rows {
			confirms[i], err = ch.PublishWithDeferredConfirmWithContext(ctx, row.Exchange, row.RoutingKey, true, false,
				amqp.Publishing{
					ContentType:  "application/json",
					DeliveryMode: amqp.Persistent,
					MessageId:    row.ID.String(),
					Type:         row.EventType,
					Body:         row.Payload,
				})
			if err != nil {
				// The channel is unusable: nothing in this batch is known to be delivered.
				for _, r := range rows {
					problems[r.ID] = "publish failed: " + err.Error()
				}
				break
			}
		}

		if len(problems) == 0 {
			waitCtx, cancel := context.WithTimeout(ctx, b.cfg.Outbox.ConfirmTimeout)
			for i, dc := range confirms {
				acked, err := dc.WaitContext(waitCtx)
				switch {
				case err != nil:
					problems[rows[i].ID] = "no publisher confirm within the timeout"
				case !acked:
					problems[rows[i].ID] = "broker nacked the message"
				}
			}
			cancel()
			// A mandatory message the broker cannot route is returned before it is acked.
			for _, r := range drain(returns) {
				if id, err := uuid.Parse(r.MessageId); err == nil {
					problems[id] = fmt.Sprintf("unroutable, returned by the broker: %d %s (exchange=%s, routingKey=%s)",
						r.ReplyCode, r.ReplyText, r.Exchange, r.RoutingKey)
				}
			}
		}

		sent := make([]uuid.UUID, 0, len(rows))
		for _, row := range rows {
			if problem, failed := problems[row.ID]; failed {
				if err := q.MarkOutboxFailed(ctx, row.ID, problem); err != nil {
					return err
				}
				continue
			}
			sent = append(sent, row.ID)
		}
		if len(sent) > 0 {
			if err := q.MarkOutboxSent(ctx, sent); err != nil {
				return err
			}
		}
		delivered = len(sent)
		b.metrics.OutboxPublished.Add(float64(len(sent)))
		b.metrics.OutboxFailed.Add(float64(len(problems)))
		if len(problems) > 0 {
			for _, p := range problems {
				failure = fmt.Errorf("%d of %d outbox events not delivered, first: %s", len(problems), len(rows), p)
				break
			}
		}
		return nil
	})
	return delivered, errors.Join(err, failure)
}

func drain(returns <-chan amqp.Return) []amqp.Return {
	var out []amqp.Return
	for {
		select {
		case r := <-returns:
			out = append(out, r)
		default:
			return out
		}
	}
}
