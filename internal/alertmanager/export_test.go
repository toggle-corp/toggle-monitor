package alertmanager

import "time"

// SetFlushRetryInterval sets RunFlushRetry's cadence. Call it before
// RunFlushRetry starts.
func (h *Handler) SetFlushRetryInterval(d time.Duration) { h.flushRetryInterval = d }
