// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package iam

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"hanzo.ai/cloud/internal/driver/sqlzap"
	iamstore "hanzo.ai/iam/pkg/store"
	"hanzo.ai/orm"
)

// binarySQLPool wraps an orm.DB adapted over a Pure-PQ binary SQL ZAP *sql.DB
// so Close closes the underlying *sql.DB pool (orm.AdaptSQL's Close is a no-op
// because it assumes the caller owns the pool).
type binarySQLPool struct {
	orm.DB
	raw *sql.DB
}

func (p *binarySQLPool) Close() error {
	_ = p.DB.Close()
	return p.raw.Close()
}

// openBinarySQLZAP opens an IAM/shared orm.DB directly over Pure-PQ mTLS 1.3
// native binary SQL ZAP opcodes (0x10..0x15 -> 0x1F, zero HTTP, zero JSON).
func openBinarySQLZAP(addr string, readTimeout time.Duration, prepare bool) (orm.DB, error) {
	opts, err := sqlzap.ParseDSN(addr)
	if err != nil {
		return nil, fmt.Errorf("iam sql zap: %w", err)
	}
	if readTimeout > 0 && opts.OpTimeout > readTimeout {
		opts.OpTimeout = readTimeout
	}
	conn, err := sqlzap.NewConnector(opts)
	if err != nil {
		return nil, fmt.Errorf("iam sql zap: %w", err)
	}
	raw := sql.OpenDB(conn)
	raw.SetMaxOpenConns(16)
	raw.SetMaxIdleConns(2)
	raw.SetConnMaxIdleTime(2 * time.Minute)

	db, err := orm.AdaptSQL(raw)
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("iam sql zap adapt: %w", err)
	}
	wrapped := &binarySQLPool{DB: db, raw: raw}
	if prepare {
		if _, err := iamstore.Prepare(context.Background(), wrapped); err != nil {
			_ = wrapped.Close()
			return nil, fmt.Errorf("prepare the identity store: %w", err)
		}
	}
	return wrapped, nil
}
