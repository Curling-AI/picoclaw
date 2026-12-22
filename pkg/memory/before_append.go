package memory

import "context"

type beforeAppendKey struct{}

// WithBeforeAppend carries fn to the append ctx goes to, which runs it under the
// session's lock, once every check that can refuse the append has passed and
// just before the message is written. What fn writes outside the history is
// then where a clear or a prune of the session, under the same lock, finds it;
// its error refuses the append.
func WithBeforeAppend(ctx context.Context, fn func() error) context.Context {
	return context.WithValue(ctx, beforeAppendKey{}, fn)
}

func runBeforeAppend(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if fn, ok := ctx.Value(beforeAppendKey{}).(func() error); ok && fn != nil {
		return fn()
	}
	return nil
}
