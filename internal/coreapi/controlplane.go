package coreapi

// 控制面（主控）自监控：进程级只读指标。
// 数据源：runtime.ReadMemStats（Go 内存/goroutine）、gopsutil（进程 CPU/RSS/线程）、
// database/sql Stats（连接池）、磁盘占用（数据目录）。绝不执行 shell / 触发 GC。
// 读它不消耗 DB 连接（不走 beginTenant），因此用 admin 直连统计池即可。

import (
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/process"
)

// GetControlPlaneStatus GET /api/v1/control-plane/status
func (a *API) GetControlPlaneStatus(c *gin.Context) {
	if _, ok := principal(c, "dashboard:read", true); !ok {
		return
	}

	// ---- Go 进程内存 ----
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	// ---- 进程 CPU / RSS / 线程（gopsutil，跨平台） ----
	procCPUTotal := -1.0
	procRSSMB := int64(-1)
	procThreads := int32(-1)
	procFDs := int32(-1)
	uptimeSeconds := int64(0)
	if self, err := process.NewProcess(int32(os.Getpid())); err == nil {
		// interval=0：与进程创建时刻比较的累计均值口径（首次调用无阻塞）。
		if cpuPercent, err := self.Percent(0); err == nil && cpuPercent >= 0 {
			procCPUTotal = cpuPercent
		}
		if memInfo, err := self.MemoryInfo(); err == nil && memInfo != nil {
			procRSSMB = int64(memInfo.RSS / 1024 / 1024)
		}
		if threads, err := self.NumThreads(); err == nil && threads > 0 {
			procThreads = threads
		}
		if fds, err := self.NumFDs(); err == nil && fds >= 0 {
			procFDs = fds
		}
		if ct, err := self.CreateTime(); err == nil && ct > 0 {
			uptimeSeconds = int64(time.Since(time.UnixMilli(ct)).Seconds())
		}
	}

	// ---- DB 连接池统计 ----
	dbStats := a.DB.Stats()
	maxOpen := dbStats.MaxOpenConnections

	// ---- 磁盘占用（数据目录所在盘；跨平台 statfs） ----
	diskUsedPct := -1.0
	diskTotalGB := int64(-1)
	diskFreeGB := int64(-1)
	if usage, err := diskUsage(dataDir()); err == nil {
		diskUsedPct = usage.UsedPercent
		diskTotalGB = int64(usage.Total / 1024 / 1024 / 1024)
		diskFreeGB = int64(usage.Free / 1024 / 1024 / 1024)
	}

	// ---- host 级 CPU 核数与负载（供超开参考；不读 /proc 细节） ----
	numCPU := int32(runtime.NumCPU())
	goroutines := int32(runtime.NumGoroutine())
	if uptimeSeconds <= 0 {
		// gopsutil 拿不到创建时间时的兜底（包初始化即近似进程启动）。
		uptimeSeconds = int64(time.Since(processStartTime).Seconds())
	}

	c.JSON(http.StatusOK, gin.H{
		"collected_at": a.Now(),
		"process": gin.H{
			"cpu_percent": procCPUTotal,
			"rss_mb":      procRSSMB,
			"threads":     procThreads,
			"open_fds":    procFDs,
			"goroutines":  goroutines,
			"uptime_s":    uptimeSeconds,
			"go_version":  runtime.Version(),
			"num_cpu":     numCPU,
		},
		"go_heap": gin.H{
			"alloc_mb":        int64(ms.Alloc / 1024 / 1024),
			"sys_mb":          int64(ms.Sys / 1024 / 1024),
			"heap_inuse_mb":   int64(ms.HeapInuse / 1024 / 1024),
			"heap_idle_mb":    int64(ms.HeapIdle / 1024 / 1024),
			"gc_pause_ns_p99": gcPauseP99(&ms),
		},
		"db_pool": gin.H{
			"max_open":        maxOpen,
			"open":            dbStats.OpenConnections,
			"in_use":          dbStats.InUse,
			"idle":            dbStats.Idle,
			"wait_count":      dbStats.WaitCount,
			"wait_duration_s": dbStats.WaitDuration.Seconds(),
		},
		"disk": gin.H{
			"path":         dataDir(),
			"used_percent": diskUsedPct,
			"total_gb":     diskTotalGB,
			"free_gb":      diskFreeGB,
		},
	})
}

// processStartTime 进程启动时间（单次探测结果缓存）。
var processStartTime = time.Now() // 进程启动即固化，误差可接受

// gcPauseP99 取最近一轮 GC 暂停分布近似值（简版：取最后 10 个 pause 均值）。
func gcPauseP99(ms *runtime.MemStats) float64 {
	n := 0
	sum := int64(0)
	for i := 0; i < len(ms.PauseNs); i++ {
		if ms.PauseNs[i] > 0 {
			sum += int64(ms.PauseNs[i])
			n++
			if n >= 10 {
				break
			}
		}
	}
	if n == 0 {
		return 0
	}
	return float64(sum/int64(n)) / 1e6 // ms
}

// dataDir 主控数据目录（磁盘占用参考起点）：优先 KVCLOUD_DATA_DIR，退到工作目录。
func dataDir() string {
	if d := os.Getenv("KVCLOUD_DATA_DIR"); d != "" {
		return d
	}
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// diskUsage gopsutil 跨平台磁盘占用（含 Windows 之外的挂载点语义）。
func diskUsage(path string) (*disk.UsageStat, error) {
	return disk.Usage(path)
}
