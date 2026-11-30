package operationpayload

import (
	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// WorkPriority encodes the immutable scheduling tier at reservation.
func WorkPriority(priority knowl.SourcePriority) (int, error) {
	switch priority {
	case "", knowl.SourcePriorityNormal:
		return 0, nil
	case knowl.SourcePriorityHigh:
		return 1, nil
	default:
		return 0, app.ErrSourceInvalid
	}
}
