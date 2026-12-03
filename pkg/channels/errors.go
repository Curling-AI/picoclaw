package channels

import "errors"

var (
	// ErrNotRunning indicates the channel is not running.
	// Manager will not retry.
	ErrNotRunning = errors.New("channel not running")

	// ErrRateLimit indicates the platform returned a rate-limit response (e.g. HTTP 429).
	// Manager will wait a fixed delay and retry.
	ErrRateLimit = errors.New("rate limited")

	// ErrTemporary indicates a transient failure (e.g. network timeout, 5xx).
	// Manager will use exponential backoff and retry.
	ErrTemporary = errors.New("temporary failure")

	// ErrSendFailed indicates a permanent failure (e.g. invalid chat ID, 4xx non-429).
	// Manager will not retry.
	ErrSendFailed = errors.New("send failed")

	// ErrUnconfirmed indicates the request may have reached the platform but no
	// answer confirmed it (a timeout, a connection lost mid-request, a 5xx), so
	// the message may already be out. Manager will not retry: a second try could
	// post it twice. (seucaranguejo fork)
	ErrUnconfirmed = errors.New("delivery unconfirmed")

	// ErrNotConnected indicates the assistant has no channel by that name, so
	// nothing was sent. (seucaranguejo fork)
	ErrNotConnected = errors.New("channel not connected to this assistant")
)
