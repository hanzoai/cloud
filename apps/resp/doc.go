// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

// Package resp is the stateless RESP2/RESP3 wire-protocol adapter (:6379)
// over Hanzo ZapDB Pure-PQ ZAP (:9182, opcodes 0x60-0x6C).
//
// Standard Redis/Valkey clients dial the host's Wire port (:6379); the host
// lazily starts plugin/resp on the first connection and relays to its unix
// wire socket. Every command is authenticated fail-closed via Hanzo IAM
// (`AUTH <org>/<project> <token>`) or Pure-PQ mTLS client certificates and
// scoped strictly to the caller's `<org>/<project>` namespace.
package resp
