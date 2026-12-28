package pubsub

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	luxlog "lux.network/log"

	"hanzo.ai/backoff"
	"hanzo.ai/pubsub/server"
)

// A member explicitly listed at its advertised address returns with the same
// identity and store after a rolling restart. Removing that member disables
// JetStream on it. Only disposable brokers (a new name on each replacement)
// should surrender their meta seat during shutdown.
func listedPeer(opts *server.Options) bool {
	if opts.Cluster.Advertise == "" {
		return false
	}
	for _, route := range opts.Routes {
		if route != nil && route.Host == opts.Cluster.Advertise {
			return true
		}
	}
	return false
}

// seatTimeout bounds giving the seat up. A group without quorum cannot agree,
// and the broker stops anyway.
const seatTimeout = 10 * time.Second

// seatLogin adds the system account login this broker removes itself with. It is
// random, never leaves the process and is refused on any network connection. A
// config whose only login is a single user, a token or an operator gets none:
// adding a user there would replace that login.
func seatLogin(opts *server.Options) (*server.User, error) {
	if opts.NoSystemAccount || opts.Username != "" || opts.Authorization != "" || len(opts.TrustedOperators) > 0 {
		return nil, errors.New("the bus config leaves no room for a system account login")
	}
	name := cmp.Or(opts.SystemAccount, server.DEFAULT_SYSTEM_ACCOUNT)
	var account *server.Account
	for _, a := range opts.Accounts {
		if a.Name == name {
			account = a
		}
	}
	if account == nil {
		account = server.NewAccount(name)
		opts.Accounts = append(opts.Accounts, account)
	}
	opts.SystemAccount = name
	login := &server.User{
		Username:               "seat-" + rand.Text(),
		Password:               rand.Text(),
		Account:                account,
		AllowedConnectionTypes: map[string]struct{}{"IN_PROCESS": {}},
	}
	opts.Users = append(opts.Users, login)
	return login, nil
}

// leave removes this broker's seat from the meta group. It does nothing for a
// broker that shares no group.
func (b *embeddedBroker) leave(ctx context.Context, log luxlog.Logger) {
	ns := b.natsSrv
	if ns == nil || b.login == nil || !ns.JetStreamIsClustered() {
		return
	}
	if info, err := ns.Jsz(nil); err != nil || info.Meta == nil || info.Meta.Size < 2 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, seatTimeout)
	defer cancel()
	nc, err := nats.Connect("", nats.InProcessServer(ns), nats.UserInfo(b.login.Username, b.login.Password))
	if err != nil {
		log.Error("pubsub keeps its seat: no system connection", "err", err)
		return
	}
	defer nc.Close()

	// Each attempt is one request. An election or another broker leaving makes
	// the group refuse or not answer for a moment.
	pace := backoff.Policy{Initial: 100 * time.Millisecond, Max: time.Second, Jitter: 0.25}
	err = backoff.Do(ctx, pace, func(int) error {
		// The leader cannot see its own removal through: it hands over first.
		if ns.JetStreamIsLeader() {
			if err := ask(ctx, nc, server.JSApiLeaderStepDown, nil); err != nil {
				return err
			}
			return errors.New("still the meta leader")
		}
		return ask(ctx, nc, server.JSApiRemoveServer, server.JSApiMetaServerRemoveRequest{Server: ns.Name()})
	})
	if err != nil {
		log.Error("pubsub keeps its seat in the meta group", "server_name", ns.Name(), "err", err)
		return
	}
	log.Info("pubsub gave up its seat in the meta group", "server_name", ns.Name())
}

// ask makes one JetStream system request. A server that is already not a member
// has nothing left to be removed.
func ask(ctx context.Context, nc *nats.Conn, subject string, request any) error {
	var body []byte
	if request != nil {
		var err error
		if body, err = json.Marshal(request); err != nil {
			return backoff.Permanent(err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, subject, body)
	if err != nil {
		return fmt.Errorf("%s: %w", subject, err)
	}
	var reply server.ApiResponse
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return fmt.Errorf("%s: %w", subject, err)
	}
	if e := reply.Error; e != nil && e.ErrCode != uint16(server.JSClusterServerNotMemberErr) {
		return fmt.Errorf("%s: %s", subject, e.Description)
	}
	return nil
}
