package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/kvm-cloud/platform/internal/agentlib"
)

// imagePruneInterval 镜像池自动清理周期。
// 默认 6 小时：镜像池变化很慢（只有拉取失败会留下垃圾），扫太频繁没有意义；
// 可用 IMAGE_PRUNE_INTERVAL 覆盖（如 1m 便于验证）。
func imagePruneInterval() time.Duration {
	if v := os.Getenv("IMAGE_PRUNE_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return 6 * time.Hour
}

// runImagePruneLoop 启动先扫一轮，之后按 interval 周期扫描。
// 关闭：IMAGE_PRUNE_DISABLED=true。
func runImagePruneLoop(ctx context.Context, log *slog.Logger, dir string, interval time.Duration) {
	if os.Getenv("IMAGE_PRUNE_DISABLED") == "true" {
		log.Info("image prune disabled (IMAGE_PRUNE_DISABLED=true)")
		return
	}
	log.Info("image prune enabled", "dir", dir, "interval", interval.String())
	pruneOnce := func() {
		report, err := agentlib.PruneAbnormalImages(dir, time.Now())
		if err != nil {
			log.Warn("image prune scan failed", "dir", dir, "err", err)
			return
		}
		if len(report.Failed) > 0 {
			log.Warn("image prune delete failed", "files", report.Failed)
		}
		if report.Empty() {
			return
		}
		// 逐个记原因：运维需要知道删了什么、为什么删（toosmall 往往是
		// 镜像源返回了错误页而不是镜像本体）。
		for _, f := range report.Removed {
			log.Warn("image pruned", "name", f.Name, "size", f.Size, "reason", f.Reason)
		}
		log.Info("image prune done", "scanned", report.Scanned,
			"removed", len(report.Removed), "reclaimed_bytes", report.ReclaimedBytes)
	}

	pruneOnce()

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pruneOnce()
		}
	}
}
