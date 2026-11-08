package agentlib

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 镜像池自动清理（v1.0.0）。
//
// 背景：镜像下载链路上有几类"非正常大小"的产物会长期占着节点磁盘：
//   - 镜像源 302 到 http:// 时，curl 存下的是 302 的 HTML 正文（实测几 KB），
//     早期版本没有强制 HTTPS 时这类文件会以 .qcow2 后缀留在池里；
//   - 下载被中断后残留的 *.partial（源站 reset 很常见）；
//   - 转换/校验失败留下的半成品。
//
// 这些文件既不能被调度使用，又会把节点磁盘慢慢吃满，且运维很难发现
// （文件名看起来完全正常）。这里按"可信镜像的物理下限/上限"判定并删除。

const (
	// MinPlausibleImageBytes 可启动系统镜像的物理下限。
	// 最小的可用发行版镜像也在数十 MB 量级；1 MiB 以下必然是错误页/截断文件。
	MinPlausibleImageBytes int64 = 1 << 20
	// StalePartialAge 未完成的下载允许保留的时间（给断点续传留窗口）。
	// 取 72 小时：宁可多占几天磁盘，也不要在长时间断点续传中途把文件删掉。
	StalePartialAge = 72 * time.Hour
)

// PrunedFile 单个被清理的文件。
type PrunedFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Reason string `json:"reason"`
}

// PruneReport 一轮清理的结果。
type PruneReport struct {
	Scanned        int          `json:"scanned"`
	Removed        []PrunedFile `json:"removed"`
	ReclaimedBytes int64        `json:"reclaimed_bytes"`
	Failed         []string     `json:"failed,omitempty"`
}

// Empty 本轮没删任何文件。
func (r PruneReport) Empty() bool { return len(r.Removed) == 0 }

// PruneAbnormalImages 扫描镜像目录，删除非正常大小的镜像与陈旧半成品。
//
// 安全约束（这是会删文件的路径，必须最保守）：
//   - dir 必须是绝对路径、且不能是 "/" 或过浅的目录（至少两级，如 /var/lib），
//     否则直接拒绝执行 —— 配置写错一个字符也不该把系统目录扫掉；
//   - 只处理 dir 的直接子项，不递归（镜像池是平铺结构）；
//   - 只处理扩展名为 .qcow2 / .partial 的常规文件，符号链接一律跳过；
//   - 删除前再用 filepath.Dir 复核一次目标父目录就是 dir（防路径拼接异常）；
//   - 删除失败只记录，不中断整轮（单个文件权限问题不该阻塞其它清理）。
//
// 幂等：目录不存在视为成功（还没拉过镜像）。
func PruneAbnormalImages(dir string, now time.Time) (PruneReport, error) {
	report := PruneReport{}
	if err := validatePruneDir(dir); err != nil {
		return report, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return report, nil
		}
		return report, fmt.Errorf("读取镜像目录失败: %w", err)
	}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			continue
		}
		isPartial := strings.HasSuffix(name, partialSuffix)
		isImage := strings.HasSuffix(name, ".qcow2")
		if !isPartial && !isImage {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil {
			report.Failed = append(report.Failed, name+": "+statErr.Error())
			continue
		}
		// 只处理常规文件：符号链接可能指向池外，绝不能顺着删。
		if !info.Mode().IsRegular() {
			continue
		}
		report.Scanned++

		reason := abnormalReason(name, info.Size(), info.ModTime(), isPartial, now)
		if reason == "" {
			continue
		}
		full := filepath.Join(dir, name)
		// 复核：拼接后的父目录必须就是 dir（name 来自 ReadDir，理论上安全，
		// 但删除操作值得多一道断言）。
		if filepath.Dir(full) != filepath.Clean(dir) {
			report.Failed = append(report.Failed, name+": resolved outside pool")
			continue
		}
		if rmErr := os.Remove(full); rmErr != nil {
			report.Failed = append(report.Failed, name+": "+rmErr.Error())
			continue
		}
		report.Removed = append(report.Removed, PrunedFile{
			Name: name, Size: info.Size(), Reason: reason,
		})
		report.ReclaimedBytes += info.Size()
	}

	sort.Slice(report.Removed, func(i, j int) bool {
		return report.Removed[i].Name < report.Removed[j].Name
	})
	return report, nil
}

// validatePruneDir 校验镜像池目录是否适合被扫描删除。
//
// 为什么这么严：这个函数会 os.Remove 目录里的文件。如果 AGENT_DATA_DIR
// 被配成 "/"、"" 或 "/var"，一次误配就可能扫到系统目录。要求绝对路径 +
// 至少两级 + 非根，是"配置写错也不至于酿成事故"的最后一道闸。
func validatePruneDir(dir string) error {
	clean := filepath.Clean(dir)
	if clean == "" || clean == "." || clean == string(filepath.Separator) {
		return fmt.Errorf("拒绝扫描根目录或空路径 %q", dir)
	}
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("镜像池必须是绝对路径，得到 %q", dir)
	}
	// 至少两级（/var/lib 这种），拒绝 /var、/tmp 这类顶层目录
	if d := filepath.Dir(clean); d == string(filepath.Separator) {
		return fmt.Errorf("镜像池路径过浅，拒绝扫描 %q", dir)
	}
	return nil
}

// abnormalReason 返回删除原因；空字符串表示保留。
//
// 保守策略（用户确认）：只在"明确不可能是有效镜像"时删除 ——
// 空文件、小于 1 MiB（错误页/截断）、超期 72h 的半成品。
// 不设大小上限：大镜像是正常需求，宁可多占磁盘也不误删。
func abnormalReason(name string, size int64, modTime time.Time, isPartial bool, now time.Time) string {
	if isPartial {
		if now.Sub(modTime) > StalePartialAge {
			return "stale_partial"
		}
		return ""
	}
	switch {
	case size == 0:
		return "empty_file"
	case size < MinPlausibleImageBytes:
		return "too_small"
	}
	return ""
}

// ImagePoolUsage 统计镜像池当前占用（巡检/日志用）。
func ImagePoolUsage(dir string) (files int, bytes int64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		files++
		bytes += info.Size()
	}
	return files, bytes, nil
}
