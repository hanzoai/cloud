package cloud

import (
	"net/http"
	"slices"

	"zap-proto.io/zip"
)

// unknownState is PostgreSQL's transaction_resolution_unknown: a commit the
// database did not answer.
const unknownState = "08007"

// unconfirmed classifies a write whose outcome is not known. It is not a failure
// and not an invitation to send it again, so it carries no Retry-After and is not
// a 503.
func unconfirmed(err error) (*zip.HTTPError, bool) {
	if !slices.Contains(SQLStates(err), unknownState) {
		return nil, false
	}
	return &zip.HTTPError{
		Status: http.StatusGatewayTimeout, Code: "write_unconfirmed",
		Msg: "The database did not confirm this write. It may or may not have happened: check before sending it again.",
	}, true
}
