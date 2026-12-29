// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package sqlzap implements a native Go database/sql/driver speaking Hanzo SQL's
// pure-binary ZAP wire protocol (opcodes 0x10..0x15 -> 0x1F, exact lockstep with
// hanzoai/sql contrib/zap_fdw/zap_protocol.h & cmd/sqlha/zap_bin_client.go)
// unconditionally over Pure-PQ mTLS 1.3 (FIPS 203 MLKEM1024 + FIPS 204 ML-DSA).
//
// Zero PG wire (:5435), zero HTTP, zero JSON anywhere on the wire.
package sqlzap

import (
	"bytes"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Native Binary SQL ZAP wire constants — exact lockstep with
// hanzoai/sql/contrib/zap_fdw/zap_protocol.h.
const (
	Magic           = "ZAP\x00"
	HeaderSize      = 16
	RootOffset      = 16
	MaxFrame        = 64 << 20
	BinReqSlotSize  = 32
	BinRespSlotSize = 48

	OpSQLQuery    uint16 = 0x10
	OpSQLExec     uint16 = 0x11
	OpSQLBegin    uint16 = 0x12
	OpSQLCommit   uint16 = 0x13
	OpSQLRollback uint16 = 0x14
	OpSQLPing     uint16 = 0x15
	OpSQLResp     uint16 = 0x1F

	FlagReadOnly uint32 = 1 << 0
	IsoShift     uint32 = 1
)

// Isolation selects a PostgreSQL transaction isolation level in binary ZAP.
type Isolation uint32

const (
	IsoReadCommitted  Isolation = 0
	IsoRepeatableRead Isolation = 1
	IsoSerializable   Isolation = 2
)

// Standard PostgreSQL type OIDs used on the binary SQL ZAP wire.
const (
	OIDUnknown     uint32 = 0 // server defaults 0 -> TEXTOID (25)
	OIDBool        uint32 = 16
	OIDBytea       uint32 = 17
	OIDName        uint32 = 19
	OIDInt8        uint32 = 20
	OIDInt2        uint32 = 21
	OIDInt4        uint32 = 23
	OIDText        uint32 = 25
	OIDOID         uint32 = 26
	OIDJSON        uint32 = 114
	OIDFloat4      uint32 = 700
	OIDFloat8      uint32 = 701
	OIDBPChar      uint32 = 1042
	OIDVarchar     uint32 = 1043
	OIDDate        uint32 = 1082
	OIDTimestamp   uint32 = 1114
	OIDTimestamptz uint32 = 1184
	OIDNumeric     uint32 = 1700
	OIDUUID        uint32 = 2950
	OIDJSONB       uint32 = 3802
)

// Arg is one typed binary SQL parameter ($1, $2, ...).
// OID == 0 defaults to PostgreSQL TEXTOID (25) on the server.
type Arg struct {
	Null  bool
	OID   uint32
	Value []byte
}

// Column describes one column returned by OpSQLQuery.
type Column struct {
	OID  uint32
	Name string
}

// Cell holds one column value in a result row.
type Cell struct {
	Null  bool
	Value []byte
}

// ResultSet holds decoded binary columns and rows from OpSQLQuery.
type ResultSet struct {
	Columns []Column
	Rows    [][]Cell
}

// ZAPError is a structured PostgreSQL error returned in OpSQLResp.
// It implements SQLState() string for compatibility with hanzo.ai/orm and
// postgres commit/serialization error classifiers.
type ZAPError struct {
	Status  uint32
	State   string
	Message string
}

func (e *ZAPError) Error() string {
	if e.State != "" {
		return fmt.Sprintf("sql zap: status %d (%s): %s", e.Status, e.State, e.Message)
	}
	return fmt.Sprintf("sql zap: status %d: %s", e.Status, e.Message)
}

// SQLState returns the 5-character PostgreSQL SQLSTATE code (e.g. "40001", "23505").
func (e *ZAPError) SQLState() string { return e.State }

// looksLikeHTTP detects raw HTTP/1.x prefix bytes so plaintext/HTTP responses
// are rejected immediately fail-closed.
func looksLikeHTTP(hdr [4]byte) bool {
	s := string(hdr[:])
	switch s {
	case "GET ", "POST", "PUT ", "HEAD", "DELE", "OPTI", "PATC", "HTTP":
		return true
	default:
		return false
	}
}

// EncodeRequest encodes one length-prefixed native binary SQL ZAP frame.
func EncodeRequest(op uint16, flags uint32, query, searchPath string, args []Arg) []byte {
	var argsBuf []byte
	for _, a := range args {
		var hdr [9]byte
		if a.Null {
			hdr[0] = 1
		}
		binary.LittleEndian.PutUint32(hdr[1:5], a.OID)
		if !a.Null {
			binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(a.Value)))
		}
		argsBuf = append(argsBuf, hdr[:]...)
		if !a.Null && len(a.Value) > 0 {
			argsBuf = append(argsBuf, a.Value...)
		}
	}

	tailStart := RootOffset + BinReqSlotSize
	frameLen := tailStart + len(query) + len(argsBuf) + len(searchPath)
	out := make([]byte, 4+frameLen)
	binary.BigEndian.PutUint32(out[0:4], uint32(frameLen))
	f := out[4:]

	copy(f[0:4], Magic)
	binary.LittleEndian.PutUint16(f[4:6], 1)
	binary.LittleEndian.PutUint16(f[6:8], op<<8)
	binary.LittleEndian.PutUint32(f[8:12], RootOffset)
	binary.LittleEndian.PutUint32(f[12:16], uint32(frameLen))

	root := RootOffset
	binary.LittleEndian.PutUint32(f[root+0:root+4], flags)
	binary.LittleEndian.PutUint32(f[root+4:root+8], uint32(len(args)))

	cursor := tailStart
	writeSlot := func(slotOff int, data []byte) {
		if len(data) == 0 {
			return
		}
		slot := root + slotOff
		binary.LittleEndian.PutUint32(f[slot:slot+4], uint32(cursor-slot))
		binary.LittleEndian.PutUint32(f[slot+4:slot+8], uint32(len(data)))
		copy(f[cursor:], data)
		cursor += len(data)
	}

	writeSlot(8, []byte(query))
	writeSlot(16, argsBuf)
	writeSlot(24, []byte(searchPath))
	return out
}

// RawResponse is one decoded OpSQLResp frame before row deserialization.
type RawResponse struct {
	Status   uint32
	NCols    uint32
	Rows     uint64
	SQLState string
	Meta     []byte
	Data     []byte
}

// ReadResponse reads one length-prefixed binary OpSQLResp frame from r.
func ReadResponse(r io.Reader) (*RawResponse, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	if looksLikeHTTP(lenBuf) {
		return nil, fmt.Errorf("sql zap: rejected non-ZAP HTTP response prefix %q", string(lenBuf[:]))
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n < HeaderSize+BinRespSlotSize || n > MaxFrame {
		return nil, fmt.Errorf("sql zap: invalid response frame length %d", n)
	}
	f := make([]byte, n)
	if _, err := io.ReadFull(r, f); err != nil {
		return nil, err
	}
	if string(f[0:4]) != Magic {
		return nil, fmt.Errorf("sql zap: invalid magic %q", f[0:4])
	}
	if op := binary.LittleEndian.Uint16(f[6:8]) >> 8; op != OpSQLResp {
		return nil, fmt.Errorf("sql zap: unexpected response opcode 0x%02x", op)
	}
	root := binary.LittleEndian.Uint32(f[8:12])
	size := binary.LittleEndian.Uint32(f[12:16])
	if size > n || root+BinRespSlotSize > size {
		return nil, fmt.Errorf("sql zap: malformed response frame (root=%d size=%d)", root, size)
	}

	readVar := func(off uint32) ([]byte, error) {
		slot := root + off
		rel := binary.LittleEndian.Uint32(f[slot : slot+4])
		if rel == 0 {
			return nil, nil
		}
		vlen := binary.LittleEndian.Uint32(f[slot+4 : slot+8])
		abs := slot + rel
		if abs < HeaderSize || abs+vlen > size {
			return nil, fmt.Errorf("sql zap: field at %d out of bounds", off)
		}
		return f[abs : abs+vlen], nil
	}

	stBytes, err := readVar(16)
	if err != nil {
		return nil, err
	}
	metaBytes, err := readVar(24)
	if err != nil {
		return nil, err
	}
	dataBytes, err := readVar(32)
	if err != nil {
		return nil, err
	}

	return &RawResponse{
		Status:   binary.LittleEndian.Uint32(f[root+0 : root+4]),
		NCols:    binary.LittleEndian.Uint32(f[root+4 : root+8]),
		Rows:     binary.LittleEndian.Uint64(f[root+8 : root+16]),
		SQLState: string(stBytes),
		Meta:     metaBytes,
		Data:     dataBytes,
	}, nil
}

// DecodeResultSet unpacks columns and row cells from a RawResponse.
func DecodeResultSet(resp *RawResponse) (*ResultSet, error) {
	if resp.Status != 0 {
		return nil, &ZAPError{
			Status:  resp.Status,
			State:   resp.SQLState,
			Message: string(resp.Meta),
		}
	}
	rs := &ResultSet{
		Columns: make([]Column, 0, resp.NCols),
		Rows:    make([][]Cell, 0, resp.Rows),
	}
	pos := 0
	for i := uint32(0); i < resp.NCols; i++ {
		if pos+6 > len(resp.Meta) {
			return nil, errors.New("sql zap: truncated column metadata")
		}
		oid := binary.LittleEndian.Uint32(resp.Meta[pos : pos+4])
		nlen := int(binary.LittleEndian.Uint16(resp.Meta[pos+4 : pos+6]))
		pos += 6
		if pos+nlen > len(resp.Meta) {
			return nil, errors.New("sql zap: truncated column name")
		}
		rs.Columns = append(rs.Columns, Column{
			OID:  oid,
			Name: string(resp.Meta[pos : pos+nlen]),
		})
		pos += nlen
	}

	rpos := 0
	for r := uint64(0); r < resp.Rows; r++ {
		row := make([]Cell, resp.NCols)
		for col := uint32(0); col < resp.NCols; col++ {
			if rpos >= len(resp.Data) {
				return nil, errors.New("sql zap: truncated row cell")
			}
			isNull := resp.Data[rpos] != 0
			rpos++
			if isNull {
				row[col] = Cell{Null: true}
				continue
			}
			if rpos+4 > len(resp.Data) {
				return nil, errors.New("sql zap: truncated cell length")
			}
			vlen := int(binary.LittleEndian.Uint32(resp.Data[rpos : rpos+4]))
			rpos += 4
			if rpos+vlen > len(resp.Data) {
				return nil, errors.New("sql zap: truncated cell data")
			}
			val := make([]byte, vlen)
			copy(val, resp.Data[rpos:rpos+vlen])
			rpos += vlen
			row[col] = Cell{Value: val}
		}
		rs.Rows = append(rs.Rows, row)
	}
	return rs, nil
}

// EncodeResponse encodes a length-prefixed binary OpSQLResp frame (used by tests
// and loopback Pure-PQ SQL ZAP servers).
func EncodeResponse(status, ncols uint32, rows uint64, sqlstate string, meta, data []byte) []byte {
	tailStart := RootOffset + BinRespSlotSize
	frameLen := tailStart + len(sqlstate) + len(meta) + len(data)
	out := make([]byte, 4+frameLen)
	binary.BigEndian.PutUint32(out[0:4], uint32(frameLen))
	f := out[4:]

	copy(f[0:4], Magic)
	binary.LittleEndian.PutUint16(f[4:6], 1)
	binary.LittleEndian.PutUint16(f[6:8], OpSQLResp<<8)
	binary.LittleEndian.PutUint32(f[8:12], RootOffset)
	binary.LittleEndian.PutUint32(f[12:16], uint32(frameLen))

	root := RootOffset
	binary.LittleEndian.PutUint32(f[root+0:root+4], status)
	binary.LittleEndian.PutUint32(f[root+4:root+8], ncols)
	binary.LittleEndian.PutUint64(f[root+8:root+16], rows)

	cursor := tailStart
	writeSlot := func(slotOff int, b []byte) {
		if len(b) == 0 {
			return
		}
		slot := root + slotOff
		binary.LittleEndian.PutUint32(f[slot:slot+4], uint32(cursor-slot))
		binary.LittleEndian.PutUint32(f[slot+4:slot+8], uint32(len(b)))
		copy(f[cursor:], b)
		cursor += len(b)
	}
	writeSlot(16, []byte(sqlstate))
	writeSlot(24, meta)
	writeSlot(32, data)
	return out
}

// encodeNamedValues converts Go database/sql NamedValues to typed binary SQL
// ZAP arguments.
func encodeNamedValues(args []driver.NamedValue) ([]Arg, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]Arg, len(args))
	for i, nv := range args {
		if nv.Name != "" {
			return nil, fmt.Errorf("sql zap: named parameter %q is not supported; use positional $1..$N", nv.Name)
		}
		a, err := encodeValue(nv.Value)
		if err != nil {
			return nil, fmt.Errorf("sql zap: arg $%d: %w", nv.Ordinal, err)
		}
		out[i] = a
	}
	return out, nil
}

func encodeValue(v any) (Arg, error) {
	if v == nil {
		return Arg{Null: true}, nil
	}
	if valuer, ok := v.(driver.Valuer); ok {
		dv, err := valuer.Value()
		if err != nil {
			return Arg{}, err
		}
		v = dv
		if v == nil {
			return Arg{Null: true}, nil
		}
	}
	switch x := v.(type) {
	case string:
		return Arg{OID: OIDUnknown, Value: []byte(x)}, nil
	case []byte:
		if x == nil {
			return Arg{Null: true}, nil
		}
		// Encode raw binary bytea using PostgreSQL hex format (\x...).
		// Callers binding JSONB pass string (as hanzo.ai/orm does) or cast ::jsonb.
		if bytes.IndexByte(x, 0) < 0 && isLikelyJSONBytes(x) {
			return Arg{OID: OIDJSONB, Value: x}, nil
		}
		enc := make([]byte, 2+hex.EncodedLen(len(x)))
		enc[0], enc[1] = '\\', 'x'
		hex.Encode(enc[2:], x)
		return Arg{OID: OIDBytea, Value: enc}, nil
	case bool:
		if x {
			return Arg{OID: OIDBool, Value: []byte("true")}, nil
		}
		return Arg{OID: OIDBool, Value: []byte("false")}, nil
	case int:
		return Arg{OID: OIDInt8, Value: strconv.AppendInt(nil, int64(x), 10)}, nil
	case int8:
		return Arg{OID: OIDInt2, Value: strconv.AppendInt(nil, int64(x), 10)}, nil
	case int16:
		return Arg{OID: OIDInt2, Value: strconv.AppendInt(nil, int64(x), 10)}, nil
	case int32:
		return Arg{OID: OIDInt4, Value: strconv.AppendInt(nil, int64(x), 10)}, nil
	case int64:
		return Arg{OID: OIDInt8, Value: strconv.AppendInt(nil, x, 10)}, nil
	case uint:
		return Arg{OID: OIDInt8, Value: strconv.AppendUint(nil, uint64(x), 10)}, nil
	case uint8:
		return Arg{OID: OIDInt2, Value: strconv.AppendUint(nil, uint64(x), 10)}, nil
	case uint16:
		return Arg{OID: OIDInt4, Value: strconv.AppendUint(nil, uint64(x), 10)}, nil
	case uint32:
		return Arg{OID: OIDInt8, Value: strconv.AppendUint(nil, uint64(x), 10)}, nil
	case uint64:
		return Arg{OID: OIDNumeric, Value: strconv.AppendUint(nil, x, 10)}, nil
	case float32:
		return Arg{OID: OIDFloat4, Value: strconv.AppendFloat(nil, float64(x), 'g', -1, 32)}, nil
	case float64:
		return Arg{OID: OIDFloat8, Value: strconv.AppendFloat(nil, x, 'g', -1, 64)}, nil
	case time.Time:
		return Arg{OID: OIDTimestamptz, Value: []byte(x.UTC().Format(time.RFC3339Nano))}, nil
	default:
		return Arg{OID: OIDUnknown, Value: []byte(fmt.Sprint(v))}, nil
	}
}

// isLikelyJSONBytes checks whether b is a trimmed UTF-8 JSON object or array
// (used when callers pass json.RawMessage / marshaled JSON []byte to JSONB columns).
func isLikelyJSONBytes(b []byte) bool {
	t := bytes.TrimSpace(b)
	if len(t) < 2 {
		return false
	}
	return (t[0] == '{' && t[len(t)-1] == '}') || (t[0] == '[' && t[len(t)-1] == ']')
}

// decodeCell converts one binary SQL ZAP cell to a typed Go driver.Value
// according to its PostgreSQL column OID.
func decodeCell(oid uint32, c Cell) (driver.Value, error) {
	if c.Null {
		return nil, nil
	}
	s := string(c.Value)
	switch oid {
	case OIDBool:
		switch s {
		case "t", "true", "TRUE", "1":
			return true, nil
		case "f", "false", "FALSE", "0":
			return false, nil
		default:
			return nil, fmt.Errorf("sql zap: invalid bool %q", s)
		}
	case OIDInt2, OIDInt4, OIDInt8, OIDOID:
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("sql zap: invalid integer %q: %w", s, err)
		}
		return v, nil
	case OIDFloat4, OIDFloat8:
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("sql zap: invalid float %q: %w", s, err)
		}
		return v, nil
	case OIDBytea:
		return decodePGBytea(c.Value)
	case OIDJSON, OIDJSONB:
		out := make([]byte, len(c.Value))
		copy(out, c.Value)
		return out, nil
	case OIDTimestamp, OIDTimestamptz, OIDDate:
		if ts, ok := parsePGTime(s); ok {
			return ts, nil
		}
		return s, nil
	default:
		return s, nil
	}
}

// decodePGBytea decodes PostgreSQL text-format bytea (hex "\x..." or escape).
func decodePGBytea(b []byte) ([]byte, error) {
	if len(b) >= 2 && b[0] == '\\' && (b[1] == 'x' || b[1] == 'X') {
		dst := make([]byte, hex.DecodedLen(len(b)-2))
		n, err := hex.Decode(dst, b[2:])
		if err != nil {
			return nil, fmt.Errorf("sql zap: invalid hex bytea: %w", err)
		}
		return dst[:n], nil
	}
	// Legacy PG escape format.
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' {
			if i+1 < len(b) && b[i+1] == '\\' {
				out = append(out, '\\')
				i++
				continue
			}
			if i+3 < len(b) {
				v, err := strconv.ParseUint(string(b[i+1:i+4]), 8, 8)
				if err == nil {
					out = append(out, byte(v))
					i += 3
					continue
				}
			}
		}
		out = append(out, b[i])
	}
	return out, nil
}

var pgTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05-07",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02",
}

func parsePGTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range pgTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func oidTypeName(oid uint32) string {
	switch oid {
	case OIDBool:
		return "BOOL"
	case OIDBytea:
		return "BYTEA"
	case OIDName:
		return "NAME"
	case OIDInt8:
		return "INT8"
	case OIDInt2:
		return "INT2"
	case OIDInt4:
		return "INT4"
	case OIDText:
		return "TEXT"
	case OIDOID:
		return "OID"
	case OIDJSON:
		return "JSON"
	case OIDFloat4:
		return "FLOAT4"
	case OIDFloat8:
		return "FLOAT8"
	case OIDBPChar:
		return "BPCHAR"
	case OIDVarchar:
		return "VARCHAR"
	case OIDDate:
		return "DATE"
	case OIDTimestamp:
		return "TIMESTAMP"
	case OIDTimestamptz:
		return "TIMESTAMPTZ"
	case OIDNumeric:
		return "NUMERIC"
	case OIDUUID:
		return "UUID"
	case OIDJSONB:
		return "JSONB"
	default:
		return "TEXT"
	}
}
