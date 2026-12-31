package bodybudget

import (
	"context"
	"crypto/tls"
	"net"
)

// unreadBuffer is the receive buffer of a connection whose body is not being taken in, before the kernel
// doubles it for its own use. Left alone the kernel lets a buffer grow to several MiB, all of it counted as
// this container's memory. It must be no smaller than what a new connection starts with, which is 128 KiB:
// the client has been told it may send that much, and what then does not fit is lost and sent again seconds
// later, which is too late for a body that has just been given its room.
const unreadBuffer = 64 << 10

type connKey struct{}

// KeepConn is the ConnContext of a server whose handlers use a Budget. It lets the budget keep the receive
// buffer of a connection small while its body waits for room, or is dropped.
func KeepConn(ctx context.Context, c net.Conn) context.Context {
	if secure, ok := c.(*tls.Conn); ok {
		c = secure.NetConn()
	}
	return context.WithValue(ctx, connKey{}, c)
}

// HoldBack stops the receive buffer of the request's connection from growing. A buffer once set keeps its size,
// so the next requests on the connection have it too.
func HoldBack(ctx context.Context) {
	if c, ok := ctx.Value(connKey{}).(interface{ SetReadBuffer(int) error }); ok {
		_ = c.SetReadBuffer(unreadBuffer) // a connection that is gone holds nothing
	}
}
