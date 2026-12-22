package memory

import "context"

type beforeAppendKey struct{}

// WithBeforeAppend has the append ctx goes to run fn under the session's lock,
// just before the write: a clear or a prune then finds what fn wrote. Its error refuses the append.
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
