package agentlib

// 命令执行器（vm.reinstall / vm.power）：由控制面 outbox 命令通道下发
//（internal/coreapi/agent_commands.go），payload 全部为 ID/枚举/整数/URL 形态。
//
// 重装语义（保留 IP 与账本，系统盘由镜像重建）：
//	前置校验（shut off）→ dumpxml 留档 → undefine → 旧盘备份（.bak）
//	→ 镜像就绪（ImagePipeline：下载/校验/转换，幂等）→ 新 qcow2（backing file）
//	→ re-define 原 XML → 保持 stopped；成功后清理备份，失败原路恢复。
//
// 幂等性：重跑 = 再次重建盘（语义安全）；镜像 Prepare 产物已存在即跳过下载。
// 安全模型沿用 qos.go/imagepipeline.go：virsh/qemu-img 白名单二进制 + 参数列表，
// 不经 shell；XML 来自本机 dumpxml（非租户输入），路径均由 DataDir 前缀构造。

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ReinstallImageSource 重装镜像来源（二选一）：
// URL = 控制面解析的下载直链（走 ImagePipeline 全套校验）；
// PoolRef = 节点与控制面共享镜像池时的池内相对路径（images/<uuid>.qcow2）。
type ReinstallImageSource struct {
	URL          string
	PoolRef      string
	SHA256       string
	Format       string
	SizeBytes    int64
	SizeLimit    int64
	AllowDomains []string
	OSType       string
	Ready        bool // 控制面已解析到可执行来源
}

// ReinstallSpec 一次重装命令的参数（对应控制面 vm.reinstall 事件富化 payload）。
type ReinstallSpec struct {
	VMID        string
	Image       ReinstallImageSource
	RootDiskGIB int64 // 0 = 继承 backing 镜像的虚拟大小
}

// reinstallBackupSuffix 旧系统盘备份后缀（成功后删除，失败原路恢复）。
const reinstallBackupSuffix = ".bak"

// Reinstall 重装系统盘；成功返回时域已重新定义且处于 stopped 状态。
func (p *Provisioner) Reinstall(spec ReinstallSpec, img *ImagePipeline) error {
	if spec.VMID == "" {
		return fmt.Errorf("vm_id 缺失")
	}
	if !spec.Image.Ready || (spec.Image.URL == "" && spec.Image.PoolRef == "") {
		return fmt.Errorf("reinstall_image_unavailable")
	}
	dom := DomainName(spec.VMID)
	vmDir := filepath.Join(p.DataDir, "vms", spec.VMID)
	disk := filepath.Join(vmDir, "disk.qcow2")
	backup := disk + reinstallBackupSuffix
	xmlFile := filepath.Join(vmDir, "domain.xml")

	// 1) 前置：必须 shut off（running/idle → 控制面状态机未收敛，拒绝执行）。
	stateOut, stateErr := p.R.Run("virsh", "domstate", dom)
	if stateErr != nil {
		// 域缺失：上次重试可能在 undefine 后中断——若留档 XML 存在则继续换盘。
		if _, statErr := os.Stat(xmlFile); statErr != nil {
			return fmt.Errorf("查询域状态失败: %w", stateErr)
		}
	} else if !strings.Contains(strings.ToLower(stateOut), "shut off") {
		return fmt.Errorf("vm_not_stopped: %s", strings.TrimSpace(stateOut))
	}

	// 2) 留档域配置（幂等重试时复用上次 dumpxml）。
	if _, err := os.Stat(xmlFile); err != nil {
		out, err := p.R.Run("virsh", "dumpxml", dom)
		if err != nil {
			return fmt.Errorf("导出域配置失败: %w", err)
		}
		if err := os.MkdirAll(vmDir, 0o755); err != nil {
			return fmt.Errorf("创建数据目录失败: %w", err)
		}
		if err := os.WriteFile(xmlFile, []byte(out), 0o600); err != nil {
			return fmt.Errorf("保存域配置失败: %w", err)
		}
	}

	// 3) 镜像就绪（下载/校验/转换，幂等）：先于 undefine 失败可无损退出。
	imgPipeline := img
	if imgPipeline == nil {
		imgPipeline = &ImagePipeline{R: p.R, DataDir: filepath.Join(p.DataDir, "images")}
	}
	pull := ImagePullSpec{
		Name:         "reinstall-" + spec.VMID,
		OSType:       spec.Image.OSType,
		Format:       spec.Image.Format,
		DownloadURL:  spec.Image.URL,
		SHA256:       spec.Image.SHA256,
		SizeLimit:    spec.Image.SizeLimit,
		AllowDomains: spec.Image.AllowDomains,
	}
	var imagePath string
	if spec.Image.URL != "" {
		path, err := imgPipeline.Prepare(pull)
		if err != nil {
			return fmt.Errorf("reinstall_image_unavailable: %w", err)
		}
		imagePath = path
	} else {
		// 共享镜像池引用：storage_ref 的 "images/<uuid>.qcow2" 相对 Agent 数据根
		// 目录（与 ImagePipeline 的 DataDir/images 池同根），仅允许池内相对路径。
		clean := filepath.Clean(spec.Image.PoolRef)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return fmt.Errorf("reinstall_image_unavailable: pool_ref 非法 %q", spec.Image.PoolRef)
		}
		imagePath = filepath.Join(p.DataDir, clean)
		if _, err := os.Stat(imagePath); err != nil {
			return fmt.Errorf("reinstall_image_unavailable: 共享池镜像缺失 %q", spec.Image.PoolRef)
		}
	}

	// 4) undefine + 换盘：任何失败原路恢复（备份盘回移 + re-define 留档 XML）。
	// 幂等重试场景：dom 可能在上次中断时已被 undefine——留档 XML 存在即容忍
	// "domain not found"，继续换盘。
	if _, err := p.R.Run("virsh", "undefine", dom); err != nil && stateErr == nil {
		return fmt.Errorf("取消域定义失败: %w", err)
	}
	restore := func() {
		_, _ = p.R.Run("virsh", "define", xmlFile) // 尽力恢复域定义
	}
	_ = os.Remove(backup)
	if err := os.Rename(disk, backup); err != nil {
		if _, statErr := os.Stat(disk); statErr != nil {
			return fmt.Errorf("系统盘缺失且无旧盘可备份: %w", statErr)
		}
		restore()
		return fmt.Errorf("备份旧系统盘失败: %w", err)
	}
	args := []string{"create", "-f", "qcow2", "-F", "qcow2", "-b", imagePath, disk}
	if spec.RootDiskGIB > 0 {
		args = append(args, fmt.Sprintf("%dG", spec.RootDiskGIB))
	}
	if _, err := p.R.Run("qemu-img", args...); err != nil {
		_ = os.Rename(backup, disk)
		restore()
		return fmt.Errorf("创建新系统盘失败: %w", err)
	}
	if _, err := p.R.Run("virsh", "define", xmlFile); err != nil {
		_ = os.Rename(backup, disk)
		restore()
		return fmt.Errorf("重新定义域失败: %w", err)
	}
	_ = os.Remove(backup) // 成功：清理旧盘备份
	return nil
}

// PowerAction 电源动作（start|stop|reboot；hard=true 时 stop/reboot 使用 destroy
// 强制断电）。返回执行后的域状态（running|stopped|error），供回报收敛 VM 状态。
func (p *Provisioner) PowerAction(vmID, action string, hard bool) (string, error) {
	dom := DomainName(vmID)
	stateOut, err := p.R.Run("virsh", "domstate", dom)
	if err != nil {
		return "error", fmt.Errorf("查询域状态失败: %w", err)
	}
	running := strings.Contains(strings.ToLower(stateOut), "running") ||
		strings.Contains(strings.ToLower(stateOut), "idle") ||
		strings.Contains(strings.ToLower(stateOut), "paused")
	switch action {
	case "start":
		if err := p.ensureRunning(dom); err != nil {
			return "error", err
		}
		return "running", nil
	case "stop":
		if !running {
			return "stopped", nil
		}
		cmd := "shutdown"
		if hard {
			cmd = "destroy"
		}
		if _, err := p.R.Run("virsh", cmd, dom); err != nil {
			return "error", fmt.Errorf("关闭域失败: %w", err)
		}
		if hard {
			return "stopped", nil
		}
		// ACPI 优雅关机：等待状态收敛（上限 ~30s），超时按 error 回报由租户重试。
		for i := 0; i < 10; i++ {
			out, err := p.R.Run("virsh", "domstate", dom)
			if err != nil {
				return "error", err
			}
			if !strings.Contains(strings.ToLower(out), "running") &&
				!strings.Contains(strings.ToLower(out), "idle") {
				return "stopped", nil
			}
			sleepFor(3)
		}
		return "error", fmt.Errorf("acpi 关机超时，可改用强制关机")
	case "reboot":
		if hard {
			if _, err := p.R.Run("virsh", "destroy", dom); err != nil {
				return "error", fmt.Errorf("强制断电失败: %w", err)
			}
			if err := p.ensureRunning(dom); err != nil {
				return "error", err
			}
			return "running", nil
		}
		if !running {
			return "stopped", nil
		}
		if _, err := p.R.Run("virsh", "reboot", dom); err != nil {
			return "error", fmt.Errorf("重启域失败: %w", err)
		}
		return "running", nil
	default:
		return "error", fmt.Errorf("unsupported_action")
	}
}

// sleepFor 测试可替换的秒级休眠（ACPI 收敛轮询）。
var sleepFor = func(seconds int) { time.Sleep(time.Duration(seconds) * time.Second) }
