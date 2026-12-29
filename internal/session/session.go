// Package session keeps the host's existing import path for the SDK's local
// session protocol. Both sides must share context keys, errors, and one host
// connection per child process. All protocol code and tests live in sdk/session.
package session

import (
	"context"
	"time"

	"hanzo.ai/cloud/sdk/session"
)

type (
	Caller     = session.Caller
	Config     = session.Config
	Conn       = session.Conn
	Cred       = session.Cred
	Handler    = session.Handler
	Peer       = session.Peer
	Ref        = session.Ref
	RefTable   = session.RefTable
	Refs       = session.Refs
	ResetError = session.ResetError
	Server     = session.Server
	Stream     = session.Stream
)

const (
	DefaultWindow     = session.DefaultWindow
	DefaultMaxMessage = session.DefaultMaxMessage
	DialTimeout       = session.DialTimeout
	SocketName        = session.SocketName
)

var (
	ErrClosed  = session.ErrClosed
	ErrLost    = session.ErrLost
	ErrNoChild = session.ErrNoChild
)

func Dial(path string) *Conn                                     { return session.Dial(path) }
func DialRuntime() (*Conn, error)                                { return session.DialRuntime() }
func Host() (*Conn, error)                                       { return session.Host() }
func NewServer(cfg Config) *Server                               { return session.NewServer(cfg) }
func NewRefTable() *RefTable                                     { return session.NewRefTable() }
func NewRefTableClock(now func() time.Time) *RefTable            { return session.NewRefTableClock(now) }
func WithRef(ctx context.Context, r Ref) context.Context         { return session.WithRef(ctx, r) }
func RefOf(ctx context.Context) Ref                              { return session.RefOf(ctx) }
func AsSystem(ctx context.Context, grant string) context.Context { return session.AsSystem(ctx, grant) }
func GrantOf(ctx context.Context) string                         { return session.GrantOf(ctx) }
func Detach(ctx context.Context) context.Context                 { return session.Detach(ctx) }
