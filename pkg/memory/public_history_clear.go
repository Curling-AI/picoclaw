package memory

import (
	"context"
	"errors"
)

type publicHistoryClearIntent struct{}

// ErrHistoryClearedDataKept is a ClearHistory that wrote the empty history but
// did not get through the SetBeforeDelete hook: the history is gone, what the
// hook removes is not.
var ErrHistoryClearedDataKept = errors.New("memory: history cleared, data kept outside it remains")

// ClearHistory is explicit owner intent, distinct from rollback's empty context.
// Once the empty history is written it runs the SetBeforeDelete hook for key.
func (s *JSONLStore) ClearHistory(ctx context.Context, key string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.SetHistory(context.WithValue(ctx, publicHistoryClearIntent{}, true), key, nil)
}
