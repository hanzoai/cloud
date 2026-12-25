package review

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/coord/coordtest"
)

// limited is a shop behind the real limiter, with the caller's address at from
// and a count of its own.
func limited(t *testing.T, c *coord.Coord, from *string) *rig {
	t.Helper()
	coordtest.Default(t, c)
	r := mount(t, func(d *Deps) {
		d.Allow = allow
		d.IP = func(context.Context) string { return *from }
	})
	if code, body := r.do("POST", "/v1/review/sites", "carbon", map[string]any{"name": "store"}); code != http.StatusCreated {
		t.Fatalf("create site: %d %s", code, body)
	}
	return r
}

func counts(t *testing.T) map[string]*coord.Coord {
	return map[string]*coord.Coord{
		"the deployment's count": coordtest.Memory(t)("a"),
		"the KV not answering":   coordtest.Down(coord.Config{Deployment: "t", Self: coord.Member{ID: "a"}}),
	}
}

// An address writes perAddress times an hour, and the next address is not held
// to what it did. A refused try asks the shop nothing.
func TestAnAddressIsLimited(t *testing.T) {
	for name, c := range counts(t) {
		t.Run(name, func(t *testing.T) {
			from := "198.51.100.1"
			if name == "the KV not answering" {
				from = "198.51.100.2"
			}
			r := limited(t, c, &from)
			try := func(order int) int {
				code, _ := r.do("POST", site+"/reviews", "", review("5", fmt.Sprint(order), "who@example.com"))
				return code
			}
			for i := range perAddress {
				if code := try(2000 + i); code != http.StatusForbidden {
					t.Fatalf("try %d: %d, want the purchase check's 403", i, code)
				}
			}
			asked := r.asked
			if code := try(3000); code != http.StatusTooManyRequests || r.asked != asked {
				t.Fatalf("past the limit: %d, shop asked %d times more", code, r.asked-asked)
			}
			from = "203.0.113.200"
			if code := try(3001); code != http.StatusForbidden {
				t.Fatalf("another address: %d", code)
			}
		})
	}
}

// One order number is checked perOrder times a day, whichever address asks.
func TestAnOrderNumberIsLimitedAcrossAddresses(t *testing.T) {
	for name, c := range counts(t) {
		t.Run(name, func(t *testing.T) {
			order := "4001"
			if name == "the KV not answering" {
				order = "4002"
			}
			var from string
			r := limited(t, c, &from)
			try := func(i int, number string) int {
				from = fmt.Sprintf("192.0.%d.%d", len(number), i)
				code, _ := r.do("POST", site+"/reviews", "", review("5", number, fmt.Sprintf("guess%d@example.com", i)))
				return code
			}
			for i := range perOrder {
				if code := try(i, order); code != http.StatusForbidden {
					t.Fatalf("try %d: %d", i, code)
				}
			}
			asked := r.asked
			if code := try(100, order); code != http.StatusTooManyRequests || r.asked != asked {
				t.Fatalf("past the day's checks: %d, shop asked %d times more", code, r.asked-asked)
			}
			if code := try(101, "49999"); code != http.StatusForbidden {
				t.Fatalf("another order: %d", code)
			}
		})
	}
}

// Two pods on one KV count one order number together.
func TestPodsShareAnOrdersCount(t *testing.T) {
	pod := coordtest.Memory(t)
	a, b := pod("a"), pod("b")
	day := 24 * time.Hour
	coordtest.Default(t, a)
	for range perOrder {
		if !allow(context.Background(), "review-order/carbon.store/5001", "", perOrder, day) {
			t.Fatal("refused inside the limit")
		}
	}
	coordtest.Default(t, b)
	if allow(context.Background(), "review-order/carbon.store/5001", "", perOrder, day) {
		t.Fatal("a second pod counted the order afresh")
	}
}

// A shop without a paid plan takes perShop checks a day, whatever the order and
// address; a paid shop is held to the other limits only.
func TestAShopThatPaysPerCheckIsCapped(t *testing.T) {
	for name, paid := range map[string]bool{"without a plan": false, "on a plan": true} {
		t.Run(name, func(t *testing.T) {
			coordtest.Default(t, coordtest.Memory(t)("a"))
			var from string
			r := mount(t, func(d *Deps) {
				d.Allow = allow
				d.IP = func(context.Context) string { return from }
				d.Paid = func(context.Context, string) bool { return paid }
			})
			if code, body := r.do("POST", "/v1/review/sites", "carbon", map[string]any{"name": "store"}); code != http.StatusCreated {
				t.Fatalf("create site: %d %s", code, body)
			}
			try := func(i int) (int, string) {
				from = fmt.Sprintf("192.0.2.%d", i%200+1)
				return r.do("POST", site+"/reviews", "", review("5", fmt.Sprint(6000+i), "who@example.com"))
			}
			for i := range perShop {
				if code, body := try(i); code != http.StatusForbidden {
					t.Fatalf("check %d: %d %s", i, code, body)
				}
			}
			asked := r.asked
			code, body := try(perShop)
			if paid {
				if code != http.StatusForbidden || r.asked != asked+1 {
					t.Fatalf("a paid shop was capped: %d %s", code, body)
				}
				return
			}
			if code != http.StatusTooManyRequests || r.asked != asked || !strings.Contains(body, "purchase checks for today") {
				t.Fatalf("past the shop's cap: %d %s, shop asked %d times more", code, body, r.asked-asked)
			}
		})
	}
}

// A shop that cannot cover a check is told so in the log; the shopper is told
// only that the orders could not be read.
func TestTheShoppersAnswerCarriesNoBillingRefusal(t *testing.T) {
	r := mount(t, func(d *Deps) {
		d.Order = func(context.Context, string, string) (*Order, error) {
			return nil, zip.Errorf(http.StatusPaymentRequired, "upgrade your plan")
		}
	})
	if code, body := r.do("POST", "/v1/review/sites", "carbon", map[string]any{"name": "store"}); code != http.StatusCreated {
		t.Fatalf("create site: %d %s", code, body)
	}
	code, body := r.do("POST", site+"/reviews", "", review("5", "1001", "who@example.com"))
	if code != http.StatusServiceUnavailable || strings.Contains(body, "upgrade") {
		t.Fatalf("shopper's answer: %d %s", code, body)
	}
}
