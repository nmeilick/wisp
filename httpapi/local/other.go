//go:build !windows

package local

import (
	"context"
	"errors"
	"net"
)

var errNoPipes = errors.New("local: named pipes exist only on Windows")

// ListenPipe listens on a Windows named pipe; on other systems it fails.
func ListenPipe(name string, o ListenOptions) (net.Listener, error) { return nil, errNoPipes }

// DialPipe connects to a Windows named pipe; on other systems it fails.
func DialPipe(ctx context.Context, name string) (net.Conn, error) { return nil, errNoPipes }

// DialPipeWith connects to a Windows named pipe; on other systems it fails.
func DialPipeWith(ctx context.Context, name string, o DialOptions) (net.Conn, error) {
	return nil, errNoPipes
}
