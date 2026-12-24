package driver

import (
	"strconv"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// DownloadSettings is embedded by drivers which offer per-storage scheduling.
// Missing mode keeps the existing fixed concurrency on upgraded mounts.
type DownloadSettings struct {
	DownloadMode string `json:"download_mode" type:"select" options:"fixed,adaptive,off" default:"fixed" help:"fixed: 固定线程；adaptive: 智能调节，下载线程数为初始值；off: 单线程"`
	DownloadMin  string `json:"download_min" default:"2" help:"智能模式最小线程数"`
	DownloadMax  string `json:"download_max" default:"12" help:"智能模式最大线程数，受驱动和全局并发上限约束"`
}

func (s DownloadSettings) Policy(name string, limit int) model.DownloadPolicy {
	p := model.DownloadPolicy{Driver: name}
	switch s.DownloadMode {
	case "off":
		p.MinConcurrency, p.MaxConcurrency = 1, 1
	case "adaptive":
		p.Adaptive = true
		p.MaxConcurrency = downloadBound(s.DownloadMax, 12, limit)
		p.MinConcurrency = downloadBound(s.DownloadMin, 2, p.MaxConcurrency)
	}
	return p
}

func downloadBound(value string, fallback, limit int) int {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		n = fallback
	}
	return min(n, limit)
}
