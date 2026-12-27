package notify

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	ntypes "github.com/hanzoai/notify/pkg/types"
	"github.com/hanzoai/notify/service/twilioemail"
)

// The email API carries a plain-text part beside the HTML body.
var _ alternative = (*twilioemail.Service)(nil)

// twilioSMS is a pure-Go net/http client for the Twilio Programmable Messaging
// REST API (no twilio-go/libphonenumber/protobuf dependency).
type twilioSMS struct {
	accountSID string
	authToken  string
	from       string
	to         []string
	client     *http.Client
	baseURL    string
}

func newTwilioSMS(accountSID, authToken, from string, to []string) *twilioSMS {
	return &twilioSMS{
		accountSID: accountSID,
		authToken:  authToken,
		from:       from,
		to:         append([]string(nil), to...),
		client:     &http.Client{Timeout: 15 * time.Second},
		baseURL:    "https://api.twilio.com/2010-04-01",
	}
}

func (s *twilioSMS) Send(ctx context.Context, subject, message string) error {
	body := subject + "\n" + message
	endpoint := fmt.Sprintf("%s/Accounts/%s/Messages.json", s.baseURL, url.PathEscape(s.accountSID))
	for _, recipient := range s.to {
		if err := ctx.Err(); err != nil {
			return err
		}
		form := url.Values{
			"From": {s.from},
			"To":   {recipient},
			"Body": {body},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if err != nil {
			return fmt.Errorf("send message to recipient %q: %w", recipient, err)
		}
		req.SetBasicAuth(s.accountSID, s.authToken)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := s.client.Do(req)
		if err != nil {
			return fmt.Errorf("send message to recipient %q: %w", recipient, err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("send message to recipient %q: twilio HTTP %d: %s", recipient, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
	}
	return nil
}

// Twilio — one vendor, two providers: the programmable-messaging API for sms, voice
// and WhatsApp, and the email API. They are separate declarations because they take
// separate credentials and deliver on separate channels; an org may hold either.
func init() {
	register(&provider{
		ID:       "twilio",
		Channels: []ntypes.Channel{ntypes.ChannelSMS, ntypes.ChannelVoice, ntypes.ChannelWhatsApp},
		Rank:     0, // preferred for sms: the notify-twilio credential is the live path
		Keys:     []string{"account-sid", "auth-token", "from-number"},
		Needs:    []string{"account-sid", "auth-token", "from-number"},
		Open: func(c map[string]string, to []string) (notifier, error) {
			return newTwilioSMS(c["account-sid"], c["auth-token"], c["from-number"], to), nil
		},
	})

	register(&provider{
		ID:       "twilio_email",
		Channels: []ntypes.Channel{ntypes.ChannelEmail},
		Rank:     0, // preferred for email
		Keys:     []string{"account-sid", "auth-token", "from-email", "from-name"},
		Needs:    []string{"account-sid", "auth-token", "from-email"},
		Open: func(c map[string]string, to []string) (notifier, error) {
			t := twilioemail.New(c["account-sid"], c["auth-token"], c["from-email"], c["from-name"])
			t.AddReceivers(to...)
			return t, nil
		},
	})
}
