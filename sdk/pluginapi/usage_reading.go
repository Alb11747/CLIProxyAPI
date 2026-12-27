package pluginapi

import (
	"context"
	"time"
)

// UsageReading contains the original provider answer, before display adjustments.
type UsageReading struct {
	AuthID      string    `json:"auth_id"`
	Provider    string    `json:"provider"`
	Address     string    `json:"address"`
	TakenAt     time.Time `json:"taken_at"`
	CompletedAt time.Time `json:"completed_at"`
	Body        string    `json:"body"`
}

type UsageReadingObserver interface {
	ObserveUsageReading(context.Context, UsageReading) error
}
