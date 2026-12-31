// Package pubsub describes the app-facing streaming bus. Deployments register
// their transport at boot. A missing transport never acknowledges a publish.
package pubsub

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/bus"
)

// Config holds pubsub client dial options.
type Config struct {
	URL             string
	Name            string
	Token           string
	User            string
	Password        string
	ReconnectWait   time.Duration
	MaxReconnects   int
	EnableJetStream bool
}

// Driver keeps concrete broker handles outside the public SDK.
type Driver interface {
	Publish(context.Context, string, []byte) error
	PublishJSON(context.Context, string, any) error
	Subscribe(string, func(*Message)) (*Subscription, error)
	EnsureStream(context.Context, *StreamConfig) error
	PublishToStream(context.Context, string, []byte) (*PubAck, error)
	PublishJSONToStream(context.Context, string, any) (*PubAck, error)
	CreateConsumer(context.Context, string, *ConsumerConfig) (any, error)
	ConsumeMessages(context.Context, string, string, func(*StreamMessage) error) error
	Close() error
}

// Client delegates to a registered driver. Apps needing broker-specific
// stream management use their concrete product client directly.
type Client struct{ Driver }

type Connector func(context.Context, *Config) (Driver, error)

var connector atomic.Pointer[Connector]

// Register installs the host's broker connector.
func Register(connect Connector) { connector.Store(&connect) }

func Connect(ctx context.Context, cfg *Config) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("pubsub: nil config")
	}
	if err := bus.ValidateURL(cfg.URL); err != nil {
		return nil, err
	}
	dial := connector.Load()
	if dial == nil || *dial == nil {
		return nil, bus.ErrNoDriver
	}
	driver, err := (*dial)(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if driver == nil {
		return nil, bus.ErrNoDriver
	}
	return &Client{Driver: driver}, nil
}

// Message represents a received core pubsub message.
type Message struct {
	Subject string
	Reply   string
	Data    []byte
}

// Subscription wraps a core pubsub subscription.
type Subscription struct {
	sub bus.Subscription
}

func NewSubscription(sub bus.Subscription) *Subscription { return &Subscription{sub: sub} }

// Unsubscribe removes the subscription.
func (s *Subscription) Unsubscribe() error { return s.sub.Unsubscribe() }

// StreamConfig configures a JetStream stream.
type StreamConfig struct {
	Name        string
	Description string
	Subjects    []string
	Retention   RetentionPolicy
	MaxAge      time.Duration
	MaxBytes    int64
	MaxMsgs     int64
	Storage     StorageType
	Replicas    int
}

// RetentionPolicy defines message retention.
type RetentionPolicy int

const (
	RetentionLimits    RetentionPolicy = 0
	RetentionInterest  RetentionPolicy = 1
	RetentionWorkQueue RetentionPolicy = 2
)

// StorageType defines storage backend.
type StorageType int

const (
	StorageFile   StorageType = 0
	StorageMemory StorageType = 1
)

// ConsumerConfig configures a JetStream consumer.
type ConsumerConfig struct {
	Name          string
	Durable       string
	Description   string
	FilterSubject string
	DeliverPolicy DeliverPolicy
	AckPolicy     AckPolicy
	AckWait       time.Duration
	MaxDeliver    int
	MaxAckPending int
}

// DeliverPolicy defines message delivery policy.
type DeliverPolicy int

const (
	DeliverAll DeliverPolicy = iota
	DeliverNew
)

// AckPolicy defines acknowledgment policy.
type AckPolicy int

const (
	AckExplicit AckPolicy = 0
	AckNone     AckPolicy = 1
	AckAll      AckPolicy = 2
)

// PubAck represents a publish acknowledgment.
type PubAck struct {
	Stream   string
	Sequence uint64
	Domain   string
}

// StreamMessage represents a message from a JetStream stream.
type StreamMessage struct {
	Subject  string
	Data     []byte
	Headers  map[string][]string
	Metadata *MessageMetadata
}

// MessageMetadata contains JetStream message metadata.
type MessageMetadata struct {
	Sequence   uint64
	Timestamp  time.Time
	NumPending uint64
}
