package mq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"disk/internal/concurrency"
	"disk/internal/observability"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/redis/go-redis/v9"
)

const (
	StorageCleanupExchange   = "disk.storage.cleanup.exchange"
	StorageCleanupQueue      = "disk.storage.cleanup.queue"
	StorageCleanupRoutingKey = "storage.cleanup"

	StorageCleanupDLX           = "disk.storage.cleanup.dlx"
	StorageCleanupDLQ           = "disk.storage.cleanup.dlq"
	StorageCleanupDLQRoutingKey = "storage.cleanup.dlq"

	HeaderDLQReplayCount = "x-dlq-replay-count"
	MaxDLQReplayAttempts = 5
	confirmTimeout       = 5 * time.Second
	idempotencyTTL       = 24 * time.Hour
	dlqReplayLockKey     = "disk:job:lock:dlq_replay"
)

// StorageCleanupMessage 与 disk-java 的 StorageCleanupMessage JSON 结构保持完全兼容。
type StorageCleanupMessage struct {
	EventID    string `json:"event_id"`
	StorageKey string `json:"storage_key"`
	Reason     string `json:"reason"`
}

// UnmarshalJSON also accepts existing messages written by the Java publisher.
func (m *StorageCleanupMessage) UnmarshalJSON(data []byte) error {
	type wire StorageCleanupMessage
	var v struct {
		wire
		ID  string `json:"eventId"`
		Key string `json:"storageKey"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if v.EventID == "" {
		v.EventID = v.ID
	}
	if v.StorageKey == "" {
		v.StorageKey = v.Key
	}
	if v.EventID == "" || v.StorageKey == "" || (v.ID != "" && v.EventID != v.ID) || (v.Key != "" && v.StorageKey != v.Key) {
		return errors.New("invalid cleanup message")
	}
	*m = StorageCleanupMessage(v.wire)
	return nil
}

// RabbitClient 封装 RabbitMQ 拓扑声明、Publisher Confirm 可靠投递、幂等消费与 DLQ 手动 Ack 重放。
type RabbitClient struct {
	conn     *amqp.Connection
	pubCh    *amqp.Channel
	pubMu    sync.Mutex
	confirms <-chan amqp.Confirmation
	returns  <-chan amqp.Return
	redis    redis.UniversalClient
	lock     *concurrency.DistributedLock
	metrics  *observability.DiskMetrics
}

func NewRabbitClient(amqpURL string, redisClient redis.UniversalClient, metrics *observability.DiskMetrics) (*RabbitClient, error) {
	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		return nil, fmt.Errorf("dial rabbitmq: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("open rabbitmq publish channel: %w", err)
	}
	if err := declareTopology(ch); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		_ = ch.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("enable publisher confirms: %w", err)
	}
	normalizedRedis := concurrency.NormalizeRedisClient(redisClient)
	return &RabbitClient{
		conn:     conn,
		pubCh:    ch,
		confirms: ch.NotifyPublish(make(chan amqp.Confirmation, 16)),
		returns:  ch.NotifyReturn(make(chan amqp.Return, 16)),
		redis:    normalizedRedis,
		lock:     concurrency.NewDistributedLock(normalizedRedis),
		metrics:  metrics,
	}, nil
}

func declareTopology(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(StorageCleanupDLX, "direct", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare dlx: %w", err)
	}
	if _, err := ch.QueueDeclare(StorageCleanupDLQ, true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare dlq: %w", err)
	}
	if err := ch.QueueBind(StorageCleanupDLQ, StorageCleanupDLQRoutingKey, StorageCleanupDLX, false, nil); err != nil {
		return fmt.Errorf("bind dlq: %w", err)
	}

	if err := ch.ExchangeDeclare(StorageCleanupExchange, "direct", true, false, false, false, nil); err != nil {
		return fmt.Errorf("declare cleanup exchange: %w", err)
	}
	args := amqp.Table{
		"x-dead-letter-exchange":    StorageCleanupDLX,
		"x-dead-letter-routing-key": StorageCleanupDLQRoutingKey,
	}
	if _, err := ch.QueueDeclare(StorageCleanupQueue, true, false, false, false, args); err != nil {
		return fmt.Errorf("declare cleanup queue: %w", err)
	}
	if err := ch.QueueBind(StorageCleanupQueue, StorageCleanupRoutingKey, StorageCleanupExchange, false, nil); err != nil {
		return fmt.Errorf("bind cleanup queue: %w", err)
	}
	return nil
}

// PublishStorageCleanup 开启 mandatory + Publisher Confirm，确保 Broker 确认落盘后才返回成功。
func (c *RabbitClient) PublishStorageCleanup(ctx context.Context, msg StorageCleanupMessage) error {
	return c.publishWithHeaders(ctx, msg, nil)
}

func (c *RabbitClient) publishWithHeaders(ctx context.Context, msg StorageCleanupMessage, headers amqp.Table) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.pubMu.Lock()
	defer c.pubMu.Unlock()

	pubCtx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	if err := c.pubCh.PublishWithContext(pubCtx,
		StorageCleanupExchange,
		StorageCleanupRoutingKey,
		true,  // mandatory
		false, // immediate
		amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			MessageId:    msg.EventID,
			Headers:      headers,
			Body:         body,
		},
	); err != nil {
		return fmt.Errorf("publish storage cleanup: %w", err)
	}

	select {
	case ret := <-c.returns:
		return fmt.Errorf("storage cleanup message returned by broker: %s", ret.ReplyText)
	case conf, ok := <-c.confirms:
		if !ok {
			return errors.New("rabbitmq confirm channel closed")
		}
		if !conf.Ack {
			return errors.New("rabbitmq broker nacked storage cleanup message")
		}
		return nil
	case <-pubCtx.Done():
		return fmt.Errorf("wait broker confirm timeout: %w", pubCtx.Err())
	}
}

// RunConsumer 启动异步清理消费者：基于 Redis 幂等键防重放，失败 Nack(requeue=false) 进入 DLQ。
func (c *RabbitClient) RunConsumer(ctx context.Context, deleteFn func(ctx context.Context, storageKey string) error) error {
	ch, err := c.conn.Channel()
	if err != nil {
		return fmt.Errorf("open consumer channel: %w", err)
	}
	defer func() { _ = ch.Close() }()

	if err := ch.Qos(16, 0, false); err != nil {
		return fmt.Errorf("set consumer qos: %w", err)
	}
	deliveries, err := ch.Consume(StorageCleanupQueue, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume cleanup queue: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case d, ok := <-deliveries:
			if !ok {
				return nil
			}
			var msg StorageCleanupMessage
			if err := json.Unmarshal(d.Body, &msg); err != nil || msg.StorageKey == "" {
				_ = d.Nack(false, false)
				continue
			}
			// Redis 幂等检查：避免重复消费
			if c.redis != nil && msg.EventID != "" {
				idemKey := "disk:mq:cleanup:done:" + msg.EventID
				exists, _ := c.redis.Exists(ctx, idemKey).Result()
				if exists > 0 {
					_ = d.Ack(false)
					continue
				}
			}
			if err := deleteFn(ctx, msg.StorageKey); err != nil {
				// 失败不重回主队列，路由到 DLQ 由重放任务按上限退避自愈
				_ = d.Nack(false, false)
				continue
			}
			if c.redis != nil && msg.EventID != "" {
				_ = c.redis.Set(ctx, "disk:mq:cleanup:done:"+msg.EventID, "1", idempotencyTTL).Err()
			}
			_ = d.Ack(false)
		}
	}
}

// ReplayDLQ 定时拉取 DLQ 死信消息，通过分布式锁防并发重放，手动 Ack + Publisher Confirm 闭环防丢消息。
func (c *RabbitClient) ReplayDLQ(ctx context.Context, batchLimit int) (int, error) {
	if batchLimit <= 0 {
		batchLimit = 50
	}
	token, acquired, err := c.lock.TryLock(ctx, dlqReplayLockKey, 2*time.Minute)
	if err != nil || !acquired {
		return 0, err
	}
	defer func() { _ = c.lock.Unlock(context.WithoutCancel(ctx), dlqReplayLockKey, token) }()

	ch, err := c.conn.Channel()
	if err != nil {
		return 0, err
	}
	defer func() { _ = ch.Close() }()

	replayed := 0
	for range batchLimit {
		d, ok, err := ch.Get(StorageCleanupDLQ, false)
		if err != nil {
			return replayed, err
		}
		if !ok {
			break
		}
		count := extractReplayCount(d.Headers)
		if count >= MaxDLQReplayAttempts {
			c.metrics.RecordDLQReplay("exhausted")
			_ = d.Ack(false)
			continue
		}
		var msg StorageCleanupMessage
		if err := json.Unmarshal(d.Body, &msg); err != nil || msg.StorageKey == "" {
			_ = d.Ack(false)
			continue
		}
		headers := amqp.Table{HeaderDLQReplayCount: int32(count + 1)}
		if err := c.publishWithHeaders(ctx, msg, headers); err != nil {
			c.metrics.RecordDLQReplay("publish_failed")
			_ = d.Nack(false, true)
			return replayed, err
		}
		c.metrics.RecordDLQReplay("replayed")
		_ = d.Ack(false)
		replayed++
	}
	return replayed, nil
}

func extractReplayCount(headers amqp.Table) int {
	if headers == nil {
		return 0
	}
	switch v := headers[HeaderDLQReplayCount].(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	default:
		return 0
	}
}

func (c *RabbitClient) Close() error {
	if c == nil {
		return nil
	}
	var errs []error
	if c.pubCh != nil {
		errs = append(errs, c.pubCh.Close())
	}
	if c.conn != nil {
		errs = append(errs, c.conn.Close())
	}
	return errors.Join(errs...)
}
