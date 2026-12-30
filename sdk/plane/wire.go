// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package plane

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strconv"
	"strings"

	"zap-proto.io/zip"
)

// WireSuffix names an app's own unix listener for its Wire protocol alongside
// its zip socket, matching manifest.WireSuffix.
const WireSuffix = ".wire"

// WirePort resolves the TCP port for a Wire-protocol app: CLOUD_<NAME>_PORT
// when set to a valid port (1..65535), otherwise defaultPort.
func WirePort(name string, defaultPort int) int {
	envKey := "CLOUD_" + strings.ToUpper(strings.NewReplacer("-", "_").Replace(name)) + "_PORT"
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(envKey))); err == nil && v > 0 && v < 1<<16 {
		return v
	}
	return defaultPort
}

// ListenWire opens an app's Wire-protocol listener matching manifest.App.Listen:
// the unix socket (zip.Addr("") + ".wire") when launched as a host child, or
// TCP :<WirePort(name, defaultPort)> when running standalone.
func ListenWire(name string, defaultPort int) (net.Listener, string, error) {
	if sock := zip.Addr(""); sock != "" {
		path := sock + WireSuffix
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, "", fmt.Errorf("clear %s: %w", path, err)
		}
		ln, err := net.Listen("unix", path)
		if err != nil {
			return nil, "", fmt.Errorf("listen %s: %w", path, err)
		}
		return ln, path, nil
	}
	port := WirePort(name, defaultPort)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, "", fmt.Errorf("listen :%d: %w", port, err)
	}
	return ln, ln.Addr().String(), nil
}
