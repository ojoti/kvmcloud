// 命令任务循环：Agent 周期拉取本节点命令（outbox 投递通道）→ 分发执行 → 回报结果。
// 与建机循环共享 agentMu 串行锁：qemu-img/virsh 操作不得并发争用。
// 回报无论成败都到达终态（失败任务确定性 failed，不留 pending 悬挂）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kvm-cloud/platform/internal/agentlib"
)

// agentMu 串行化 qemu-img/virsh：建机循环与命令循环共用一把锁。
var agentMu sync.Mutex

// errType 错误的类型名（日志脱敏用：不含错误正文 —— 正文可能携带命令参数，
// 如 guest-set-user-password 的明文口令 JSON）。
func errType(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%T", err)
}

// agentCommand 对应控制面 GET /api/v1/agent/commands/pending 的条目。
type agentCommand struct {
	EventID string          `json:"event_id"`
	TaskID  string          `json:"task_id"`
	VMID    string          `json:"vm_id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

type commandClient struct {
	http     *http.Client
	baseURL  string
	nodeID   string
	hostname string
	creds    *nodeCredentials
}

// runCommandLoop 命令主循环（串行执行，间隔同建机轮询）。
func runCommandLoop(ctx context.Context, log *slog.Logger, cc *commandClient,
	prov *agentlib.Provisioner, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			commands, err := cc.fetchPending(ctx)
			if err != nil {
				log.Warn("fetch pending commands", "err", err)
				continue
			}
			for _, cmd := range commands {
				cc.handleCommand(ctx, log, prov, cmd)
			}
		}
	}
}

func (cc *commandClient) fetchPending(ctx context.Context) ([]agentCommand, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		cc.baseURL+"/api/v1/agent/commands/pending?hostname="+url.QueryEscape(cc.hostname), nil)
	if err != nil {
		return nil, err
	}
	applyNodeCreds(req, cc.creds)
	resp, err := cc.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out struct {
		Commands []agentCommand `json:"commands"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode pending commands: %w", err)
	}
	return out.Commands, nil
}

// reinstallPayload 控制面富化后的重装事件负载（vm.reinstall）。
type reinstallPayload struct {
	EventID     string `json:"event_id"`
	TaskID      string `json:"task_id"`
	VMID        string `json:"vm_id"`
	ImageID     string `json:"image_id"`
	ImageSource string `json:"image_source_name"`
	RootDiskGIB int64  `json:"root_disk_gib"`
	Image       *struct {
		URL          string   `json:"url"`
		PoolRef      string   `json:"pool_ref"`
		SHA256       string   `json:"sha256"`
		Format       string   `json:"format"`
		SizeBytes    int64    `json:"size_bytes"`
		SizeLimit    int64    `json:"size_limit"`
		AllowDomains []string `json:"allow_domains"`
		OSType       string   `json:"os_type"`
	} `json:"image"`
}

// powerPayload 控制面电源事件负载（vm.power）。
type powerPayload struct {
	EventID string `json:"event_id"`
	TaskID  string `json:"task_id"`
	VMID    string `json:"vm_id"`
	Action  string `json:"action"`
	Hard    bool   `json:"hard"`
}

// natPayload 节点级全量 NAT 快照（控制面 enrichNATPayload 富化后下发）。
type natPayload struct {
	VMID     string `json:"vm_id"`
	Mode     string `json:"mode"`
	WANIFace string `json:"wan_iface"`
	PublicIP string `json:"public_ip"`
	Mappings []struct {
		Protocol     string `json:"protocol"`
		ExternalPort int    `json:"external_port"`
		InternalPort int    `json:"internal_port"`
		InternalIPv4 string `json:"internal_ipv4"`
	} `json:"mappings"`
	Deleting []struct {
		Protocol     string `json:"protocol"`
		ExternalPort int    `json:"external_port"`
	} `json:"deleting"`
}

// createPayload 控制面 CreateVM 下发的 vm.create 载荷。
type createPayload struct {
	EventID      string `json:"event_id"`
	TaskID       string `json:"task_id"`
	VMID         string `json:"vm_id"`
	NICID        string `json:"nic_id"`
	RootVolumeID string `json:"root_volume_id"`
	MAC          string `json:"mac"`
	// v0.9.0 新增（控制面声明的权威值）
	PrivateIPv4  string `json:"private_ipv4"`
	PrivateCIDR  string `json:"private_ipv4_cidr"`
	LocalImage   string `json:"local_image_storage_ref"` // 本地 qcow2 绝对路径（镜像市场产物）
	LocalImageID string `json:"local_image_id"`
	ImagePull    struct {
		Name         string   `json:"name"`
		URL          string   `json:"url"`
		SHA256       string   `json:"sha256"`
		Format       string   `json:"format"`
		SizeLimit    int64    `json:"size_limit"`
		AllowDomains []string `json:"allow_domains"`
	} `json:"image_pull"`
	Bridge string `json:"bridge"`
	Spec   struct {
		Name          string   `json:"name"`
		VCPUs         int32    `json:"vcpus"`
		MemoryMiB     int64    `json:"memory_mib"`
		RootDiskGiB   int64    `json:"root_disk_gib"`
		SSHPublicKeys []string `json:"ssh_public_keys"`
		Bandwidth     struct {
			MinKbps int64 `json:"min_kbps"`
			MaxKbps int64 `json:"max_kbps"`
		} `json:"bandwidth"`
	} `json:"spec"`
}

// —— v0.9.1：补齐任务类型的 payload（与控制面 outbox 载荷字段一一对应）——

type resetPasswordPayload struct {
	EventID  string `json:"event_id"`
	TaskID   string `json:"task_id"`
	VMID     string `json:"vm_id"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type resizePayload struct {
	EventID     string `json:"event_id"`
	TaskID      string `json:"task_id"`
	VMID        string `json:"vm_id"`
	VCPUs       int64  `json:"vcpus"`
	MemoryMiB   int64  `json:"memory_mib"`
	RootDiskGiB int64  `json:"root_disk_gib"`
}

type migratePayload struct {
	EventID   string `json:"event_id"`
	TaskID    string `json:"task_id"`
	VMID      string `json:"vm_id"`
	TargetURI string `json:"target_uri"`
}

// recyclePayload 回收与恢复共用；仅恢复命令指定目标电源状态。
type recyclePayload struct {
	EventID       string `json:"event_id"`
	TaskID        string `json:"task_id"`
	VMID          string `json:"vm_id"`
	RestoreTarget string `json:"restore_target"`
}

type bandwidthPayload struct {
	EventID  string `json:"event_id"`
	TaskID   string `json:"task_id"`
	VMID     string `json:"vm_id"`
	NICID    string `json:"nic_id"`
	MAC      string `json:"mac"`
	MinKbps  int64  `json:"min_kbps"`
	MaxKbps  int64  `json:"max_kbps"`
	Priority int    `json:"priority"`
}

type sgRule struct {
	GroupID    string `json:"group_id"`
	Direction  string `json:"direction"`
	EtherType  int    `json:"ethertype"`
	Protocol   string `json:"protocol"`
	RemoteCIDR string `json:"remote_cidr"`
	PortFrom   *int   `json:"port_from,omitempty"`
	PortTo     *int   `json:"port_to,omitempty"`
	ICMPType   *int   `json:"icmp_type,omitempty"`
	ICMPCode   *int   `json:"icmp_code,omitempty"`
}

type securityPayload struct {
	EventID string   `json:"event_id"`
	TaskID  string   `json:"task_id"`
	VMID    string   `json:"vm_id"`
	NICID   string   `json:"nic_id"`
	MAC     string   `json:"mac"`
	Rules   []sgRule `json:"rules"`
}

type snapshotPayload struct {
	EventID      string `json:"event_id"`
	TaskID       string `json:"task_id"`
	VolumeID     string `json:"volume_id"`
	SnapshotID   string `json:"snapshot_id"`
	RootVMID     string `json:"root_vm_id"`    // 托管系统盘按本机数据目录解析
	VolumeRef    string `json:"volume_ref"`    // 托管系统盘为卷 ID，其余为后端引用
	SnapshotName string `json:"snapshot_name"` // 后端快照名（snapshot UUID）
	Backend      string `json:"backend"`       // qcow2 | rbd
	Action       string `json:"action"`        // 空 = 创建；delete = 删除
}

type imagePullPayload struct {
	EventID      string   `json:"event_id"`
	TaskID       string   `json:"task_id"`
	LocalImageID string   `json:"local_image_id"`
	Name         string   `json:"name"`
	URL          string   `json:"url"`
	SHA256       string   `json:"sha256"`
	Format       string   `json:"format"`
	SizeLimit    int64    `json:"size_limit"`
	AllowDomains []string `json:"allow_domains"`
}

// handleCommand 分发执行单条命令并回报（成败都回报，含 unsupported_kind）。
func (cc *commandClient) handleCommand(ctx context.Context, log *slog.Logger,
	prov *agentlib.Provisioner, cmd agentCommand) {
	ok, errMsg, vmState := cc.execute(ctx, log, prov, cmd)
	var imageResult map[string]any
	if cmd.Kind == "image.pull" && ok {
		imageResult, errMsg = localImagePullResult(prov.DataDir, cmd.Payload, vmState)
		if errMsg != "" {
			ok, vmState = false, ""
		}
	} else if cmd.Kind == "vm.create" && ok {
		var p createPayload
		if json.Unmarshal(cmd.Payload, &p) == nil && p.LocalImageID != "" {
			imageResult, errMsg = localImagePullResult(prov.DataDir, cmd.Payload, "")
			if errMsg != "" {
				ok = false
			}
		}
	}
	cc.report(ctx, log, cmd, ok, errMsg, vmState, imageResult)
}

// execute 按 kind 分发；返回 (ok, error, vmState)。
func (cc *commandClient) execute(ctx context.Context, log *slog.Logger,
	prov *agentlib.Provisioner, cmd agentCommand) (bool, string, string) {
	switch cmd.Kind {
	case "vm.create":
		var p createPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "create_payload_invalid", ""
		}
		if p.VMID == "" {
			return false, "create_vm_missing", ""
		}
		if p.LocalImageID != "" {
			path, err := (&agentlib.ImagePipeline{
				R: agentlib.ExecRunner{}, DataDir: filepath.Join(prov.DataDir, "images"),
			}).Prepare(agentlib.ImagePullSpec{
				LocalImageID: p.LocalImageID, Name: p.ImagePull.Name,
				Format: p.ImagePull.Format, DownloadURL: p.ImagePull.URL,
				SHA256: p.ImagePull.SHA256, SizeLimit: p.ImagePull.SizeLimit,
				AllowDomains: p.ImagePull.AllowDomains,
			})
			if err != nil {
				return false, err.Error(), ""
			}
			p.LocalImage = path
		} else if p.LocalImage != "" {
			path, err := resolveLocalImagePath(prov.DataDir, p.LocalImage)
			if err != nil {
				return false, "local_image_path_invalid", ""
			}
			p.LocalImage = path
		}
		agentMu.Lock()
		defer agentMu.Unlock()
		spec := agentlib.ProvisionSpec{
			VMID: p.VMID, Name: p.Spec.Name,
			VCPUs: p.Spec.VCPUs, MemMB: p.Spec.MemoryMiB, DiskGB: p.Spec.RootDiskGiB,
			MinKbps: p.Spec.Bandwidth.MinKbps, MaxKbps: p.Spec.Bandwidth.MaxKbps,
			MAC: p.MAC, PrivateIPv4: p.PrivateIPv4, PrivateCIDR: p.PrivateCIDR,
			ImagePath: p.LocalImage, SSHPublicKeys: p.Spec.SSHPublicKeys,
			Bridge: p.Bridge,
		}
		if err := prov.Provision(spec); err != nil {
			log.Warn("vm create failed", "vm_id", p.VMID, "task_id", cmd.TaskID, "err", err)
			return false, err.Error(), ""
		}
		// 域已运行，不能因限速失败回报建机失败并释放其预留。
		if err := prov.ApplyQoS(spec); err != nil {
			log.Warn("apply qos (vm stays running)", "vm_id", p.VMID, "task_id", cmd.TaskID, "err", err)
		}
		// 建机后回读网卡地址，供日志诊断。
		actual := ""
		if out, ierr := prov.DomainInterfaceAddress(agentlib.DomainName(p.VMID)); ierr == nil {
			actual = out
		}
		log.Info("vm created", "vm_id", p.VMID, "task_id", cmd.TaskID, "ip", actual)
		return true, "", "running"
	case "vm.reinstall":
		var p reinstallPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "reinstall_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		if vmID == "" {
			return false, "reinstall_vm_missing", ""
		}
		if p.Image == nil || (p.Image.URL == "" && p.Image.PoolRef == "") {
			return false, "reinstall_image_unavailable", ""
		}
		src := agentlib.ReinstallImageSource{
			URL:          p.Image.URL,
			PoolRef:      p.Image.PoolRef,
			SHA256:       p.Image.SHA256,
			Format:       p.Image.Format,
			SizeBytes:    p.Image.SizeBytes,
			SizeLimit:    p.Image.SizeLimit,
			AllowDomains: p.Image.AllowDomains,
			OSType:       p.Image.OSType,
			Ready:        true,
		}
		agentMu.Lock()
		defer agentMu.Unlock()
		if err := prov.Reinstall(agentlib.ReinstallSpec{
			VMID: vmID, Image: src, RootDiskGIB: p.RootDiskGIB,
		}, &agentlib.ImagePipeline{
			R:       agentlib.ExecRunner{},
			DataDir: filepath.Join(prov.DataDir, "images"),
		}); err != nil {
			log.Warn("vm reinstall failed", "vm_id", vmID, "task_id", cmd.TaskID, "err", err)
			return false, err.Error(), ""
		}
		log.Info("vm reinstalled", "vm_id", vmID, "task_id", cmd.TaskID)
		return true, "", "stopped"
	case "vm.power":
		var p powerPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "power_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		agentMu.Lock()
		defer agentMu.Unlock()
		state, err := prov.PowerAction(vmID, p.Action, p.Hard)
		if err != nil {
			log.Warn("vm power failed", "vm_id", vmID, "action", p.Action, "err", err)
			return false, err.Error(), ""
		}
		log.Info("vm power applied", "vm_id", vmID, "action", p.Action, "state", state)
		return true, "", state
	case "vm.nat":
		var p natPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "nat_payload_invalid", ""
		}
		agentMu.Lock()
		err := applyNATSnapshot(prov.DataDir, p)
		agentMu.Unlock()
		if err != nil {
			log.Warn("nat apply failed", "task_id", cmd.TaskID, "wan_iface", p.WANIFace,
				"mappings", len(p.Mappings), "err", err)
			return false, err.Error(), ""
		}
		log.Info("nat applied", "task_id", cmd.TaskID, "wan_iface", p.WANIFace,
			"public_ip", p.PublicIP, "mappings", len(p.Mappings), "deleting", len(p.Deleting))
		return true, "", ""

	// —— v0.9.1：补齐此前 Control Plane 已下发、Agent 未实现的全部任务类型 ——

	case "vm.reset_password":
		var p resetPasswordPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "reset_password_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		if vmID == "" {
			return false, "reset_password_vm_missing", ""
		}
		agentMu.Lock()
		err := prov.ResetPassword(vmID, p.Username, p.Password)
		agentMu.Unlock()
		if err != nil {
			// 脱敏（M-11）：ResetPassword 内部会拼 guest-set-user-password 的
			// 命令 JSON，err 原文含明文口令 —— 只记错误类型不记参数，
			// journald/日志聚合里不落口令。回报给控制面用同样的净化文案。
			log.Warn("reset password failed", "vm_id", vmID, "task_id", cmd.TaskID,
				"err_type", errType(err))
			return false, "reset_password_failed", ""
		}
		log.Info("password reset applied via guest agent", "vm_id", vmID, "task_id", cmd.TaskID)
		return true, "", ""

	case "vm.resize":
		var p resizePayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "resize_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		agentMu.Lock()
		err := prov.Resize(vmID, p.VCPUs, p.MemoryMiB, p.RootDiskGiB)
		agentMu.Unlock()
		if err != nil {
			log.Warn("resize failed", "vm_id", vmID, "task_id", cmd.TaskID, "err", err)
			return false, err.Error(), ""
		}
		log.Info("vm resized", "vm_id", vmID, "vcpus", p.VCPUs,
			"mem_mib", p.MemoryMiB, "disk_gib", p.RootDiskGiB, "task_id", cmd.TaskID)
		return true, "", ""

	case "vm.migrate":
		var p migratePayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "migrate_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		if p.TargetURI == "" {
			return false, "migrate_target_missing", ""
		}
		agentMu.Lock()
		err := prov.Migrate(vmID, p.TargetURI)
		agentMu.Unlock()
		if err != nil {
			if errors.Is(err, agentlib.ErrMigrationOutcomeUnknown) {
				log.Warn("migration outcome unknown", "vm_id", vmID, "task_id", cmd.TaskID)
				return false, "migration_outcome_unknown", ""
			}
			log.Warn("migrate failed", "vm_id", vmID, "target", p.TargetURI, "err", err)
			return false, err.Error(), ""
		}
		log.Info("vm migrated", "vm_id", vmID, "target", p.TargetURI, "task_id", cmd.TaskID)
		return true, "", ""

	case "vm.recycle":
		var p recyclePayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "recycle_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		agentMu.Lock()
		err := prov.Recycle(vmID)
		agentMu.Unlock()
		if err != nil {
			log.Warn("recycle failed", "vm_id", vmID, "err", err)
			return false, err.Error(), ""
		}
		log.Info("vm recycled (undefined, disks kept)", "vm_id", vmID, "task_id", cmd.TaskID)
		return true, "", "stopped"

	case "vm.restore":
		var p recyclePayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "restore_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		if p.RestoreTarget == "" {
			p.RestoreTarget = "running" // 旧控制面下发的恢复任务约定自动开机。
		}
		agentMu.Lock()
		err := prov.Restore(vmID, p.RestoreTarget)
		agentMu.Unlock()
		if err != nil {
			log.Warn("restore failed", "vm_id", vmID, "err", err)
			return false, err.Error(), ""
		}
		log.Info("vm restored", "vm_id", vmID, "task_id", cmd.TaskID)
		return true, "", p.RestoreTarget

	case "vm.purge":
		var p natPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "purge_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		agentMu.Lock()
		err := applyNATSnapshot(prov.DataDir, p)
		if err == nil {
			err = prov.Purge(vmID)
		}
		agentMu.Unlock()
		if err != nil {
			log.Warn("vm purge failed", "vm_id", vmID, "task_id", cmd.TaskID,
				"err_type", errType(err))
			return false, "vm_purge_failed", ""
		}
		log.Info("vm purged", "vm_id", vmID, "task_id", cmd.TaskID)
		return true, "", "stopped"

	case "vm.bandwidth":
		var p bandwidthPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "bandwidth_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		if p.MAC == "" {
			return false, "bandwidth_mac_missing", ""
		}
		agentMu.Lock()
		err := prov.SetBandwidth(vmID, p.MAC, p.MinKbps, p.MaxKbps)
		agentMu.Unlock()
		if err != nil {
			log.Warn("bandwidth apply failed", "vm_id", vmID, "err", err)
			return false, err.Error(), ""
		}
		log.Info("bandwidth applied", "vm_id", vmID, "min_kbps", p.MinKbps,
			"max_kbps", p.MaxKbps, "task_id", cmd.TaskID)
		return true, "", ""

	case "vm.security":
		var p securityPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "security_payload_invalid", ""
		}
		vmID := p.VMID
		if vmID == "" {
			vmID = cmd.VMID
		}
		if p.MAC == "" {
			return false, "security_mac_missing", ""
		}
		rules := make([]agentlib.SecGroupRule, 0, len(p.Rules))
		for _, r := range p.Rules {
			rules = append(rules, agentlib.SecGroupRule{
				GroupID: r.GroupID, Direction: r.Direction, EtherType: r.EtherType,
				Protocol: r.Protocol, RemoteCIDR: r.RemoteCIDR,
				PortFrom: r.PortFrom, PortTo: r.PortTo,
				ICMPType: r.ICMPType, ICMPCode: r.ICMPCode,
			})
		}
		agentMu.Lock()
		err := prov.SetSecurityGroups(vmID, p.MAC, rules)
		agentMu.Unlock()
		if err != nil {
			log.Warn("security groups apply failed", "vm_id", vmID, "err", err)
			return false, err.Error(), ""
		}
		log.Info("security groups applied", "vm_id", vmID, "rules", len(rules), "task_id", cmd.TaskID)
		return true, "", ""

	case "traffic.grant":
		// 节点级流量包下发（v1.0.0）：控制面已记账，节点只做本地入账 + ack，
		// 便于离线对账与本地展示；计费权威仍在控制面 FIFO 抵扣。
		var p trafficGrantPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "traffic_grant_payload_invalid", ""
		}
		if p.PackageID == "" || p.TotalBytes <= 0 {
			return false, "traffic_grant_invalid", ""
		}
		if err := recordLocalTrafficGrant(prov.DataDir, p); err != nil {
			log.Warn("traffic grant local ledger failed", "package_id", p.PackageID, "err", err)
			return false, "traffic_grant_ledger_failed", ""
		}
		log.Info("traffic package granted locally",
			"package_id", p.PackageID, "total_bytes", p.TotalBytes, "expires_at", p.ExpiresAt)
		return true, "", ""

	case "volume.snapshot":
		var p snapshotPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil || p.VolumeRef == "" ||
			p.SnapshotID == "" || p.SnapshotName != p.SnapshotID ||
			(p.Action != "" && p.Action != "create" && p.Action != "delete") {
			return false, "snapshot_payload_invalid", ""
		}
		agentMu.Lock()
		defer agentMu.Unlock()
		var err error
		if p.RootVMID != "" {
			if p.Backend != "qcow2" || p.VolumeRef != p.VolumeID {
				return false, "snapshot_payload_invalid", ""
			}
			err = prov.RootSnapshot(p.RootVMID, p.SnapshotID, p.Action == "delete")
		} else if p.Action == "delete" {
			err = agentlib.RemoveVolumeSnapshot(p.Backend, p.VolumeRef, p.SnapshotName)
		} else {
			err = agentlib.VolumeSnapshot(p.Backend, p.VolumeRef, p.SnapshotName)
		}
		if err != nil {
			log.Warn("volume snapshot failed", "volume_ref", p.VolumeRef,
				"action", p.Action, "err", err)
			return false, err.Error(), ""
		}
		log.Info("volume snapshot done", "volume_ref", p.VolumeRef,
			"snapshot", p.SnapshotName, "action", p.Action, "task_id", cmd.TaskID)
		return true, "", ""

	case "image.pull":
		var p imagePullPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return false, "image_pull_payload_invalid", ""
		}
		pipe := &agentlib.ImagePipeline{
			R:       agentlib.ExecRunner{},
			DataDir: filepath.Join(prov.DataDir, "images"),
		}
		path, err := pipe.Prepare(agentlib.ImagePullSpec{
			LocalImageID: p.LocalImageID, Name: p.Name, Format: p.Format,
			DownloadURL: p.URL, SHA256: p.SHA256, SizeLimit: p.SizeLimit,
			AllowDomains: p.AllowDomains,
		})
		if err != nil {
			log.Warn("image pull failed", "name", p.Name, "err", err)
			return false, err.Error(), ""
		}
		log.Info("image pulled", "name", p.Name, "path", path, "task_id", cmd.TaskID)
		return true, "", path

	default:
		// 仍未支持的 kind：确定性失败，避免任务永久悬挂。
		log.Warn("unsupported command kind", "kind", cmd.Kind, "task_id", cmd.TaskID)
		return false, "unsupported_kind", ""
	}
}

func applyNATSnapshot(dataDir string, p natPayload) error {
	applier := &agentlib.NftApplier{
		R:       agentlib.ExecRunner{},
		ConfDir: filepath.Join(dataDir, "nft"),
	}
	if p.PublicIP == "" || p.Mode == "bridge" || p.WANIFace == "" {
		return applier.RemoveNAT()
	}
	mappings := make([]agentlib.PortForwarding, 0, len(p.Mappings))
	for _, m := range p.Mappings {
		mappings = append(mappings, agentlib.PortForwarding{
			Protocol: m.Protocol, ExternalPort: m.ExternalPort,
			InternalPort: m.InternalPort, InternalIPv4: m.InternalIPv4,
		})
	}
	return applier.ApplyNAT(p.WANIFace, mappings)
}

func localImagePullResult(dataDir string, payload json.RawMessage, path string) (map[string]any, string) {
	var p imagePullPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, "image_pull_payload_invalid"
	}
	id, err := uuid.Parse(p.LocalImageID)
	if err != nil {
		return nil, "image_pull_result_invalid"
	}
	expected, err := filepath.Abs(filepath.Join(dataDir, "images", id.String()+".qcow2"))
	if err != nil {
		return nil, "image_pull_result_invalid"
	}
	if path == "" {
		path = expected
	}
	actual, err := filepath.Abs(filepath.Clean(path))
	if err != nil || actual != expected {
		return nil, "image_pull_result_invalid"
	}
	info, err := os.Lstat(actual)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, "image_pull_result_invalid"
	}
	observed, err := agentlib.HashFile(actual, 0)
	if err != nil {
		return nil, "image_pull_result_invalid"
	}
	return map[string]any{
		"image_storage_ref": "images/" + id.String() + ".qcow2",
		"image_size_bytes":  info.Size(),
		"image_sha256":      observed,
	}, ""
}

func resolveLocalImagePath(dataDir, storageRef string) (string, error) {
	parts := strings.Split(filepath.ToSlash(storageRef), "/")
	if len(parts) != 2 || parts[0] != "images" || !strings.HasSuffix(parts[1], ".qcow2") {
		return "", fmt.Errorf("invalid local image reference")
	}
	id, err := uuid.Parse(strings.TrimSuffix(parts[1], ".qcow2"))
	if err != nil {
		return "", fmt.Errorf("invalid local image reference")
	}
	return filepath.Abs(filepath.Join(dataDir, "images", id.String()+".qcow2"))
}

// report 回报执行结果；网络失败仅记日志（事件租约过期后控制面重投，执行器幂等）。
func (cc *commandClient) report(ctx context.Context, log *slog.Logger,
	cmd agentCommand, ok bool, errMsg, vmState string, imageResult map[string]any) {
	body := map[string]any{
		"event_id": cmd.EventID,
		"task_id":  cmd.TaskID,
		"ok":       ok,
		"unknown":  errMsg == "migration_outcome_unknown",
		"error":    errMsg,
		"vm_state": vmState,
	}
	for key, value := range imageResult {
		body[key] = value
	}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cc.baseURL+"/api/v1/agent/commands/report?hostname="+url.QueryEscape(cc.hostname),
		bytes.NewReader(payload))
	if err != nil {
		log.Error("build command report request", "task_id", cmd.TaskID, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	applyNodeCreds(req, cc.creds)
	resp, err := cc.http.Do(req)
	if err != nil {
		log.Error("report command result", "task_id", cmd.TaskID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		if nodeCredError(resp.StatusCode, b) {
			log.Error("report command result rejected (credential)", "task_id", cmd.TaskID,
				"status", resp.StatusCode, "hint", fmtCredHint())
			return
		}
		log.Error("report command result rejected", "task_id", cmd.TaskID,
			"status", resp.StatusCode, "body", string(b))
	}
}

// trafficGrantPayload 节点级流量包下发负载（traffic.grant）。
type trafficGrantPayload struct {
	PackageID   string `json:"package_id"`
	NodeID      string `json:"node_id"`
	TotalBytes  int64  `json:"total_bytes"`
	ExpiresAt   string `json:"expires_at"`
	ExternalRef string `json:"external_ref,omitempty"`
}

// localTrafficLedger 节点本地流量包台账（DataDir/traffic-packages.json）。
type localTrafficLedger struct {
	Packages []trafficGrantPayload `json:"packages"`
}

// recordLocalTrafficGrant 本地入账：按 package_id 幂等 upsert（重投安全）。
func recordLocalTrafficGrant(dataDir string, p trafficGrantPayload) error {
	path := filepath.Join(dataDir, "traffic-packages.json")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	var ledger localTrafficLedger
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &ledger)
	}
	replaced := false
	for i := range ledger.Packages {
		if ledger.Packages[i].PackageID == p.PackageID {
			ledger.Packages[i] = p // 重投：以最新下发为准（可能被延期/调整）
			replaced = true
			break
		}
	}
	if !replaced {
		ledger.Packages = append(ledger.Packages, p)
	}
	body, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
