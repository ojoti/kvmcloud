package agentlib

// 虚拟机运行时操作（v0.9.1）：补齐此前 Control Plane 已下发但 Agent 未实现的
// 任务类型 —— 重置密码 / 变配 / 迁移 / 回收 / 恢复 / 带宽 / 安全组 / 卷快照。
//
// 设计原则（与既有 agentlib 一致）：
//   - 只经 Runner 白名单命令执行（virsh / qemu-img / tc / nft / rbd 需在
//     qos.go 的白名单里），参数列表执行不经 shell；
//   - 域名由 VMID 生成（DomainName），所有外部输入先过类型校验
//     （端口/整数/枚举/MAC 白名单/netip 解析）；
//   - 幂等：重复执行不报错（域已定义/已运行/快照已存在均有兜底）；
//   - 失败返回可读原因，由调用方回报控制面置 error 并回滚状态。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

var ErrMigrationOutcomeUnknown = errors.New("migration outcome unknown")

// macRe 规范 MAC（52:54:00:xx:xx:xx 或任意 6 段十六进制）。
var macRe = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)

// FindTap 按 MAC 在域内定位 tap/bridge 设备名（virsh domiflist）。
// 返回空串表示未找到（调用方据此给出明确原因）。
func (p *Provisioner) FindTap(vmID, mac string) (string, error) {
	mac = strings.ToLower(strings.TrimSpace(mac))
	if mac == "" {
		return "", nil
	}
	if !macRe.MatchString(mac) {
		return "", fmt.Errorf("MAC 格式非法: %q", mac)
	}
	out, err := p.R.Run("virsh", "domiflist", DomainName(vmID))
	if err != nil {
		return "", fmt.Errorf("查询域网卡失败: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		// 列：Interface Type Source Model MAC
		if len(f) >= 5 && strings.ToLower(f[len(f)-1]) == mac {
			return f[0], nil
		}
	}
	return "", nil
}

// Resize 变配：vCPU / 内存 / 磁盘。
//
//   - vCPU：virsh setvcpus --maximum + --config（热加 vCPU 需 guest 支持，
//     这里保守用 --config 保证重启后生效，并尽量 --live 尝试）；
//   - 内存：setmaxmem + setmem（--config，气球设备在域 XML 中已配置）；
//   - 磁盘：qemu-img resize 系统盘（只允许扩容，缩容直接拒绝）。
//
// 全部为声明式设置，重复执行安全（相同值不报错）。
func (p *Provisioner) Resize(vmID string, vcpus, memMiB, diskGiB int64) error {
	if vcpus <= 0 || memMiB <= 0 || diskGiB <= 0 {
		return fmt.Errorf("变配参数必须为正（vcpus=%d mem=%d disk=%d）", vcpus, memMiB, diskGiB)
	}
	dom := DomainName(vmID)
	if _, err := p.R.Run("virsh", "dominfo", dom); err != nil {
		return fmt.Errorf("域不存在: %w", err)
	}

	// vCPU：先抬 maximum 再设当前值，顺序不可颠倒。
	if _, err := p.R.Run("virsh", "setvcpus", dom, strconv.FormatInt(vcpus, 10),
		"--maximum", "--config"); err != nil {
		return fmt.Errorf("设置最大 vCPU 失败: %w", err)
	}
	if _, err := p.R.Run("virsh", "setvcpus", dom, strconv.FormatInt(vcpus, 10),
		"--config", "--guest"); err != nil {
		// guest 侧热插拔可能不支持（无 qemu-ga / 未启用 hotplug）：不致命。
		if _, err2 := p.R.Run("virsh", "setvcpus", dom, strconv.FormatInt(vcpus, 10), "--config"); err2 != nil {
			return fmt.Errorf("设置 vCPU 失败: %w", err2)
		}
	}

	// 内存：KiB 单位；先 maxmem 后 current。
	memKiB := strconv.FormatInt(memMiB*1024, 10)
	if _, err := p.R.Run("virsh", "setmaxmem", dom, memKiB, "--config"); err != nil {
		return fmt.Errorf("设置最大内存失败: %w", err)
	}
	if _, err := p.R.Run("virsh", "setmem", dom, memKiB, "--config"); err != nil {
		return fmt.Errorf("设置内存失败: %w", err)
	}

	// 磁盘：只扩容。
	disk := filepath.Join(p.DataDir, "vms", vmID, "disk.qcow2")
	st, err := os.Stat(disk)
	if err == nil {
		want := diskGiB * 1024 * 1024 * 1024
		if st.Size() >= want {
			return nil // 已满足（qcow2 虚拟大小可能大于文件大小，按扩容语义放行）
		}
	}
	if _, err := p.R.Run("qemu-img", "resize", disk, fmt.Sprintf("%dG", diskGiB)); err != nil {
		return fmt.Errorf("扩容系统盘失败: %w", err)
	}
	return nil
}

// ResetPassword 通过 QEMU Guest Agent 重置来宾用户密码。
//
// 前置：VM 内需安装并运行 qemu-guest-agent（多数云镜像自带）。未安装时
// 返回明确错误，由控制面把任务置 failed 并提示用户改用重装/重新注入。
// 密码经 virsh qemu-agent-command 的 JSON 传递（参数列表执行，不经 shell）。
func (p *Provisioner) ResetPassword(vmID, username, password string) error {
	if strings.TrimSpace(username) == "" || password == "" {
		return fmt.Errorf("用户名与密码必填")
	}
	// 用户名限制为常见安全字符集（进入 JSON 字符串，仍需避免控制字符）。
	if !regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,31}$`).MatchString(username) {
		return fmt.Errorf("用户名非法: %q", username)
	}
	dom := DomainName(vmID)
	// JSON 转义：只保留可打印字符，拒绝引号/反斜杠/控制字符。
	if strings.ContainsAny(password, "\"\\\n\r\t") || len(password) > 128 {
		return fmt.Errorf("密码含非法字符或过长")
	}
	cmd := fmt.Sprintf(`{"execute":"guest-set-user-password","arguments":{"username":%q,"password":%q,"crypted":false}}`,
		username, password)
	if _, err := p.R.Run("virsh", "qemu-agent-command", dom, cmd); err != nil {
		return fmt.Errorf("guest agent 不可用（VM 内需安装 qemu-guest-agent）: %w", err)
	}
	return nil
}

// Migrate 热迁移到目标主机。
//
// 仅支持共享存储场景（NFS/Ceph 等），本地盘迁移返回明确错误 —— 跨主机
// 复制本地盘属独立工程（需 blockcopy/rsync 通道），不在本次范围。
// targetURI 形如 qemu+ssh://root@host/system；由控制面按目标节点生成。
func (p *Provisioner) Migrate(vmID, targetURI string) error {
	if p.R == nil {
		return fmt.Errorf("migration is not configured")
	}
	if !strings.HasPrefix(targetURI, "qemu+ssh://") && !strings.HasPrefix(targetURI, "qemu+tcp://") &&
		!strings.HasPrefix(targetURI, "qemu+tls://") {
		return fmt.Errorf("迁移目标地址非法: %q", targetURI)
	}
	dom := DomainName(vmID)
	sourceExists, err := libvirtDomainListed(p.R, dom)
	if err != nil {
		return fmt.Errorf("%w: cannot verify source domain: %v", ErrMigrationOutcomeUnknown, err)
	}
	targetExists, err := remoteLibvirtDomainListed(p.R, targetURI, dom)
	if err != nil {
		return fmt.Errorf("%w: cannot verify target domain: %v", ErrMigrationOutcomeUnknown, err)
	}
	if !sourceExists {
		if targetExists {
			return nil
		}
		return fmt.Errorf("%w: domain is absent from source and target", ErrMigrationOutcomeUnknown)
	}
	if targetExists {
		return fmt.Errorf("%w: domain is defined on both source and target", ErrMigrationOutcomeUnknown)
	}
	state, err := p.R.Run("virsh", "domstate", dom)
	if err != nil {
		return fmt.Errorf("cannot verify libvirt domain state: %w", err)
	}
	mode := "--live"
	if libvirtDomainStopped(state) {
		mode = "--offline"
	} else if !libvirtDomainActive(state) {
		return fmt.Errorf("unrecognized libvirt domain state")
	}
	_, migrateErr := p.R.Run("virsh", "migrate", mode, "--persistent", "--undefinesource",
		"--verbose", dom, targetURI)
	sourceExists, sourceErr := libvirtDomainListed(p.R, dom)
	targetExists, targetErr := remoteLibvirtDomainListed(p.R, targetURI, dom)
	if sourceErr != nil || targetErr != nil {
		return fmt.Errorf("%w: cannot verify source/target after migration", ErrMigrationOutcomeUnknown)
	}
	if !sourceExists && targetExists {
		return nil
	}
	if sourceExists && !targetExists && migrateErr != nil {
		return fmt.Errorf("迁移失败（本地盘不支持热迁移，需共享存储）: %w", migrateErr)
	}
	if migrateErr != nil {
		return fmt.Errorf("%w: %v", ErrMigrationOutcomeUnknown, migrateErr)
	}
	return fmt.Errorf("%w: source/target domain state is inconsistent", ErrMigrationOutcomeUnknown)
}

func remoteLibvirtDomainListed(r Runner, targetURI, domain string) (bool, error) {
	listed, err := r.Run("virsh", "-c", targetURI, "list", "--all", "--name")
	if err != nil {
		return false, fmt.Errorf("cannot verify target domain list: %w", err)
	}
	return domainInList(listed, domain), nil
}

// Recycle 回收虚拟机：停止并取消定义（保留磁盘文件，便于恢复）。
func (p *Provisioner) Recycle(vmID string) error {
	if p.R == nil {
		return fmt.Errorf("recycle is not configured")
	}
	dom := DomainName(vmID)
	listed, err := libvirtDomainListed(p.R, dom)
	if err != nil {
		return err
	}
	if !listed {
		// Only an authoritative --all listing can establish that the domain is absent.
		return nil
	}
	state, err := p.R.Run("virsh", "domstate", dom)
	if err != nil {
		return fmt.Errorf("cannot verify libvirt domain state: %w", err)
	}
	if !libvirtDomainStopped(state) {
		if !libvirtDomainActive(state) {
			return fmt.Errorf("unrecognized libvirt domain state")
		}
		if _, err = p.R.Run("virsh", "destroy", dom); err != nil {
			return fmt.Errorf("cannot stop libvirt domain: %w", err)
		}
		state, err = p.R.Run("virsh", "domstate", dom)
		if err != nil {
			return fmt.Errorf("cannot verify stopped libvirt domain: %w", err)
		}
		if !libvirtDomainStopped(state) {
			return fmt.Errorf("libvirt domain did not stop")
		}
	}
	if _, err := p.R.Run("virsh", "undefine", dom, "--keep-all-storage",
		"--managed-save", "--nvram"); err != nil {
		if _, err2 := p.R.Run("virsh", "undefine", dom); err2 != nil {
			return fmt.Errorf("取消域定义失败: %w", err2)
		}
	}
	listed, err = libvirtDomainListed(p.R, dom)
	if err != nil {
		return err
	}
	if listed {
		return fmt.Errorf("libvirt domain remains defined after recycle")
	}
	return nil
}

func libvirtDomainListed(r Runner, domain string) (bool, error) {
	listed, err := r.Run("virsh", "list", "--all", "--name")
	if err != nil {
		return false, fmt.Errorf("cannot verify libvirt domain list: %w", err)
	}
	return domainInList(listed, domain), nil
}

func domainInList(listed, domain string) bool {
	for _, name := range strings.Split(listed, "\n") {
		if strings.TrimSpace(name) == domain {
			return true
		}
	}
	return false
}

func libvirtDomainStopped(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "shut off", "crashed":
		return true
	default:
		return false
	}
}

func libvirtDomainActive(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "running", "blocked", "paused", "shutdown", "in shutdown", "pmsuspended", "suspended":
		return true
	default:
		return false
	}
}

// Restore 从受管目录恢复域定义，已关机的实例不自动开机。
func (p *Provisioner) Restore(vmID, target string) error {
	if p.R == nil || p.DataDir == "" || !uuidRE.MatchString(vmID) || vmID != strings.ToLower(vmID) ||
		(target != "running" && target != "stopped") {
		return fmt.Errorf("restore_payload_invalid")
	}
	dir, exists, err := p.vmDataDir(vmID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("managed_vm_directory_missing")
	}
	xmlPath := filepath.Join(dir, "domain.xml")
	if info, err := os.Lstat(xmlPath); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("managed_domain_xml_unavailable")
	}
	if info, err := os.Lstat(filepath.Join(dir, "disk.qcow2")); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("managed_root_disk_unavailable")
	}
	dom := DomainName(vmID)
	listed, err := libvirtDomainListed(p.R, dom)
	if err != nil {
		return err
	}
	if !listed {
		if _, err := p.R.Run("virsh", "define", xmlPath); err != nil {
			return fmt.Errorf("重新定义域失败: %w", err)
		}
	}
	if target == "running" {
		return p.ensureRunning(dom)
	}
	state, err := p.R.Run("virsh", "domstate", dom)
	if err != nil || !strings.EqualFold(strings.TrimSpace(state), "shut off") {
		return fmt.Errorf("vm_not_stopped")
	}
	return nil
}

// Purge 删除已取消定义的 VM 及仅位于 Agent 数据根目录中的文件。
// VM ID 必须是规范 UUID；无法确认域已停机/取消定义或路径安全时拒绝删除。
func (p *Provisioner) Purge(vmID string) error {
	if !uuidRE.MatchString(vmID) || vmID != strings.ToLower(vmID) {
		return fmt.Errorf("vm id must be a canonical UUID")
	}
	if p.R == nil || p.DataDir == "" {
		return fmt.Errorf("purge is not configured")
	}
	vmDir, exists, err := p.vmDataDir(vmID)
	if err != nil {
		return err
	}
	dom := DomainName(vmID)
	found, err := libvirtDomainListed(p.R, dom)
	if err != nil {
		return err
	}
	if found {
		state, err := p.R.Run("virsh", "domstate", dom)
		if err != nil {
			return fmt.Errorf("cannot verify libvirt domain state: %w", err)
		}
		if !libvirtDomainStopped(state) {
			if !libvirtDomainActive(state) {
				return fmt.Errorf("unrecognized libvirt domain state")
			}
			if _, err = p.R.Run("virsh", "destroy", dom); err != nil {
				return fmt.Errorf("cannot stop libvirt domain: %w", err)
			}
			state, err = p.R.Run("virsh", "domstate", dom)
			if err != nil {
				return fmt.Errorf("cannot verify stopped libvirt domain: %w", err)
			}
			if !libvirtDomainStopped(state) {
				return fmt.Errorf("libvirt domain did not stop")
			}
		}
		if _, err = p.R.Run("virsh", "undefine", dom, "--keep-all-storage", "--keep-nvram"); err != nil {
			return fmt.Errorf("cannot undefine libvirt domain: %w", err)
		}
		found, err = libvirtDomainListed(p.R, dom)
		if err != nil {
			return err
		}
		if found {
			return fmt.Errorf("libvirt domain remains defined after purge")
		}
	}

	if exists {
		if err := os.RemoveAll(vmDir); err != nil {
			return fmt.Errorf("cannot remove managed VM data: %w", err)
		}
	}
	return nil
}

func (p *Provisioner) vmDataDir(vmID string) (string, bool, error) {
	dataRoot, err := filepath.Abs(filepath.Clean(p.DataDir))
	if err != nil {
		return "", false, err
	}
	dataRoot, err = filepath.EvalSymlinks(dataRoot)
	if err != nil {
		return "", false, fmt.Errorf("cannot resolve Agent data root")
	}
	vmRoot := filepath.Join(dataRoot, "vms")
	rootInfo, err := os.Lstat(vmRoot)
	if os.IsNotExist(err) {
		return filepath.Join(vmRoot, vmID), false, nil
	}
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", false, fmt.Errorf("VM data root is not a managed directory")
	}
	vmDir := filepath.Join(vmRoot, vmID)
	if filepath.Dir(vmDir) != vmRoot {
		return "", false, fmt.Errorf("VM data path escapes Agent data root")
	}
	info, err := os.Lstat(vmDir)
	if os.IsNotExist(err) {
		return vmDir, false, nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false, fmt.Errorf("VM data path is not a managed directory")
	}
	resolved, err := filepath.EvalSymlinks(vmDir)
	if err != nil {
		return "", false, fmt.Errorf("cannot resolve VM data path")
	}
	rel, err := filepath.Rel(vmRoot, resolved)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false, fmt.Errorf("VM data path escapes Agent data root")
	}
	return vmDir, true, nil
}

const maxPolicyKbps = 1_000_000_000_000

// SetBandwidth 按 MAC 定位 tap 并应用/更新 HTB（min=保障，max=上限）。
func (p *Provisioner) SetBandwidth(vmID, mac string, minKbps, maxKbps int64) error {
	if minKbps < 0 || maxKbps < 1 || maxKbps < minKbps || maxKbps > maxPolicyKbps {
		return fmt.Errorf("invalid_bandwidth_spec")
	}
	tap, err := p.FindTap(vmID, mac)
	if err != nil {
		return err
	}
	if tap == "" {
		return fmt.Errorf("未找到 MAC %s 对应的 tap 设备（VM 可能未运行）", mac)
	}
	// HTB 不接受 rate=0。1 Kbps 仅用于本机调度，不计入客户保障或共享池预留。
	rate := max(minKbps, 1)
	q := QoSApplier{R: p.R}
	return q.ApplyQoS(tap, rate, maxKbps)
}

// SetSecurityGroups 按 MAC 定位 tap 并应用安全组规则集（声明式收敛）。
func (p *Provisioner) SetSecurityGroups(vmID, mac string, rules []SecGroupRule) error {
	tap, err := p.FindTap(vmID, mac)
	if err != nil {
		return err
	}
	if tap == "" {
		return fmt.Errorf("未找到 MAC %s 对应的 tap 设备（VM 可能未运行）", mac)
	}
	n := &NftApplier{R: p.R, ConfDir: filepath.Join(p.DataDir, "nft")}
	return n.ApplySecurityGroups(tap, rules)
}

// RootSnapshot 仅操作平台托管的离线系统盘。重投时先确认目标快照是否已经就绪。
func (p *Provisioner) RootSnapshot(vmID, snapshotID string, deleting bool) error {
	if !uuidRE.MatchString(vmID) || !uuidRE.MatchString(snapshotID) || p.DataDir == "" {
		return fmt.Errorf("invalid managed snapshot target")
	}
	dir, exists, err := p.vmDataDir(vmID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("managed VM directory missing")
	}
	disk := filepath.Join(dir, "disk.qcow2")
	st, err := os.Lstat(disk)
	if err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("managed root disk unavailable")
	}
	state, err := p.R.Run("virsh", "domstate", DomainName(vmID))
	if err != nil {
		return fmt.Errorf("cannot verify VM state: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(state), "shut off") {
		return fmt.Errorf("vm_not_stopped")
	}
	snapshots, err := p.rootDiskSnapshots(disk)
	if err != nil {
		return err
	}
	found := false
	for _, snap := range snapshots {
		if snap.Name == snapshotID {
			found = true
			break
		}
	}
	if found == !deleting {
		return nil
	}
	flag := "-c"
	if deleting {
		flag = "-d"
	}
	_, err = p.R.Run("qemu-img", "snapshot", flag, snapshotID, disk)
	return err
}

type diskSnapshot struct {
	Name string `json:"name"`
}

func (p *Provisioner) rootDiskSnapshots(disk string) ([]diskSnapshot, error) {
	out, err := p.R.Run("qemu-img", "info", "--output=json", disk)
	if err != nil {
		return nil, fmt.Errorf("read root disk snapshots: %w", err)
	}
	var info struct {
		Format    string         `json:"format"`
		Snapshots []diskSnapshot `json:"snapshots"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil || info.Format != "qcow2" {
		return nil, fmt.Errorf("invalid qcow2 disk metadata")
	}
	return info.Snapshots, nil
}

// VolumeSnapshot 创建卷快照（qcow2 内置快照或 rbd snap）。
//
// backend: qcow2（默认）| rbd。qcow2 用 qemu-img snapshot -c <name>；
// rbd 用 rbd snap create <pool>/<image>@<name>（需 ceph 客户端，白名单外则报错）。
func VolumeSnapshot(backend, volumeRef, snapshotName string) error {
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`).MatchString(snapshotName) {
		return fmt.Errorf("快照名非法: %q", snapshotName)
	}
	switch backend {
	case "", "qcow2":
		if _, err := os.Stat(volumeRef); err != nil {
			return fmt.Errorf("卷文件不存在: %w", err)
		}
		r := ExecRunner{}
		if _, err := r.Run("qemu-img", "snapshot", "-c", snapshotName, volumeRef); err != nil {
			return fmt.Errorf("创建 qcow2 快照失败: %w", err)
		}
		return nil
	case "rbd":
		// rbd 不在白名单内：明确失败并给出运维路径（避免白名单被悄悄放宽）。
		return fmt.Errorf("rbd 快照需要 rbd 命令在 Agent 白名单内（当前未开放），请改用 qcow2 后端或联系运维")
	default:
		return fmt.Errorf("不支持的卷后端: %q", backend)
	}
}

// RemoveVolumeSnapshot 删除卷快照（幂等：不存在视为成功）。
func RemoveVolumeSnapshot(backend, volumeRef, snapshotName string) error {
	switch backend {
	case "", "qcow2":
		r := ExecRunner{}
		out, err := r.Run("qemu-img", "snapshot", "-d", snapshotName, volumeRef)
		if err != nil && !strings.Contains(out, "does not exist") {
			return fmt.Errorf("删除 qcow2 快照失败: %w", err)
		}
		return nil
	case "rbd":
		return fmt.Errorf("rbd 快照需 rbd 命令在白名单内（当前未开放）")
	default:
		return fmt.Errorf("不支持的卷后端: %q", backend)
	}
}

// EgressBytes 读取域内网卡的累计出向字节（virsh domstats --interface）。
//
// 返回求和值（多网卡累加）。libvirt 未上报（qemu 版本差异）时返回 0 与 nil，
// 由调用方按"无增量"处理，避免计费引擎因读取失败而误判。
func (p *Provisioner) EgressBytes(vmID string) (int64, error) {
	out, err := p.R.Run("virsh", "domstats", "--interface", DomainName(vmID))
	if err != nil {
		return 0, err
	}
	var total int64
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		// 形如：net.0.tx.bytes=12345（tx = 从 VM 视角发出 = 出向）
		const key = ".tx.bytes="
		idx := strings.Index(line, key)
		if idx < 0 {
			continue
		}
		val := line[idx+len(key):]
		n, perr := strconv.ParseInt(val, 10, 64)
		if perr == nil && n >= 0 {
			total += n
		}
	}
	return total, nil
}

// ListDomains 列出本节点 kvmcloud 域对应的 VMID（供用量采集遍历）。
// 只返回 kvmcloud-<uuid> 形式的域，忽略运维手工创建的其他域。
func (p *Provisioner) ListDomains() ([]string, error) {
	out, err := p.R.Run("virsh", "list", "--all", "--name")
	if err != nil {
		return nil, fmt.Errorf("列举域失败: %w", err)
	}
	const prefix = "kvmcloud-"
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || !strings.HasPrefix(name, prefix) {
			continue
		}
		id := strings.TrimPrefix(name, prefix)
		if _, perr := uuid.Parse(id); perr == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// ValidateIPv4 校验 IPv4 字符串（供 NAT/地址相关入参复用）。
func ValidateIPv4(s string) error {
	addr, err := netip.ParseAddr(s)
	if err != nil || !addr.Is4() {
		return fmt.Errorf("非法 IPv4: %q", s)
	}
	return nil
}
