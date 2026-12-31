package agentlib

// 命令执行器（vm.reinstall / vm.power）：由控制面 outbox 命令通道下发
//（internal/coreapi/agent_commands.go），payload 全部为 ID/枚举/整数/URL 形态。
//
// 重装语义（保留 IP 与账本，系统盘由镜像重建）：
//	前置校验（shut off、无快照）→ dumpxml 留档 → 镜像就绪
//	→ undefine → 旧盘备份（.bak）→ 新 qcow2（backing file）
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
	if p.R == nil || p.DataDir == "" || !uuidRE.MatchString(spec.VMID) || spec.VMID != strings.ToLower(spec.VMID) {
		return fmt.Errorf("reinstall_payload_invalid")
	}
	if !spec.Image.Ready || (spec.Image.URL == "" && spec.Image.PoolRef == "") {
		return fmt.Errorf("reinstall_image_unavailable")
	}
	dom := DomainName(spec.VMID)
	vmDir, exists, err := p.vmDataDir(spec.VMID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("managed_vm_directory_missing")
	}
	disk := filepath.Join(vmDir, "disk.qcow2")
	backup := disk + reinstallBackupSuffix
	xmlFile := filepath.Join(vmDir, "domain.xml")
	// 进程可能在旧盘移走后中断。无法辨别哪份磁盘有效时，保留现场。
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		return fmt.Errorf("reinstall_backup_pending")
	}
	if info, err := os.Lstat(disk); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("managed_root_disk_unavailable")
	}
	xmlInfo, xmlErr := os.Lstat(xmlFile)
	if !os.IsNotExist(xmlErr) && (xmlErr != nil || !xmlInfo.Mode().IsRegular()) {
		return fmt.Errorf("managed_domain_xml_unavailable")
	}

	// 1) 前置：必须 shut off（running/idle → 控制面状态机未收敛，拒绝执行）。
	stateOut, stateErr := p.R.Run("virsh", "domstate", dom)
	if stateErr != nil {
		// 上次可能在 undefine 后中断，必须确认域确实不存在，不能把查询失败视为关机。
		listed, listErr := libvirtDomainListed(p.R, dom)
		if xmlErr != nil || listErr != nil || listed {
			return fmt.Errorf("查询域状态失败: %w", stateErr)
		}
	} else if !strings.EqualFold(strings.TrimSpace(stateOut), "shut off") {
		return fmt.Errorf("vm_not_stopped")
	}
	snapshots, err := p.rootDiskSnapshots(disk)
	if err != nil {
		return err
	}
	if len(snapshots) != 0 {
		return fmt.Errorf("root_snapshots_exist")
	}

	// 2) 留档域配置（幂等重试时复用上次 dumpxml）。
	if os.IsNotExist(xmlErr) {
		out, err := p.R.Run("virsh", "dumpxml", dom)
		if err != nil {
			return fmt.Errorf("导出域配置失败: %w", err)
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
		parts := strings.Split(filepath.ToSlash(spec.Image.PoolRef), "/")
		if len(parts) != 2 || parts[0] != "images" || !strings.HasSuffix(parts[1], ".qcow2") {
			return fmt.Errorf("reinstall_image_unavailable")
		}
		pool := filepath.Join(p.DataDir, "images")
		if info, err := os.Lstat(pool); err != nil || !info.IsDir() {
			return fmt.Errorf("reinstall_image_unavailable")
		}
		imagePath = filepath.Join(pool, parts[1])
		if info, err := os.Lstat(imagePath); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("reinstall_image_unavailable")
		}
	}

	// 4) undefine + 换盘：任何失败原路恢复（备份盘回移 + re-define 留档 XML）。
	if stateErr == nil {
		if _, err := p.R.Run("virsh", "undefine", dom); err != nil {
			return fmt.Errorf("取消域定义失败: %w", err)
		}
	}
	backedUp := false
	restore := func(cause error) error {
		if backedUp {
			if err := os.Rename(backup, disk); err != nil {
				// 旧盘仍留在 .bak，不能将未完成的新盘重新挂回。
				return fmt.Errorf("reinstall_backup_pending")
			}
		}
		if _, err := p.R.Run("virsh", "define", xmlFile); err != nil {
			return fmt.Errorf("reinstall_domain_restore_failed")
		}
		return cause
	}
	// 镜像准备可能耗时很长；运行中的域即便 undefine 成功也可能仍为 transient。
	listed, err := libvirtDomainListed(p.R, dom)
	if err != nil || listed {
		return restore(fmt.Errorf("vm_not_stopped"))
	}
	if err := os.Rename(disk, backup); err != nil {
		return restore(fmt.Errorf("备份旧系统盘失败: %w", err))
	}
	backedUp = true
	args := []string{"create", "-f", "qcow2", "-F", "qcow2", "-b", imagePath, disk}
	if spec.RootDiskGIB > 0 {
		args = append(args, fmt.Sprintf("%dG", spec.RootDiskGIB))
	}
	if _, err := p.R.Run("qemu-img", args...); err != nil {
		return restore(fmt.Errorf("创建新系统盘失败: %w", err))
	}
	if info, err := os.Lstat(disk); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return restore(fmt.Errorf("managed_root_disk_unavailable"))
	}
	if _, err := p.R.Run("virsh", "define", xmlFile); err != nil {
		return restore(fmt.Errorf("重新定义域失败: %w", err))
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
