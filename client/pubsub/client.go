// Package pubsub provides the canonical JetStream-capable pubsub client for
// cloud apps. Every connection flows through bus.TLSConfig (Pure-PQ TLS 1.3)
// and bus.PrepareZT (hanzo.ai/cloud/sdk/zt fabric dialer for *.zt / zt:// URLs).
package pubsub

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"hanzo.ai/cloud/sdk/bus"
	api "hanzo.ai/cloud/sdk/bus/pubsub"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

type Config = api.Config
type Message = api.Message
type Subscription = api.Subscription
type StreamConfig = api.StreamConfig
type RetentionPolicy = api.RetentionPolicy
type StorageType = api.StorageType
type ConsumerConfig = api.ConsumerConfig
type DeliverPolicy = api.DeliverPolicy
type AckPolicy = api.AckPolicy
type PubAck = api.PubAck
type StreamMessage = api.StreamMessage
type MessageMetadata = api.MessageMetadata

const (
	RetentionLimits    = api.RetentionLimits
	RetentionInterest  = api.RetentionInterest
	RetentionWorkQueue = api.RetentionWorkQueue
	StorageFile        = api.StorageFile
	StorageMemory      = api.StorageMemory
	DeliverAll         = api.DeliverAll
	DeliverNew         = api.DeliverNew
	AckExplicit        = api.AckExplicit
	AckNone            = api.AckNone
	AckAll             = api.AckAll
)

// Client wraps a connected pubsub-go client and optional JetStream context.
type Client struct {
	config *Config
	conn   *nats.Conn
	js     jetstream.JetStream
}

// Connect dials the pubsub server described by cfg, automatically attaching
// Pure-PQ TLS 1.3 and the canonical sdk/zt custom dialer for *.zt / zt:// URLs.
func Connect(_ context.Context, cfg *Config) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("pubsub: nil config")
	}
	c := *cfg
	if c.ReconnectWait == 0 {
		c.ReconnectWait = 2 * time.Second
	}
	if c.MaxReconnects == 0 {
		c.MaxReconnects = 60
	}
	if c.Name == "" {
		c.Name = "cloud"
	}

	opts := []nats.Option{
		nats.Name(c.Name),
		nats.ReconnectWait(c.ReconnectWait),
		nats.MaxReconnects(c.MaxReconnects),
	}
	if c.Token != "" {
		opts = append(opts, nats.Token(c.Token))
	}
	if c.User != "" && c.Password != "" {
		opts = append(opts, nats.UserInfo(c.User, c.Password))
	}

	tlsCfg, err := bus.TLSConfig(c.URL)
	if err != nil {
		return nil, fmt.Errorf("pubsub pq-tls: %w", err)
	}
	if tlsCfg != nil {
		opts = append(opts, nats.Secure(tlsCfg))
	}
	dialURL, ztDialer := cloudzt.PreparePubSubURL(c.URL, tlsCfg)
	if ztDialer != nil {
		opts = append(opts, nats.SetCustomDialer(ztDialer), nats.SkipHostLookup())
	}

	conn, err := nats.Connect(dialURL, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to pubsub: %w", err)
	}

	client := &Client{
		config: &c,
		conn:   conn,
	}
	if c.EnableJetStream {
		js, err := jetstream.New(conn)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("failed to create jetstream context: %w", err)
		}
		client.js = js
	}
	return client, nil
}

// Publish publishes a core pubsub message to subject.
func (c *Client) Publish(_ context.Context, subject string, data []byte) error {
	if err := c.conn.Publish(subject, data); err != nil {
		return fmt.Errorf("failed to publish: %w", err)
	}
	return nil
}

// PublishJSON marshals v and publishes it to subject.
func (c *Client) PublishJSON(ctx context.Context, subject string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("failed to marshal json: %w", err)
	}
	return c.Publish(ctx, subject, data)
}

// Subscribe subscribes to a core subject.
func (c *Client) Subscribe(subject string, handler func(*Message)) (*Subscription, error) {
	sub, err := c.conn.Subscribe(subject, func(msg *nats.Msg) {
		handler(&Message{
			Subject: msg.Subject,
			Reply:   msg.Reply,
			Data:    msg.Data,
		})
	})
	if err != nil {
		return nil, fmt.Errorf("failed to subscribe: %w", err)
	}
	return api.NewSubscription(sub), nil
}

// EnsureStream creates a JetStream stream if it does not already exist.
func (c *Client) EnsureStream(ctx context.Context, cfg *StreamConfig) error {
	if c.js == nil {
		return fmt.Errorf("jetstream not enabled")
	}
	if _, err := c.js.Stream(ctx, cfg.Name); err == nil {
		return nil
	}
	if _, err := c.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:        cfg.Name,
		Description: cfg.Description,
		Subjects:    cfg.Subjects,
		Retention:   jetstream.RetentionPolicy(cfg.Retention),
		MaxAge:      cfg.MaxAge,
		MaxBytes:    cfg.MaxBytes,
		MaxMsgs:     cfg.MaxMsgs,
		Storage:     jetstream.StorageType(cfg.Storage),
		Replicas:    cfg.Replicas,
	}); err != nil {
		return fmt.Errorf("failed to create stream: %w", err)
	}
	return nil
}

// PublishToStream publishes a message durably to JetStream.
func (c *Client) PublishToStream(ctx context.Context, subject string, data []byte) (*PubAck, error) {
	if c.js == nil {
		return nil, fmt.Errorf("jetstream not enabled")
	}
	ack, err := c.js.Publish(ctx, subject, data)
	if err != nil {
		return nil, fmt.Errorf("failed to publish to stream: %w", err)
	}
	return &PubAck{
		Stream:   ack.Stream,
		Sequence: ack.Sequence,
		Domain:   ack.Domain,
	}, nil
}

// PublishJSONToStream marshals v and publishes it durably to JetStream.
func (c *Client) PublishJSONToStream(ctx context.Context, subject string, v any) (*PubAck, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal json: %w", err)
	}
	return c.PublishToStream(ctx, subject, data)
}

// CreateConsumer creates or updates a durable JetStream consumer.
func (c *Client) CreateConsumer(ctx context.Context, stream string, cfg *ConsumerConfig) (jetstream.Consumer, error) {
	if c.js == nil {
		return nil, fmt.Errorf("jetstream not enabled")
	}
	jsCfg := jetstream.ConsumerConfig{
		Name:          cfg.Name,
		Durable:       cfg.Durable,
		Description:   cfg.Description,
		FilterSubject: cfg.FilterSubject,
		AckPolicy:     jetstream.AckPolicy(cfg.AckPolicy),
		AckWait:       cfg.AckWait,
		MaxDeliver:    cfg.MaxDeliver,
		MaxAckPending: cfg.MaxAckPending,
	}
	switch cfg.DeliverPolicy {
	case DeliverAll:
		jsCfg.DeliverPolicy = jetstream.DeliverAllPolicy
	case DeliverNew:
		jsCfg.DeliverPolicy = jetstream.DeliverNewPolicy
	}
	consumer, err := c.js.CreateOrUpdateConsumer(ctx, stream, jsCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create consumer: %w", err)
	}
	return consumer, nil
}

// ConsumeMessages consumes messages from a durable consumer until ctx ends.
func (c *Client) ConsumeMessages(ctx context.Context, stream, consumer string, handler func(*StreamMessage) error) error {
	if c.js == nil {
		return fmt.Errorf("jetstream not enabled")
	}
	cons, err := c.js.Consumer(ctx, stream, consumer)
	if err != nil {
		return fmt.Errorf("failed to get consumer: %w", err)
	}
	cc, err := cons.Consume(func(msg jetstream.Msg) {
		sm := &StreamMessage{
			Subject: msg.Subject(),
			Data:    msg.Data(),
			Headers: msg.Headers(),
		}
		if meta, _ := msg.Metadata(); meta != nil {
			sm.Metadata = &MessageMetadata{
				Sequence:   meta.Sequence.Stream,
				Timestamp:  meta.Timestamp,
				NumPending: meta.NumPending,
			}
		}
		if err := handler(sm); err != nil {
			_ = msg.Nak()
		} else {
			_ = msg.Ack()
		}
	})
	if err != nil {
		return fmt.Errorf("failed to consume: %w", err)
	}
	<-ctx.Done()
	cc.Stop()
	return nil
}

// Close closes the underlying pubsub connection.
func (c *Client) Close() error {
	if c.conn != nil {
		c.conn.Close()
	}
	return nil
}

// Conn returns the underlying pubsub-go connection.
func (c *Client) Conn() *nats.Conn { return c.conn }

// JetStream returns the JetStream handle.
func (c *Client) JetStream() jetstream.JetStream { return c.js }

// Open adapts the native client to the SDK's driver-neutral operations.
func Open(ctx context.Context, cfg *Config) (api.Driver, error) {
	c, err := Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return driver{c}, nil
}

type driver struct{ *Client }

func (d driver) CreateConsumer(ctx context.Context, stream string, cfg *ConsumerConfig) (any, error) {
	return d.Client.CreateConsumer(ctx, stream, cfg)
}
