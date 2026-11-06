package api

// 测试辅助：测试用 slog logger（与生产 JSON 格式无关，文本输出到 stderr）。

import (
	"log/slog"
	"os"
)

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}
