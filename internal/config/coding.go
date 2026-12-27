package config

import "fmt"

// Zero values select conservative defaults; overrides remain explicit.
type ReviewConfig struct {
	FileBytes      int64 `json:"file_bytes,omitempty"`
	TotalBytes     int64 `json:"total_bytes,omitempty"`
	MaxPaths       int   `json:"max_paths,omitempty"`
	PrepareSeconds int   `json:"prepare_seconds,omitempty"`
}

func (c ReviewConfig) Limits() ReviewConfig {
	if c.FileBytes == 0 {
		c.FileBytes = 32 << 20
	}
	if c.TotalBytes == 0 {
		c.TotalBytes = 512 << 20
	}
	if c.MaxPaths == 0 {
		c.MaxPaths = 100000
	}
	if c.PrepareSeconds == 0 {
		c.PrepareSeconds = 30
	}
	return c
}
func (c ReviewConfig) Validate() error {
	c = c.Limits()
	if c.FileBytes < 1 || c.TotalBytes < c.FileBytes || c.MaxPaths < 1 || c.PrepareSeconds < 1 || c.PrepareSeconds > 3600 {
		return fmt.Errorf("invalid review resource limits")
	}
	return nil
}
