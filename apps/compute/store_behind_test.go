package compute

import (
	"database/sql"
	"testing"

	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/cloud/sdk/dialect"
)

// The machines' store and the reservations' share one schema. An org whose machines'
// store was made first still gets the table a worker's claim is checked against.
func TestReservationsGetTheirTableInASchemaMadeByTheMachinesStore(t *testing.T) {
	sqltest.Earlier(t, "compute", func(db *sql.DB) error {
		if _, err := openComputeStore(db); err != nil {
			return err
		}
		_, err := openReservationStore(db)
		return err
	}, dialect.Column{Table: "fleet_reservation"})
}
