// Package mockcloudflared supports subprocess tests of the bundled companion.
package mockcloudflared

import (
	"fmt"
	"net"
	"os"
	"runtime"
)

// MetricsListener mirrors cloudflared's socket activation for the --metrics address.
func MetricsListener(addr string) (net.Listener, error) {
	if runtime.GOOS == "windows" {
		return net.Listen("tcp", addr)
	}
	if os.Getenv("LISTEN_FDS") != "1" {
		return nil, fmt.Errorf("expected one inherited metrics listener")
	}
	file := os.NewFile(3, "metrics")
	defer func() { _ = file.Close() }()
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, err
	}
	if listener.Addr().String() != addr {
		_ = listener.Close()
		return nil, fmt.Errorf("inherited metrics listener does not match --metrics %s", addr)
	}
	return listener, nil
}
