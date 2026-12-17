// Package warehouse is how plugin children reach the datastore (the ClickHouse-derived
// warehouse) without a connection of their own. The host holds the connections and
// runs each statement a child asks over the child's session; the child holds a Remote,
// and the host's own code holds a Local.
//
// A statement is one stream. A read streams its rows back in bounded messages, so the
// host holds one batch of a result however long it is, and a reader that stops
// reading stops the read. Cancelling the call resets the stream, and the host's
// statement ends with it. A write is answered once, after the warehouse confirmed it;
// an answer that never arrives is ErrUnknown, and nothing is asked twice.
package warehouse

//
// # Scope
//
// Each statement runs under a Scope the host decides: the verified request's org, or a
// named background grant the app holds. The pool puts it on the statement as the server
// settings SQL_org and SQL_grant (Config.Scoped), and a table the server enforces has a
// row policy and an insert constraint that read them:
//
//	CREATE ROW POLICY tenant ON db.t USING org = getSetting('SQL_org') OR getSetting('SQL_grant') IN ('background', 'host') TO <pool user>
//	ALTER TABLE db.t ADD CONSTRAINT own CHECK org = getSetting('SQL_org') OR getSetting('SQL_grant') IN ('background', 'host')
//
// A child cannot name the settings: Screen refuses any SQL_ word, a second statement and
// any statement that does not begin with a read, write or table definition. The pool's
// user holds no grant on system tables, table functions, or access control. A setting
// the host did not set is an error on the server, so a statement with no scope fails and
// does not read. A table enrolls its copies too (a materialized view's target, a
// dictionary the pool may read), because a policy is on a table, not on the rows.
