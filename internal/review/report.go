package review

import (
	"ccdp/internal/protocol"
)

type Finding struct {
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	Explanation string `json:"explanation"`
	Path        string `json:"path"`
	Side        string `json:"side"`
	Line        int    `json:"line"`
	EndLine     int    `json:"end_line"`
	Evidence    string `json:"evidence"`
}
type Report struct {
	DurationMs     int64                  `json:"duration_ms,omitempty"`
	ID             string                 `json:"id"`
	SnapshotID     string                 `json:"snapshot_id"`
	BaseSnapshotID string                 `json:"base_snapshot_id"`
	Scope          string                 `json:"scope"`
	Status         string                 `json:"status"`
	Findings       []Finding              `json:"findings"`
	Reviewed       []string               `json:"reviewed"`
	Skipped        []string               `json:"skipped"`
	Summary        string                 `json:"summary"`
	Usage          protocol.UsageSnapshot `json:"usage"`
}
