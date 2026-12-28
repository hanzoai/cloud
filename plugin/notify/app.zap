# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package notify

struct Call {
    ID        text @0
    From      text @8
    To        text @16
    Status    text @24
    Org       text @32
    Agent     text @40
    ClientRef text @48
}

struct Choice {
    Provider text @0
}

struct Dispatch {
    Messages list<bytes> @0
    Refused  list<bytes> @8
}

struct GetMessageInput {
    ID text @0
}

struct ListMessagesInput {
    Limit     i64  @0
    Status    text @8
    Provider  text @16
    Since     text @24
    Until     text @32
    Recipient text @40
    Cursor    text @48
}

struct ListMessagesResult {
    Messages list<bytes> @0
    Next     text        @8
}

struct MessageRecord {
    ID             text       @0
    Org            text       @8
    Status         text       @16
    Origin         text       @24
    From           text       @32
    To             list<text> @40
    Subject        text       @48
    Provider       text       @56
    ProviderID     text       @64
    Campaign       text       @72
    CreatedAt      bytes      @80
    DeliveredAt    bytes      @88
    OpenedAt       bytes      @96
    ClickedAt      bytes      @104
    BouncedAt      bytes      @112
    Bounce         text       @120
    ComplainedAt   bytes      @128
    UnsubscribedAt bytes      @136
    Error          text       @144
    IdempotencyKey text       @152
}

struct Number {
    ID       text       @0
    E164     text       @8
    Country  text       @16
    Type     text       @24
    Org      text       @32
    Capable  list<text> @40
    Monthly  i64        @48
    Currency text       @56
}

struct SESStatusInput {
    Domain text @0
}

struct SESStatusResult {
    Org                     text        @0
    Configured              bool        @8
    ActiveProvider          text        @16
    Region                  text        @24
    FromEmail               text        @32
    FromName                text        @40
    ConfigurationSet        text        @48
    Domain                  text        @56
    MailFromDomain          text        @64
    Sandbox                 bool        @72
    SendingEnabled          bool        @73
    Max24HourSend           f64         @80
    MaxSendRate             f64         @88
    ProviderSentLast24Hours f64         @96
    QuotaError              text        @104
    SentLast24Hours         i64         @112
    DNSRecords              list<bytes> @120
}

struct SMS {
    ID        text @0
    From      text @8
    To        text @16
    Text      text @24
    Status    text @32
    Org       text @40
    ClientRef text @48
}

struct SendGridStatusInput {
    Domain text @0
}

struct SendGridStatusResult {
    Org                       text        @0
    Configured                bool        @8
    ActiveProvider            text        @16
    SeparateFromTransactional bool        @24
    FromEmail                 text        @32
    FromName                  text        @40
    ReplyTo                   text        @48
    IPPool                    text        @56
    ASMGroupID                text        @64
    Domain                    text        @72
    CreditsTotal              i64         @80
    CreditsRemaining          i64         @88
    CreditsUsed               i64         @96
    QuotaError                text        @104
    SentLast24Hours           i64         @112
    DNSRecords                list<bytes> @120
}

struct Stats {
    Since     bytes       @0
    Until     bytes       @8
    Interval  text        @16
    Provider  text        @24
    Campaign  text        @32
    Totals    bytes       @40
    Providers list<bytes> @48
    Campaigns list<bytes> @56
    Series    list<bytes> @64
}

struct StatsInput {
    Since    text @0
    Until    text @8
    Interval text @16
    Provider text @24
    Campaign text @32
}

struct VerificationInput {
    Email       text       @0
    Checks      list<text> @8
    Suggestions list<bool> @16
    HelloName   text       @24
    FromEmail   text       @32
    ProxyURI    text       @40
}

struct VerificationResult {
    Email       text        @0
    Checks      bytes       @8
    Suggestions list<bytes> @16
}

struct buyInput {
    E164 text @0
}

struct callInput {
    From      text @0
    To        text @8
    Agent     text @16
    Record    bool @24
    Webhook   text @32
    ClientRef text @40
    Key       text @48
}

struct callList {
    Data list<bytes> @0
}

struct idInput {
    ID text @0
}

struct listIn {
    ClientRef text @0
}

struct messageInput {
    From      text       @0
    To        text       @8
    Text      text       @16
    Media     list<text> @24
    ClientRef text       @32
    Key       text       @40
}

struct messageList {
    Data list<bytes> @0
}

struct notifyCredential {
    Provider text @0
    Key      text @8
    Value    text @16
}

struct notifyCredentialRef {
    Provider text @0
    Key      text @8
}

struct notifyDelivery {
    Items list<bytes> @0
}

struct notifyHealth {
    Service text @0
    Status  text @8
}

struct notifySend {
    To           list<text> @0
    Channel      text       @8
    Provider     text       @16
    Subject      text       @24
    Body         text       @32
    TemplateID   text       @40
    TemplateVars bytes      @48
    Event        text       @56
    Sync         text       @64
    Key          text       @72
}

struct notifyStored {
    Provider text @0
    Key      text @8
    Stored   bool @16
}

struct numberList {
    Data list<bytes> @0
}

struct searchInput {
    Country text @0
    Area    text @8
    Type    text @16
    Limit   i64  @24
}

struct summary {
    Numbers  i64 @0
    Calls    i64 @8
    Messages i64 @16
}

interface notify {
    # Removes one of your org's notify provider credentials.
    # The value is forgotten in KMS. A provider missing a key it cannot send
    # without is no longer picked for its channel, and a send that pins it fails
    # with the key it lacks. Removing a key that is not set succeeds, since what was
    # asked for is already true. Org admin only.
    delete_notify_credentials_by_provider_by_key(req: notifyCredentialRef)
    # Ends a call this org placed. The holding is read for THIS org before the
    # carrier is asked, for the reason releaseNumber gives one surface up: an id
    # belonging to another tenant would otherwise be hung up by whoever guessed it.
    delete_tel_calls_by_id(req: idInput)
    # Checks the holding is THIS org's before it reaches the carrier.
    # Without that read, an id belonging to another tenant would be released by
    # whoever guessed it.
    delete_tel_numbers_by_id(req: idInput)
    # Reads a page of the org's ledger, newest first: every message sent
    # through POST /v1/email, and every message SES or SendGrid told of by its events,
    # sent from anywhere on the org's account. It narrows by status, provider, a range
    # of send time (since, until) and one recipient, and pages by cursor: pass the
    # answer's next to read the page after.
    # GET /v1/email
    get_email(req: ListMessagesInput) returns (rep: ListMessagesResult)
    # Reads one message of the org's ledger, sent through this API or told of
    # by its provider, with what became of it.
    # GET /v1/email/:id
    get_email_by_id(req: GetMessageInput) returns (rep: MessageRecord)
    # Reports the org's SendGrid configuration: whether it holds the
    # credentials a send needs, the account's credits as SendGrid answers them, what
    # the org's ledger counted sent by SendGrid in the last 24 hours, and the DNS
    # records of the sending domain.
    # GET /v1/email/relay/status
    get_email_relay_status(req: SendGridStatusInput) returns (rep: SendGridStatusResult)
    # Reports the org's Amazon SES configuration: whether it holds the
    # credentials a send needs, the account's limits as SES answers them (sandbox,
    # sending enabled, 24-hour quota, rate, sent in the last 24 hours), what the org's
    # ledger counted sent by SES in the last 24 hours, and the DNS records of the
    # sending domain.
    # GET /v1/email/ses/status
    get_email_ses_status(req: SESStatusInput) returns (rep: SESStatusResult)
    # Counts the org's mail over a range: sent, delivered, opened, clicked,
    # bounced, complained and unsubscribed, each a count of messages, in all, by
    # provider, by campaign and by day or hour (UTC). Mail sent around this API, from
    # the org's own tools on its SES or SendGrid account, is counted from the
    # providers' events like mail sent through it.
    # GET /v1/email/stats
    get_email_stats(req: StatsInput) returns (rep: Stats)
    # Reports that the notify send surface is mounted.
    # It is a pure liveness probe: it answers 200 whenever this subsystem is mounted
    # and checks nothing downstream, so an "ok" here says the routes are reachable, not
    # that any provider credential is configured. The body is notifyd's verbatim, so
    # probes and clients that keyed on the standalone service keep working unchanged.
    get_notify_health() returns (rep: notifyHealth)
    # Lists the calls this org has placed or received, newest first. Like the
    # message list beside it, these are our own records rather than the carrier's.
    # `clientRef` lists only the calls placed under that reference, inside this org:
    # one that was never placed answers an empty list, which is how a caller whose
    # answer was lost learns the call was not made.
    get_tel_calls(req: listIn) returns (rep: callList)
    # Lists the messages this org has sent or received, newest first. Records from
    # our own store, not the carrier's — so it is what this platform did on the
    # org's behalf, which is the set an audit or a bill has to agree with.
    # `clientRef` lists only the messages sent under that reference, inside this org.
    get_tel_messages(req: listIn) returns (rep: messageList)
    # Lists the phone numbers this org HOLDS — the ones it has bought and not
    # released. Distinct from the availability search one path down
    # (`/numbers/available`), which asks the carrier what could be bought: this
    # answers only from our own store, so it is what an org owns rather than what
    # it could own.
    get_tel_numbers() returns (rep: numberList)
    # Asks the carrier what is available to buy. Nothing is recorded —
    # a search is not a holding, and treating it as one is how inventory leaks.
    get_tel_numbers_available(req: searchInput) returns (rep: numberList)
    # Counts what this org holds on the telephony plane: its numbers, its calls and
    # its messages. The one read a dashboard makes before it asks for any list, so
    # it answers three totals and no rows.
    get_tel_summary() returns (rep: summary)
    # Evaluates an email address using explicitly selected, composable checks.
    # A signed-in caller only: the SMTP check connects to the address's mail server
    # from ours, so an anonymous caller could probe mailboxes and get our addresses
    # blocked. Each caller may run 120 checks an hour and 20 of them SMTP probes, and
    # the deployment 6,000 and 400; past either is 429.
    # POST /v1/email/verify
    post_email_verify(req: VerificationInput) returns (rep: VerificationResult)
    # Delivers one transactional message by email or SMS through the caller
    # org's own provider credential.
    # The channel comes from the body — sms or email — and the provider credential is
    # read from KMS at orgs/<org>/notify/<service>/<key>, never from the environment.
    # The org is the validated principal's, never a client-supplied value, so a caller
    # can only ever send as their own tenant; an unauthenticated caller gets 401.
    # Naming no provider picks the one whose credentials are actually configured
    # (Twilio, then Plivo for SMS; Twilio Email, then SMTP for email) and fails closed
    # when none is. Delivery is synchronous and per recipient: one recipient answers
    # the bare {message_id,status} outcome, several answer the {items:[…]} envelope. A
    # provider failure is a 200 whose status is failed, when the message provably did
    # not leave, or unknown, when the provider was reached and did not answer and may
    # have delivered, with the reason in error; never a transport error. sync=true is REQUIRED — an async dispatch
    # answers 503, because the queue plane that would run it is owned elsewhere. The
    # message body wins verbatim when present; otherwise template_id (or the event
    # name) selects a built-in template rendered against template_vars.
    # An Idempotency-Key header makes a retry safe. The same key with the same
    # message, in this org, answers what the first send answered and sends nothing;
    # the same key with another message is 409, and so is a send under a key another
    # send is still using. A key under which every recipient failed is given back, so
    # it can send again, when no provider was asked or the provider refused the request
    # (a 4xx). A key whose provider did not answer (a timeout, a dropped connection, a
    # 5xx) stays claimed, as does one whose first send stopped before it finished: both
    # answer 409 with code idempotency_key_stuck, unless another recipient was sent, and
    # then the answer is the batch's, with the status unknown on the recipient that may
    # have received it. Find out whether the message arrived before sending it again
    # under a new key. A key is at most 128 characters.
    post_notify_send(req: notifySend) returns (rep: notifyDelivery)
    # Delivers one transactional email through the caller org's own
    # provider credential.
    # It is the channel-pinned form of the generic send: identical in every respect
    # except that the channel is fixed to email, OVERRIDING whatever the body names —
    # so a body that says sms still goes out as mail. The provider is the org's own
    # email credential from KMS (Twilio Email, then SMTP), resolved for the validated
    # principal's org; an unauthenticated caller gets 401. Subject is carried on the
    # email channel only.
    # An Idempotency-Key header makes a retry safe, as on the generic send: a repeat
    # with the same key and message answers the first send and sends nothing.
    post_notify_send_email(req: notifySend) returns (rep: notifyDelivery)
    # Delivers one transactional SMS through the caller org's own provider
    # credential.
    # It is the channel-pinned form of the generic send: identical in every respect
    # except that the channel is fixed to sms, OVERRIDING whatever the body names —
    # so a body that says email still goes out as a text message. The provider is the
    # org's own SMS credential from KMS (Twilio, then Plivo), resolved for the
    # validated principal's org; an unauthenticated caller gets 401.
    # An Idempotency-Key header makes a retry safe, as on the generic send: a repeat
    # with the same key and message answers the first send and sends nothing.
    post_notify_send_sms(req: notifySend) returns (rep: notifyDelivery)
    # Dials. An `agent` names a Hanzo assistant to answer it; the call is
    # refused up front when no assistant plane is configured, because a call that
    # connects to silence has already cost the person who answered it.
    # Send an Idempotency-Key to make a retry the same call: dialled once, and a
    # repeat answers the first call. The same key with another request is 409. A key
    # whose first call stopped before it finished answers 409 with code
    # idempotency_key_stuck: find out whether the call was placed before sending it
    # again under a new key. A key is at most 128 characters of UTF-8. Send a
    # `clientRef` to find the call again by your own reference.
    post_tel_calls(req: callInput) returns (rep: Call)
    # Sends a message from one of this org's own numbers.
    # `from` must be a number the org HOLDS, checked against the store rather than
    # taken on trust — a caller that could send from any number could impersonate
    # one, and the carrier would deliver it. `to` is required, and the body needs
    # text or media, because a message with neither is delivered as nothing and
    # billed as something.
    # Send an Idempotency-Key to make a retry the same message: sent once, and a
    # repeat answers the first. The same key with another message is 409. A key whose
    # first send stopped before it finished answers 409 with code
    # idempotency_key_stuck: find out whether the message arrived before sending it
    # again under a new key. A key is at most 128 characters of UTF-8. Send a
    # `clientRef` to find the message again by your own reference.
    post_tel_messages(req: messageInput) returns (rep: SMS)
    # Provisions with the carrier FIRST and records second. The other order
    # records a holding that may not exist, and a number the platform believes it owns
    # but cannot use is worse than one it failed to buy.
    post_tel_numbers(req: buyInput) returns (rep: Number)
    # Sets the provider the org's mail leaves by when a send pins none:
    # ses or sendgrid. With none set it is SES, else SendGrid, whichever the org holds
    # credentials for; a send that pins one goes by it. Org admin only, and on the
    # audit trail (email.provider.set) before it takes effect.
    # PUT /v1/email/provider
    put_email_provider(req: Choice) returns (rep: Choice)
    # Sets one of your org's notify provider credentials.
    # The value is sealed in KMS under your org and read by notify alone, at the
    # moment it sends; no route answers it back, this one included. Setting a key
    # that is already set replaces it, which is how a credential is rotated, and the
    # next send uses the new value. The key must be one the provider reads — Twilio's
    # account-sid, auth-token and from-number, say — and anything else is a 400
    # naming the keys it does read. An unknown provider is a 404.
    # Org admin only: a credential set here is what every message the org sends
    # goes out with.
    put_notify_credentials_by_provider_by_key(req: notifyCredential) returns (rep: notifyStored)
}

# ---------------------------------------------------------------------
# 23 op(s) here. What follows is what this schema does not carry.
#
# dropped (9) — the value does not cross, and nothing fails:
#   MessageRecord.BouncedAt  time.Time  (empty message)
#   MessageRecord.ClickedAt  time.Time  (empty message)
#   MessageRecord.ComplainedAt  time.Time  (empty message)
#   MessageRecord.CreatedAt  time.Time  (empty message)
#   MessageRecord.DeliveredAt  time.Time  (empty message)
#   MessageRecord.OpenedAt  time.Time  (empty message)
#   MessageRecord.UnsubscribedAt  time.Time  (empty message)
#   Stats.Since  time.Time  (empty message)
#   Stats.Until  time.Time  (empty message)
#
# blocked (1) — the op is absent; the field has no wire form:
#   post_email  SendMessageInput.Headers  map[string]string  (map)
#
# opaque (24) — crosses, arrives without its name:
#   Dispatch.Messages  email.MessageRecord (list element)
#   Dispatch.Refused  email.Refused (list element)
#   ListMessagesResult.Messages  email.MessageRecord (list element)
#   MessageRecord.BouncedAt  time.Time
#   MessageRecord.ClickedAt  time.Time
#   MessageRecord.ComplainedAt  time.Time
#   MessageRecord.CreatedAt  time.Time
#   MessageRecord.DeliveredAt  time.Time
#   MessageRecord.OpenedAt  time.Time
#   MessageRecord.UnsubscribedAt  time.Time
#   SESStatusResult.DNSRecords  email.SESDNSRecord (list element)
#   SendGridStatusResult.DNSRecords  email.SESDNSRecord (list element)
#   Stats.Campaigns  email.Part (list element)
#   Stats.Providers  email.Part (list element)
#   Stats.Series  email.Point (list element)
#   Stats.Since  time.Time
#   Stats.Totals  email.Tally
#   Stats.Until  time.Time
#   VerificationResult.Checks  email.VerificationChecks
#   VerificationResult.Suggestions  email.Suggestion (list element)
#   callList.Data  tel.Call (list element)
#   messageList.Data  tel.SMS (list element)
#   notifyDelivery.Items  notify.notifyOutcome (list element)
#   numberList.Data  tel.Number (list element)
