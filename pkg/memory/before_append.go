package memory

import "context"

type beforeAppendKey struct{}

// WithBeforeAppend makes AddMessage, AddFullMessage and AppendHistoryReceipt run fn under the
// session's lock, just before the write, where a clear or a prune finds what fn wrote; its error refuses the append.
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
