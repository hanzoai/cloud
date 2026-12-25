package form

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	forms "hanzo.ai/form"
	"zap-proto.io/zip"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
)

// An address submits limit times a window and a form takes perForm from all of
// them; neither holds another address or another form. Both hold while the KV
// does not answer.
func TestSubmissionsAreLimited(t *testing.T) {
	for name, c := range map[string]*coord.Coord{
		"the deployment's count": coordtest.Memory(t)("a"),
		"the KV not answering":   coordtest.Down(coord.Config{Deployment: "t", Self: coord.Member{ID: "a"}}),
	} {
		t.Run(name, func(t *testing.T) {
			coordtest.Default(t, c)
			app := zip.New(zip.Config{DisableStartupMessage: true})
			app.Use(cloud.Bridge())
			app.Raw(http.MethodPost, "/v1/form/public/:id/responses", func(c *zip.Ctx) error {
				if !allow(c.Context(), "form:response", c.Header("X-From"), 30, time.Hour) {
					return c.String(http.StatusTooManyRequests, "")
				}
				return c.String(http.StatusOK, "")
			})
			post := func(form, from string) int {
				req := httptest.NewRequest("POST", "/v1/form/public/"+form+"/responses", nil)
				req.Header.Set("X-From", from)
				resp, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				return resp.StatusCode
			}
			id := fmt.Sprintf("acme.%d", time.Now().UnixNano())
			addr := func(i int) string { return fmt.Sprintf("10.%d.%d.%d", len(name), i/200, i%200+1) }
			for range 30 {
				if code := post(id, addr(0)); code != http.StatusOK {
					t.Fatalf("inside the address limit: %d", code)
				}
			}
			if code := post(id, addr(0)); code != http.StatusTooManyRequests {
				t.Fatalf("past the address limit: %d", code)
			}
			if code := post(id, addr(1)); code != http.StatusOK {
				t.Fatalf("another address: %d", code)
			}
			for i := 31; i < perForm; i++ {
				if code := post(id, addr(1+i)); code != http.StatusOK {
					t.Fatalf("submission %d of the form: %d", i+1, code)
				}
			}
			if code := post(id, addr(900)); code != http.StatusTooManyRequests {
				t.Fatalf("past the form's limit: %d", code)
			}
			if code := post(id+"b", addr(901)); code != http.StatusOK {
				t.Fatalf("another form: %d", code)
			}
			if !allow(context.Background(), "form:view", addr(902), 30, time.Hour) {
				t.Fatal("a view was held to the form's submissions")
			}
		})
	}
}

// The route a person submits on refuses past the address limit.
func TestThePublicRouteRefusesAFlood(t *testing.T) {
	coordtest.Default(t, coordtest.Memory(t)("route"))
	r := mount(t)
	var code int
	for range 31 {
		code, _ = r.do("POST", "/v1/form/public/acme.flood/responses", map[string]any{"answers": []any{}}, nil)
	}
	if code != http.StatusTooManyRequests {
		t.Fatalf("the 31st submission: %d", code)
	}
}

// All of an org's forms together send orgDaily mails a day; another org's are
// its own.
func TestAnOrgsMailsADayAreBounded(t *testing.T) {
	for name, c := range map[string]*coord.Coord{
		"the deployment's count": coordtest.Memory(t)("a"),
		"the KV not answering":   coordtest.Down(coord.Config{Deployment: "t", Self: coord.Member{ID: "a"}}),
	} {
		t.Run(name, func(t *testing.T) {
			coordtest.Default(t, c)
			org := fmt.Sprintf("acme-%d", time.Now().UnixNano())
			for i := range orgDaily {
				if err := spendMail(org); err != nil {
					t.Fatalf("mail %d: %v", i+1, err)
				}
			}
			err := mail(context.Background(), org, forms.Mail{To: "sales@acme.example", Kind: "forward", Form: "another", Subject: "s", Text: "x"})
			if err == nil || !strings.Contains(err.Error(), "organization's mail for today") {
				t.Fatalf("past the day's ceiling: %v", err)
			}
			if err := spendMail(org + "b"); err != nil {
				t.Fatalf("another org: %v", err)
			}
		})
	}
}
