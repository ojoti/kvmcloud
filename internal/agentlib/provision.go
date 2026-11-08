package agentlib

// 建机执行：qcow2 系统盘准备 + libvirt 域定义/启动 + 启动后 QoS 应用。
//
// 依赖 virsh / qemu-img（ExecRunner 白名单），不经 shell。
// 幂等：域已定义则确保运行后直接成功（Agent 重试 / 控制面重复拉取均安全）。
// 失败语义：任何一步失败返回错误，由调用方回报控制面置 error 并释放四维预留；
// 重试 = 删除 VM 重新放置（容量账本在失败时已回滚）。

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ProvisionSpec 一次建机任务的参数（对应控制面 vm.create payload）。
type ProvisionSpec struct {
	VMID    string
	Name    string
	VCPUs   int32
	MemMB   int64
	DiskGB  int64
	MinKbps int64 // egress 保障带宽；0 = 无带宽策略
	MaxKbps int64 // egress 借用上限

	// —— v0.9.0：coreapi 建机链路 ——
	// MAC 由控制面下发（DB vm_nics.mac 的权威值）；空则回退 MACFromVMID。
	MAC string
	// PrivateIPv4 控制面声明式分配的地址（写入 cloud-init 静态网络配置）。
	PrivateIPv4 string
	// ImagePath 本地 qcow2 路径（镜像市场已就绪的产物）；空则用 BaseImage。
	ImagePath string
	// SSHPublicKeys 注入 cloud-init 的授权公钥（每行一个）。
	SSHPublicKeys []string
	// Bridge 覆盖 Provisioner.Bridge（按节点网络配置下发）。
	Bridge string
}

// Provisioner 建机执行器。
type Provisioner struct {
	R       Runner
	DataDir string // VM 数据根目录，默认 /var/lib/kvmcloud
	// BaseImage qcow2 基础镜像路径（backing file）；空 = 建机必失败并给出可操作错误。
	// 注意：本字段是节点级配置（agent.env），不是请求级 —— Provision 内部
	// 严禁把请求参数写回（v0.9.6 修复过"上一个请求的 ImagePath 残留"污染）。
	BaseImage string
	Bridge    string // 桥接网口，默认 virbr0（libvirt 默认 NAT 网络）
}

// vmNameRE 与控制面 CreateVM 的白名单一致：字母数字开头，._- 组合，≤64。
// Agent 侧重复校验是纵深：payload 即使绕过控制面（如中间人/旧版本富化），
// 也不能把任意字节写进 libvirt 域 XML。
var vmNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// uuidRE VMID 必须是 UUID（域名的唯一可信来源）。
var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// macRE 控制面下发的 MAC 形态（unicast，冒号分隔）。
var macRE = regexp.MustCompile(`^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){5}$`)

// validate 校验 spec 关键字段（Agent 侧白名单，防注入）。
func (s ProvisionSpec) validate() error {
	if !uuidRE.MatchString(s.VMID) {
		return fmt.Errorf("vm id 非法（须为 UUID）: %q", s.VMID)
	}
	if !vmNameRE.MatchString(s.Name) {
		return fmt.Errorf("vm name 非法（字母数字开头，._- 组合，≤64）: %q", s.Name)
	}
	if s.VCPUs < 1 || s.VCPUs > 4096 {
		return fmt.Errorf("vcpus 越界: %d", s.VCPUs)
	}
	if s.MemMB < 128 || s.MemMB > 16<<20 {
		return fmt.Errorf("memory 越界: %d MiB", s.MemMB)
	}
	if s.DiskGB < 1 || s.DiskGB > 1<<20 {
		return fmt.Errorf("disk 越界: %d GiB", s.DiskGB)
	}
	if s.MinKbps < 0 || s.MaxKbps < 0 || (s.MaxKbps > 0 && s.MaxKbps < s.MinKbps) {
		return fmt.Errorf("带宽区间非法: min=%d max=%d", s.MinKbps, s.MaxKbps)
	}
	if s.MAC != "" && !macRE.MatchString(s.MAC) {
		return fmt.Errorf("mac 形态非法: %q", s.MAC)
	}
	if s.Bridge != "" {
		if err := ValidateIface(s.Bridge); err != nil {
			return fmt.Errorf("bridge 非法: %w", err)
		}
	}
	if s.PrivateIPv4 != "" {
		ip := net.ParseIP(s.PrivateIPv4)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("private ipv4 非法: %q", s.PrivateIPv4)
		}
	}
	return nil
}

// MACFromVMID 由 VMID 确定性生成 52:54:00 前缀 MAC（重试/重建保持一致）。
func MACFromVMID(vmID string) string {
	sum := sha256.Sum256([]byte(vmID))
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", sum[0], sum[1], sum[2])
}

// DomainInterfaceAddress 回读域第一块网卡的 IPv4（virsh domifaddr，租约/DHCP
// 可能给出与控制面声明不同的地址）。解析不到返回空串（不算错误）。
func (p *Provisioner) DomainInterfaceAddress(dom string) (string, error) {
	out, err := p.R.Run("virsh", "domifaddr", dom, "--source", "lease")
	if err != nil {
		return "", err
	}
	// 输出形如：
	//  Name       MAC address          Protocol     Address
	//  vnet3      52:54:00:aa:bb:cc    ipv4         192.168.122.10/24
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for _, f := range fields {
			if !strings.Contains(f, ".") || !strings.Contains(f, "/") {
				continue
			}
			addr, _, ok := strings.Cut(f, "/")
			if ok && net.ParseIP(addr) != nil && net.ParseIP(addr).To4() != nil {
				return addr, nil
			}
		}
	}
	return "", nil
}

// DomainName libvirt 域名：kvmcloud-<vm_id>（全局唯一，避免重名冲突）。
func DomainName(vmID string) string { return "kvmcloud-" + vmID }

// Provision 建机（幂等）。成功返回时域处于 running 状态。
func (p *Provisioner) Provision(spec ProvisionSpec) error {
	// Agent 侧白名单（v0.9.6，C-03）：控制面校验之外的最后一道闸。
	if err := spec.validate(); err != nil {
		return err
	}
	dom := DomainName(spec.VMID)

	// 幂等：域已定义 → 确保运行即可
	if out, err := p.R.Run("virsh", "dominfo", dom); err == nil && out != "" {
		return p.ensureRunning(dom)
	}

	// 镜像来源优先级：spec.ImagePath（镜像市场产物）> 节点级 BaseImage。
	// ImagePath 是控制面按 local_images.storage_ref 解析出的本地绝对路径。
	// 局部变量：严禁写回 p.BaseImage —— Provisioner 跨请求共享，写回会把
	// 上一个请求的镜像路径污染到后续不带 ImagePath 的建机（M-10）。
	baseImage := p.BaseImage
	if spec.ImagePath != "" {
		if !filepath.IsAbs(spec.ImagePath) || strings.Contains(spec.ImagePath, "..") {
			return fmt.Errorf("image path 非法（须为本地绝对路径）: %q", spec.ImagePath)
		}
		baseImage = spec.ImagePath
	}
	if baseImage == "" {
		return fmt.Errorf("未配置基础镜像（agent.env 设置 AGENT_BASE_IMAGE=/path/to/base.qcow2 或在镜像市场准备镜像），无法创建系统盘")
	}
	if err := p.validateBaseImage(baseImage); err != nil {
		return err
	}

	disk, err := p.prepareDisk(spec, baseImage)
	if err != nil {
		return err
	}
	// cloud-init seed（SSH 公钥 + 静态 IP）；失败不阻断建机（仅告警路径由调用方记录）。
	if err := p.writeCloudInit(spec, disk); err != nil {
		return fmt.Errorf("生成 cloud-init 失败: %w", err)
	}

	xmlPath, err := p.writeDomainXML(spec, disk)
	if err != nil {
		return err
	}
	if _, err := p.R.Run("virsh", "define", xmlPath); err != nil {
		return fmt.Errorf("定义域失败: %w", err)
	}
	return p.ensureRunning(dom)
}

// ensureRunning 确保域处于运行状态（shut off 时启动）。
func (p *Provisioner) ensureRunning(dom string) error {
	state, err := p.R.Run("virsh", "domstate", dom)
	if err != nil {
		return fmt.Errorf("查询域状态失败: %w", err)
	}
	low := strings.ToLower(state)
	if strings.Contains(low, "running") || strings.Contains(low, "idle") {
		return nil
	}
	if _, err := p.R.Run("virsh", "start", dom); err != nil {
		return fmt.Errorf("启动域失败: %w", err)
	}
	return nil
}

// validateBaseImage 基础镜像须为本地绝对路径且不含路径穿越段
//（backing file 指向任意文件会让 VM 直接读宿主盘）。
func (p *Provisioner) validateBaseImage(path string) error {
	if !filepath.IsAbs(path) || strings.Contains(path, "..") {
		return fmt.Errorf("base image 非法（须为本地绝对路径）: %q", path)
	}
	return nil
}

// prepareDisk 准备系统盘：qcow2（有基础镜像时以 backing file 方式创建，秒级完成）。
// baseImage 由调用方传入（局部值，不落共享字段）。
//
// 坑（v1.1.1）：qcow2 的 backing file 必须 **不小于** 新盘的虚拟大小。
// 云镜像通常比用户申请的根盘小（Ubuntu cloudimg ≈ 3.5GiB，请求常是 8–40GiB），
// 直接 `qemu-img create -b <小镜像> disk <大容量>` 会成功返回，但超出 backing
// 的部分是不可访问的空洞 —— 表现为：域能启动、却没有分区表/内核，VM 永远拿不到
// IP、串口也没有输出。修复：先把 backing 扩容到目标大小，再建盘。
func (p *Provisioner) prepareDisk(spec ProvisionSpec, baseImage string) (string, error) {
	vmDir := filepath.Join(p.DataDir, "vms", spec.VMID)
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		return "", fmt.Errorf("创建数据目录失败: %w", err)
	}
	disk := filepath.Join(vmDir, "disk.qcow2")
	if _, err := os.Stat(disk); err == nil {
		return disk, nil // 重试场景：盘已存在
	}
	// 数值参数由调用方（控制面 pendingTask）约束为正数；此处仅拼 int64 格式化结果
	args := []string{"create", "-f", "qcow2"}
	if baseImage != "" {
		if err := p.ensureBaseImageCapacity(baseImage, spec.DiskGB); err != nil {
			return "", err
		}
		args = append(args, "-F", "qcow2", "-b", baseImage)
	}
	args = append(args, disk, fmt.Sprintf("%dG", spec.DiskGB))
	if _, err := p.R.Run("qemu-img", args...); err != nil {
		return "", fmt.Errorf("创建系统盘失败: %w", err)
	}
	return disk, nil
}

// ensureBaseImageCapacity 保证基础镜像的虚拟大小 ≥ 目标根盘大小。
// 只增不减（已足够时不动，避免无谓的元数据写入）。
func (p *Provisioner) ensureBaseImageCapacity(path string, diskGB int64) error {
	if diskGB <= 0 {
		return fmt.Errorf("根盘大小非法: %dG", diskGB)
	}
	out, err := p.R.Run("qemu-img", "info", "-U", "--output=json", path)
	if err != nil {
		return fmt.Errorf("读取基础镜像信息失败: %w", err)
	}
	var info struct {
		VirtualSize int64 `json:"virtual-size"`
	}
	if err := json.Unmarshal([]byte(out), &info); err != nil {
		return fmt.Errorf("解析基础镜像信息失败: %w", err)
	}
	want := diskGB << 30
	if info.VirtualSize >= want {
		return nil
	}
	if _, err := p.R.Run("qemu-img", "resize", path, fmt.Sprintf("%dG", diskGB)); err != nil {
		return fmt.Errorf("扩容基础镜像到 %dG 失败: %w", diskGB, err)
	}
	return nil
}

// ApplyQoS 域启动后按 MAC 定位 tap 设备并应用 HTB（rate=min，ceil=max）。
// 无带宽策略（min=0）时跳过；QoS 失败不影响 VM 运行状态，由调用方记日志。
func (p *Provisioner) ApplyQoS(spec ProvisionSpec) error {
	if spec.MinKbps <= 0 || spec.MaxKbps < spec.MinKbps {
		return nil
	}
	out, err := p.R.Run("virsh", "domiflist", DomainName(spec.VMID))
	if err != nil {
		return fmt.Errorf("查询域网卡失败: %w", err)
	}
	mac := strings.ToLower(MACFromVMID(spec.VMID))
	tap := ""
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 5 && strings.ToLower(f[4]) == mac {
			tap = f[0]
			break
		}
	}
	if tap == "" {
		return fmt.Errorf("未找到 MAC %s 对应的 tap 设备", mac)
	}
	q := QoSApplier{R: p.R}
	if err := q.ApplyQoS(tap, spec.MinKbps, spec.MaxKbps); err != nil {
		return fmt.Errorf("应用 QoS 失败: %w", err)
	}
	return nil
}

// emulator 探测 qemu-system 模拟器路径与架构。
func (p *Provisioner) emulator() (path, arch string) {
	candidates := []string{
		"/usr/bin/qemu-system-x86_64",
		"/usr/bin/qemu-system-aarch64",
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			if strings.HasSuffix(c, "aarch64") {
				return c, "aarch64"
			}
			return c, "x86_64"
		}
	}
	matches, _ := filepath.Glob("/usr/bin/qemu-system-*")
	if len(matches) > 0 {
		base := filepath.Base(matches[0])
		return matches[0], strings.TrimPrefix(base, "qemu-system-")
	}
	return "/usr/bin/qemu-system-x86_64", "x86_64" // 兜底：define 时由 libvirt 报错
}

// writeDomainXML 生成并落盘 libvirt 域 XML。
func (p *Provisioner) writeDomainXML(spec ProvisionSpec, disk string) (string, error) {
	emulator, arch := p.emulator()
	// 桥接网口优先级：spec.Bridge（控制面按节点网络配置下发）> Provisioner.Bridge。
	bridge := spec.Bridge
	if bridge == "" {
		bridge = p.Bridge
	}
	if bridge == "" {
		bridge = "virbr0"
	}
	xml := buildDomainXML(DomainName(spec.VMID), spec, disk, bridge, emulator, arch)
	xmlPath := filepath.Join(p.DataDir, "vms", spec.VMID, "domain.xml")
	if err := os.WriteFile(xmlPath, []byte(xml), 0o644); err != nil {
		return "", fmt.Errorf("写域 XML 失败: %w", err)
	}
	return xmlPath, nil
}

// xmlEscape libvirt 域 XML 的文本/属性转义。
// Agent 侧校验（spec.validate）已限死 name 白名单，这里是第二道防线：
// 即使白名单将来放宽（如允许更多字符），任何 `&<>'"` 也不会逃出属性/文本节点。
func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// buildDomainXML 生成 libvirt 域 XML。所有字符串插值（域名/标题/路径/bridge/MAC）
// 一律经 xmlEscape —— 域 XML 由 virsh define 以 root 解析，注入即宿主级风险（C-03）。
func buildDomainXML(dom string, spec ProvisionSpec, disk, bridge, emulator, arch string) string {
	memKiB := spec.MemMB * 1024
	// MAC 优先用控制面下发的权威值（DB vm_nics.mac），否则按 VMID 推导。
	mac := spec.MAC
	if mac == "" {
		mac = MACFromVMID(spec.VMID)
	}
	// cloud-init seed ISO 作为第二块 CDROM 挂载（存在才挂）。
	seedDisk := ""
	if seed := filepath.Join(filepath.Dir(disk), "seed.iso"); fileExists(seed) {
		seedDisk = fmt.Sprintf(`
    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <source file='%s'/>
      <target dev='sda' bus='sata'/>
      <readonly/>
    </disk>`, xmlEscape(seed))
	}
	return fmt.Sprintf(`<domain type='kvm'>
  <name>%s</name>
  <title>%s</title>
  <memory unit='KiB'>%d</memory>
  <currentMemory unit='KiB'>%d</currentMemory>
  <vcpu placement='static'>%d</vcpu>
  <os>
    <type arch='%s' machine='pc'>hvm</type>
    <boot dev='hd'/>
  </os>
  <features>
    <acpi/>
    <apic/>
  </features>
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>restart</on_crash>
  <devices>
    <emulator>%s</emulator>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' cache='writeback' discard='unmap'/>
      <source file='%s'/>
      <target dev='vda' bus='virtio'/>
    </disk>%s
    <interface type='bridge'>
      <mac address='%s'/>
      <source bridge='%s'/>
      <model type='virtio'/>
    </interface>
    <console type='pty'>
      <target type='serial' port='0'/>
    </console>
    <graphics type='vnc' port='-1' autoport='yes' listen='127.0.0.1'/>
    <memballoon model='virtio'/>
    <!-- QEMU Guest Agent 通道：reset-password / 内部状态查询依赖它。
         v1.1.1 前缺这段，导致平台创建的 VM 永远无法重置密码
         （virsh qemu-agent-command 报 "QEMU guest agent is not configured"）。 -->
    <channel type='unix'>
      <target type='virtio' name='org.qemu.guest_agent.0'/>
    </channel>
  </devices>
</domain>
`, xmlEscape(dom), xmlEscape(spec.Name), memKiB, memKiB, spec.VCPUs,
		xmlEscape(arch), xmlEscape(emulator), xmlEscape(disk), seedDisk,
		xmlEscape(mac), xmlEscape(bridge))
}

// writeCloudInit 生成 NoCloud seed.iso 并放到系统盘同目录（buildDomainXML 按
// `disk 同目录/seed.iso` 挂载 CD-ROM）。
//
// 内容：SSH 公钥（若有）+ 静态网络配置（控制面分配的 private_ipv4，若有）。
// 都没配置时不生成（保持原有 DHCP 行为）。
func (p *Provisioner) writeCloudInit(spec ProvisionSpec, disk string) error {
	if len(spec.SSHPublicKeys) == 0 && spec.PrivateIPv4 == "" {
		return nil
	}
	userData := "#cloud-config\n"
	if len(spec.SSHPublicKeys) > 0 {
		userData += "ssh_authorized_keys:\n"
		for _, k := range spec.SSHPublicKeys {
			// 公钥为单行受控字符串；去掉换行防注入额外 YAML 结构。
			clean := strings.ReplaceAll(strings.TrimSpace(k), "\n", "")
			if clean != "" {
				userData += "  - " + clean + "\n"
			}
		}
	}
	// 静态地址：写进 seed 的 network-config（NoCloud 唯一解析该文件）。
	//
	// 踩过的坑（都实测过）：
	//  1. 写死 `eth0` 无效——云镜像网卡是 ens3（可预测命名），用 match `e*`。
	//  2. write_files 写 /etc/netplan/*.yaml 无效——镜像自带 50-cloud-init.yaml
	//     （同网卡 dhcp4: true）并存，DHCP 地址胜出。
	//  3. user-data 顶层 network: 键对 NoCloud 不生效——实测被忽略。
	// 只有 seed 里的 network-config 文件会被 NoCloud 采纳，并生成
	// /etc/netplan/50-cloud-init.yaml 覆盖 DHCP。
	networkConfig := ""
	if spec.PrivateIPv4 != "" {
		const prefix = "24" // virbr0 默认 /24；与 kvmcloud_core.networks.ipv4_cidr 一致
		gateway := staticGateway(spec.PrivateIPv4)
		networkConfig = "network:\n" +
			"  version: 2\n" +
			"  ethernets:\n" +
			"    kvmcloud:\n" +
			"      match:\n" +
			"        name: \"e*\"\n" +
			"      dhcp4: false\n" +
			"      dhcp6: false\n" +
			"      addresses: [" + spec.PrivateIPv4 + "/" + prefix + "]\n"
		if gateway != "" {
			networkConfig += "      routes:\n" +
				"        - to: default\n" +
				"          via: " + gateway + "\n" +
				"      nameservers:\n" +
				"        addresses: [" + gateway + "]\n"
		}
	}
	metaData := "instance-id: " + spec.VMID + "\nlocal-hostname: " + spec.Name + "\n"

	pipe := &ImagePipeline{R: p.R, DataDir: p.DataDir}
	seed, err := pipe.CloudInitISO(spec.VMID, userData, metaData, networkConfig)
	if err != nil {
		return err
	}
	// 复制到系统盘同目录（域 XML 的 CD-ROM source 指向那里）。
	dst := filepath.Join(filepath.Dir(disk), "seed.iso")
	data, err := os.ReadFile(seed)
	if err != nil {
		return fmt.Errorf("读取 seed.iso 失败: %w", err)
	}
	return os.WriteFile(dst, data, 0o644)
}

// staticGateway 由私网地址推出同网段的 .1 作为网关（virbr0 约定）。
// 非法地址返回空串（调用方跳过 routes/nameservers，仅配地址）。
func staticGateway(ipv4 string) string {
	ip := net.ParseIP(strings.TrimSpace(ipv4))
	if ip == nil || ip.To4() == nil {
		return ""
	}
	o := ip.To4()
	return fmt.Sprintf("%d.%d.%d.1", o[0], o[1], o[2])
}

// fileExists 判断文件存在（cloud-init seed 挂载判定）。
func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}
