// Package webui 控制台前端静态资源（vite build 产物）的 go:embed 声明。
//
// 前端与控制面 API 整合进同一二进制：cmd/control 导入本包，internal/api
// 用 FS() 以 NoRoute 方式 serve（SPA history 模式，未命中回退 index.html）。
//
// 构建顺序：`make frontend`（cd web && npm ci && npm run build → web/dist/）
// 必须先于 `go build ./cmd/control`；Makefile/goreleaser 已编排该依赖。
// dist 不存在时由 .placeholder 占位保证可编译，FS() 返回 ok=false，
// API 侧降级为明确的 JSON 404 提示。
package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

// FS 返回 web/dist 子文件系统；产物缺失（仅 .placeholder）时 ok=false。
func FS() (fs.FS, bool) {
	// index.html 是 vite build 的必然产物，用它区分"构建过"与"仅占位"。
	if _, err := fs.Stat(distFS, "dist/index.html"); err != nil {
		return nil, false
	}
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		return nil, false
	}
	return sub, true
}
