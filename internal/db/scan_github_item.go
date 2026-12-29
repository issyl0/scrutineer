package db

import "time"

// ScanGitHubItem is a GitHub issue or pull request the skill API served to a
// scan, so a report can cite only items the scan fetched.
type ScanGitHubItem struct {
	ID          uint   `gorm:"primarykey"`
	ScanID      uint   `gorm:"not null;uniqueIndex:idx_scan_github_item"`
	Number      int    `gorm:"not null;uniqueIndex:idx_scan_github_item"`
	Title       string `gorm:"not null"`
	URL         string `gorm:"not null"`
	State       string `gorm:"not null"`
	PullRequest bool   `gorm:"not null"`
	CreatedAt   time.Time
}
