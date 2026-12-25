package cloud

import (
	"fmt"
	"net/http"
	"testing"
)

type stated string

func (s stated) Error() string    { return "commit" }
func (s stated) SQLState() string { return string(s) }

// A write nobody confirmed is neither a fault nor something to send again.
func TestAnUnconfirmedWriteIsNotAFailureToRetry(t *testing.T) {
	he := mapError(fmt.Errorf("save: %w", stated("08007")), "")
	if he.Status != http.StatusGatewayTimeout || he.Code != "write_unconfirmed" {
		t.Fatalf("%d %s", he.Status, he.Code)
	}
}
