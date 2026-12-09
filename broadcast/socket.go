package broadcast

import (
	"context"
	"net/http"
	"strings"
)

// SocketHeader is the HTTP request header that identifies the WebSocket
// connection of the browser tab that sent the request. Laravel Echo attaches
// this header automatically, and Inertia's client includes it once Echo is
// configured.
const SocketHeader = "X-Socket-ID"

type requestSocketKey struct{}

type exceptKey struct{}

// WithRequestSocket returns a copy of ctx carrying the socket ID from a
// request's [SocketHeader] so [ToOthers] can exclude that tab. Laravel calls
// WithRequestSocket automatically when the header is present.
func WithRequestSocket(ctx context.Context, socket string) context.Context {
	return context.WithValue(ctx, requestSocketKey{}, socket)
}

// ToOthers returns a copy of ctx whose broadcasts exclude the browser tab that
// sent the current request, identified by its [SocketHeader]. The user's other
// open tabs still receive the broadcast:
//
//	err := event.Dispatch(broadcast.ToOthers(r), events.OrderShipped{OrderID: 42})
//
// If the request has no [SocketHeader], no subscriber is excluded. If the
// header is not a valid socket ID, broadcasting fails with a 400 error.
func ToOthers(ctx context.Context) context.Context {
	socket, _ := ctx.Value(requestSocketKey{}).(string)

	return ExceptSocket(ctx, socket)
}

// ExceptSocket returns a copy of ctx whose broadcasts exclude socket, such as
// "123.456" for Reverb or a UUID for Mercure. Unlike [ToOthers], it works
// outside an HTTP request. Passing an empty string excludes nobody; passing a
// malformed socket ID causes broadcasting to return a 400 error.
func ExceptSocket(ctx context.Context, socket string) context.Context {
	return context.WithValue(ctx, exceptKey{}, socket)
}

// exceptedSocket returns the socket ctx excludes, checked for conn.
func exceptedSocket(ctx context.Context, conn Connection) (string, error) {
	socket, _ := ctx.Value(exceptKey{}).(string)
	if socket == "" {
		return "", nil
	}
	if _, ok := conn.(interface{ mercure() *Mercure }); ok {
		return socket, validateMercureSocket(socket)
	}

	return socket, ValidateSocket(socket)
}

// ValidateSocket checks that socket has the form "digits.digits", such as
// "123.456", and is at most 200 bytes. Invalid values return an error with
// HTTP status 400.
func ValidateSocket(socket string) error {
	left, right, found := strings.Cut(socket, ".")
	if !found || len(socket) > 200 || !isDigits(left) || !isDigits(right) {
		return statusError{http.StatusBadRequest, "A broadcast socket ID must have the form digits.digits."}
	}

	return nil
}

// validateMercureSocket checks a socket ID that Echo's mercure connector
// generated, such as a UUID.
func validateMercureSocket(socket string) error {
	if socket == "" || len(socket) > 200 || strings.ContainsFunc(socket, func(r rune) bool { return !isAlphanumeric(r) && r != '-' && r != '.' }) {
		return statusError{http.StatusBadRequest, "A Mercure broadcast socket ID must contain 1 to 200 ASCII letters, digits, hyphens, or dots."}
	}

	return nil
}

func isDigits(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
}
