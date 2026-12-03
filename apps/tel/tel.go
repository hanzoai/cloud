package tel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hanzoai/cloud/sdk"
	"github.com/hanzoai/cloud/sdk/once"
	"github.com/hanzoai/cloud/sdk/principal"
	"github.com/zap-proto/zip"
)

type state struct {
	store      *Store
	carrier    Carrier
	assistants Assistants
	// live says the carrier is the real one and therefore that its acts cost
	// money. The stub buys nothing, so it is never gated and never billed.
	live bool
}

var mounted *cloud.Service[state]

// Mount wires the telecom surface onto app per HIP-0106.
func Use(app cloud.Router, deps cloud.Deps) error {
	if app == nil {
		return errors.New("tel: nil app")
	}
	if cloud.DataDir() == "" {
		return fmt.Errorf("tel.Use:  empty DataDir")
	}
	store, err := openStore(cloud.DataDir(), deps.MasterKey)
	if err != nil {
		return fmt.Errorf("tel.Use:  open store: %w", err)
	}

	// Configured, or the stub. A deployment with no carrier credential still
	// serves the whole surface against the stub rather than failing to start —
	// which is what makes the app runnable in a sandbox and in the suite.
	carrier := carrierFromEnv()
	live := carrier != nil
	if carrier == nil {
		carrier = newStub()
	}

	b := cloud.NewBase(deps, "tel")
	s := &cloud.Service[state]{Base: b, State: state{
		store: store, carrier: carrier, assistants: assistantsFromEnv(), live: live,
	}}
	mounted = s

	routes(app, s)

	b.Log.Info("tel mounted", "brand", cloud.Brand(), "carrier", live)
	return nil
}

// Shutdown releases the store.
func Shutdown() error {
	if mounted == nil {
		return nil
	}
	return mounted.State.store.Close()
}

//go:generate go run github.com/zap-proto/zip/cmd/zipdoc

func routes(app cloud.Router, s *cloud.Service[state]) {
	o := ops{s: s}

	g := app.Group("/v1/tel")
	g.Get("/summary", o.summary)

	g.Get("/numbers/available", o.searchNumbers)
	g.Get("/numbers", o.listNumbers)
	g.Post("/numbers", o.buyNumber, zip.WithStatus(http.StatusCreated))
	g.Delete("/numbers/:id", o.releaseNumber)

	g.Get("/calls", o.listCalls)
	g.Post("/calls", o.placeCall, zip.WithStatus(http.StatusCreated))
	g.Delete("/calls/:id", o.hangup)

	g.Get("/messages", o.listMessages)
	g.Post("/messages", o.sendMessage, zip.WithStatus(http.StatusCreated))
}

type ops struct{ s *cloud.Service[state] }

type idInput struct {
	ID string `path:"id"`
}

// searchInput narrows a number search. Country is required: numbering is
// national, and a search without one is a question no carrier can answer.
type searchInput struct {
	Country string `query:"country"`
	Area    string `query:"area"`
	Type    string `query:"type"`
	Limit   int    `query:"limit"`
}

type numberList struct {
	// Data is the numbers, and which numbers depends on the route: a search answers
	// what the carrier has available, a list answers what this org already holds.
	Data []Number `json:"data"`
}

// searchNumbers asks the carrier what is available to buy. Nothing is recorded —
// a search is not a holding, and treating it as one is how inventory leaks.
func (o ops) searchNumbers(ctx context.Context, in *searchInput) (*numberList, error) {
	if _, err := principal.Acting(ctx); err != nil {
		return nil, err
	}
	if in.Country == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "country is required")
	}
	found, err := o.s.State.carrier.Search(ctx, NumberQuery{
		Country: in.Country, Area: in.Area, Type: in.Type, Limit: in.Limit,
	})
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "search: %v", err)
	}
	return &numberList{Data: found}, nil
}

// Lists the phone numbers this org HOLDS — the ones it has bought and not
// released. Distinct from the availability search one path down
// (`/numbers/available`), which asks the carrier what could be bought: this
// answers only from our own store, so it is what an org owns rather than what
// it could own.
func (o ops) listNumbers(ctx context.Context, _ *cloud.Unit) (*numberList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	held, err := o.s.State.store.Numbers(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list: %v", err)
	}
	return &numberList{Data: held}, nil
}

type buyInput struct {
	// E164 is the number to buy, in E.164 (a leading + and digits), exactly as the
	// search returned it. This is the number itself, not the id from a search result.
	E164 string `json:"e164"`
}

// buyNumber provisions with the carrier FIRST and records second. The other order
// records a holding that may not exist, and a number the platform believes it owns
// but cannot use is worse than one it failed to buy.
func (o ops) buyNumber(ctx context.Context, in *buyInput) (*Number, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in.E164 == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "e164 is required")
	}
	ch, err := o.afford(ctx, number)
	if err != nil {
		return nil, cloud.Denied(err)
	}
	defer ch.Release()
	n, err := o.s.State.carrier.Buy(ctx, in.E164)
	if err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "buy: %v", err)
	}
	o.charge(ch, number)
	n.Org = org
	if err := o.s.State.store.PutNumber(ctx, n); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "record: %v", err)
	}
	return &n, nil
}

// releaseNumber checks the holding is THIS org's before it reaches the carrier.
// Without that read, an id belonging to another tenant would be released by
// whoever guessed it.
func (o ops) releaseNumber(ctx context.Context, in *idInput) (*cloud.Unit, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	held, err := o.s.State.store.Number(ctx, org, in.ID)
	if err != nil || held.ID == "" {
		return nil, zip.Errorf(http.StatusNotFound, "no such number")
	}
	if err := o.s.State.carrier.Release(ctx, in.ID); err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "release: %v", err)
	}
	if err := o.s.State.store.DeleteNumber(ctx, org, in.ID); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "record: %v", err)
	}
	return nil, nil
}

type callList struct {
	// Data is this org's own calls, newest first — what this platform placed or
	// received on its behalf, which is our record rather than the carrier's.
	Data []Call `json:"data"`
}

type callInput struct {
	// From is the number to call FROM, in E.164. It must be one this org holds.
	From string `json:"from"`
	// To is the number to call, in E.164.
	To string `json:"to"`
	// Agent hands the answered call to a Hanzo assistant by name instead of
	// connecting it to a person. Empty places an ordinary call.
	Agent string `json:"agent,omitempty"`
	// Record is a per-call flag rather than a product. Where a recording lands and
	// how long it is kept is the org's retention policy, not this call's.
	Record bool `json:"record,omitempty"`
	// Webhook is a URL the carrier posts this call's events to as it progresses.
	// Empty means the call's outcome is only visible by reading it back.
	Webhook string `json:"webhook,omitempty"`
	// ClientRef is your own reference for this call, kept as given: a short opaque
	// string of at most 128 characters, returned on the call and found again with
	// GET /v1/tel/calls?clientRef=. Optional.
	ClientRef string `json:"clientRef,omitempty"`
	// Key is the Idempotency-Key header: the same key with the same request answers
	// the call the first made and dials nothing; the same key with another request
	// is 409. A key whose first call stopped before it finished answers 409 with code
	// idempotency_key_stuck: find out whether the call was placed before sending it
	// again under a new key. At most 128 characters of UTF-8. Optional.
	Key string `json:"-" header:"Idempotency-Key"`
}

// listIn narrows a list of the org's own records to one reference.
type listIn struct {
	// ClientRef lists only the records made under this clientRef. Absent lists all.
	ClientRef string `query:"clientRef"`
}

// Lists the calls this org has placed or received, newest first. Like the
// message list beside it, these are our own records rather than the carrier's.
//
// `clientRef` lists only the calls placed under that reference, inside this org:
// one that was never placed answers an empty list, which is how a caller whose
// answer was lost learns the call was not made.
func (o ops) listCalls(ctx context.Context, in *listIn) (*callList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := once.Clean("clientRef", in.ClientRef)
	if err != nil {
		return nil, err
	}
	rows, err := o.s.State.store.Calls(ctx, org, ref)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list: %v", err)
	}
	return &callList{Data: rows}, nil
}

// placeCall dials. An `agent` names a Hanzo assistant to answer it; the call is
// refused up front when no assistant plane is configured, because a call that
// connects to silence has already cost the person who answered it.
//
// Send an Idempotency-Key to make a retry the same call: dialled once, and a
// repeat answers the first call. The same key with another request is 409. A key
// whose first call stopped before it finished answers 409 with code
// idempotency_key_stuck: find out whether the call was placed before sending it
// again under a new key. A key is at most 128 characters of UTF-8. Send a
// `clientRef` to find the call again by your own reference.
func (o ops) placeCall(ctx context.Context, in *callInput) (*Call, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in.From == "" || in.To == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "from and to are required")
	}
	ref, err := once.Clean("clientRef", in.ClientRef)
	if err != nil {
		return nil, err
	}
	key, err := once.Clean("Idempotency-Key", in.Key)
	if err != nil {
		return nil, err
	}
	if in.Agent != "" && o.s.State.assistants == nil {
		return nil, zip.Errorf(http.StatusFailedDependency, "no assistant plane is configured")
	}
	// The number must be this org's. Otherwise the caller ID is somebody else's,
	// which is the definition of spoofing and is refused at the carrier anyway —
	// better here, with a reason.
	if held, err := o.s.State.store.NumberByE164(ctx, org, in.From); err != nil || held.ID == "" {
		return nil, zip.Errorf(http.StatusForbidden, "from is not a number this org holds")
	}

	facts := once.Facts(in.From, in.To, in.Agent, fmt.Sprint(in.Record), in.Webhook, ref)
	return keyed(ctx, o, org, call, key, facts,
		func(id string) (Call, bool, error) {
			c, err := o.s.State.store.Call(ctx, org, id)
			return c, c.ID != "", err
		},
		func() (*Call, string, error) {
			ch, err := o.afford(ctx, call)
			if err != nil {
				return nil, "", cloud.Denied(err)
			}
			defer ch.Release()
			placed, err := o.s.State.carrier.Call(ctx, CallRequest{
				From: in.From, To: in.To, Agent: in.Agent, Record: in.Record, Webhook: in.Webhook,
			})
			if err != nil {
				return nil, "", zip.Errorf(http.StatusBadGateway, "call: %v", err)
			}
			o.charge(ch, call)
			placed.Org = org
			placed.ClientRef = ref
			if err := o.s.State.store.PutCall(ctx, placed); err != nil {
				return nil, placed.ID, zip.Errorf(http.StatusInternalServerError, "record: %v", err)
			}
			return &placed, placed.ID, nil
		})
}

// Ends a call this org placed. The holding is read for THIS org before the
// carrier is asked, for the reason releaseNumber gives one surface up: an id
// belonging to another tenant would otherwise be hung up by whoever guessed it.
func (o ops) hangup(ctx context.Context, in *idInput) (*cloud.Unit, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	row, err := o.s.State.store.Call(ctx, org, in.ID)
	if err != nil || row.ID == "" {
		return nil, zip.Errorf(http.StatusNotFound, "no such call")
	}
	if err := o.s.State.carrier.Hangup(ctx, in.ID); err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "hangup: %v", err)
	}
	return nil, nil
}

type messageList struct {
	// Data is this org's own messages, newest first — from our store rather than the
	// carrier's, so it is the set an audit or a bill has to agree with.
	Data []SMS `json:"data"`
}

type messageInput struct {
	// From is the number to send FROM, in E.164. It must be one this org holds and it
	// must be sms-capable.
	From string `json:"from"`
	// To is the number to send to, in E.164.
	To string `json:"to"`
	// Text is the message body. It may be empty when Media carries the message.
	Text string `json:"text"`
	// Media are URLs to attach. A message with any is an MMS to the carrier — the
	// distinction is the carrier's to make, not something the caller declares.
	Media []string `json:"media,omitempty"`
	// ClientRef is your own reference for this message, kept as given: a short
	// opaque string of at most 128 characters, returned on the message and found
	// again with GET /v1/tel/messages?clientRef=. Optional.
	ClientRef string `json:"clientRef,omitempty"`
	// Key is the Idempotency-Key header: the same key with the same message answers
	// the message the first sent and sends nothing; the same key with another
	// message is 409. A key whose first send stopped before it finished answers 409
	// with code idempotency_key_stuck: find out whether the message arrived before
	// sending it again under a new key. At most 128 characters of UTF-8. Optional.
	Key string `json:"-" header:"Idempotency-Key"`
}

// Lists the messages this org has sent or received, newest first. Records from
// our own store, not the carrier's — so it is what this platform did on the
// org's behalf, which is the set an audit or a bill has to agree with.
//
// `clientRef` lists only the messages sent under that reference, inside this org.
func (o ops) listMessages(ctx context.Context, in *listIn) (*messageList, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := once.Clean("clientRef", in.ClientRef)
	if err != nil {
		return nil, err
	}
	rows, err := o.s.State.store.Messages(ctx, org, ref)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list: %v", err)
	}
	return &messageList{Data: rows}, nil
}

// Sends a message from one of this org's own numbers.
//
// `from` must be a number the org HOLDS, checked against the store rather than
// taken on trust — a caller that could send from any number could impersonate
// one, and the carrier would deliver it. `to` is required, and the body needs
// text or media, because a message with neither is delivered as nothing and
// billed as something.
//
// Send an Idempotency-Key to make a retry the same message: sent once, and a
// repeat answers the first. The same key with another message is 409. A key whose
// first send stopped before it finished answers 409 with code
// idempotency_key_stuck: find out whether the message arrived before sending it
// again under a new key. A key is at most 128 characters of UTF-8. Send a
// `clientRef` to find the message again by your own reference.
func (o ops) sendMessage(ctx context.Context, in *messageInput) (*SMS, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	if in.From == "" || in.To == "" {
		return nil, zip.Errorf(http.StatusBadRequest, "from and to are required")
	}
	if in.Text == "" && len(in.Media) == 0 {
		return nil, zip.Errorf(http.StatusBadRequest, "a message needs text or media")
	}
	ref, err := once.Clean("clientRef", in.ClientRef)
	if err != nil {
		return nil, err
	}
	key, err := once.Clean("Idempotency-Key", in.Key)
	if err != nil {
		return nil, err
	}
	if held, err := o.s.State.store.NumberByE164(ctx, org, in.From); err != nil || held.ID == "" {
		return nil, zip.Errorf(http.StatusForbidden, "from is not a number this org holds")
	}

	facts := once.Facts(in.From, in.To, in.Text, strings.Join(in.Media, "\x00"), ref)
	return keyed(ctx, o, org, message, key, facts,
		func(id string) (SMS, bool, error) {
			m, err := o.s.State.store.Message(ctx, org, id)
			return m, m.ID != "", err
		},
		func() (*SMS, string, error) {
			ch, err := o.afford(ctx, message)
			if err != nil {
				return nil, "", cloud.Denied(err)
			}
			defer ch.Release()
			m, err := o.s.State.carrier.Send(ctx, SMSRequest{
				From: in.From, To: in.To, Text: in.Text, Media: in.Media,
			})
			if err != nil {
				return nil, "", zip.Errorf(http.StatusBadGateway, "send: %v", err)
			}
			o.charge(ch, message)
			m.Org = org
			m.ClientRef = ref
			if err := o.s.State.store.PutMessage(ctx, m); err != nil {
				return nil, m.ID, zip.Errorf(http.StatusInternalServerError, "record: %v", err)
			}
			return &m, m.ID, nil
		})
}

type summary struct {
	// Numbers is how many numbers this org holds right now.
	Numbers int `json:"numbers"`
	// Calls is how many calls this org has placed or received, over its whole
	// history — a running total, not a window.
	Calls int `json:"calls"`
	// Messages is the same running total for messages.
	Messages int `json:"messages"`
}

// Counts what this org holds on the telephony plane: its numbers, its calls and
// its messages. The one read a dashboard makes before it asks for any list, so
// it answers three totals and no rows.
func (o ops) summary(ctx context.Context, _ *cloud.Unit) (*summary, error) {
	org, err := principal.Acting(ctx)
	if err != nil {
		return nil, err
	}
	n, c, m, err := o.s.State.store.Counts(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "summary: %v", err)
	}
	return &summary{Numbers: n, Calls: c, Messages: m}, nil
}
