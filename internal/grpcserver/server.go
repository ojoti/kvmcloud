// Package grpcserver 控制面 gRPC 服务：节点注册、心跳、QoS 下发。
package grpcserver

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/kvm-cloud/platform/internal/auth"
	"github.com/kvm-cloud/platform/internal/model"
	"github.com/kvm-cloud/platform/internal/monitor"
	cloudv1 "github.com/kvm-cloud/platform/internal/pb/cloudv1"
	"github.com/kvm-cloud/platform/internal/store"
)

// CoreNodeSyncer 把已注册节点同步进 kvmcloud_core.nodes（coreapi 调度用的表）。
//
// 背景：Agent 注册/心跳只写 legacy public.nodes，而 coreapi 建机调度查的是
// kvmcloud_core.nodes —— 两表长期无桥接，导致 coreapi 建机第一步就 409
// capacity_unavailable（core 表只有一条不可调度的 control-plane 占位行）。
// 由控制面装配时注入实现（internal/coreapi.SyncCoreNode），grpcserver 不直接
// 依赖 coreapi 包，保持分层。
type CoreNodeSyncer interface {
	// SyncCoreNode 按 hostname 幂等 upsert 已注册节点（state=online、
	// schedulable=true、物理容量/超开比/last_seen_at）。
	SyncCoreNode(ctx context.Context, n *model.Node) error
}

// Server 实现 cloudv1.NodeService 与 QoSService。
type Server struct {
	cloudv1.UnimplementedNodeServiceServer
	cloudv1.UnimplementedQoSServiceServer

	st       *store.Store
	mon      *monitor.Monitor
	joinAuth *auth.Validator
	log      *slog.Logger
	coreSync CoreNodeSyncer    // 可选：nil 时仅写 legacy 节点表（降级）
	credAuth NodeCredValidator // 可选：nil 时心跳不校验凭据（降级兼容）
}

// NodeCredValidator 心跳凭据校验（coreapi.API 实现；未 enroll 的节点放行）。
type NodeCredValidator interface {
	ValidateNodeCredentialByHostname(ctx context.Context, hostname, idHeader, secret string) error
}

// SetCredentialValidator 注入心跳凭据校验器（coreapi 在位时接线；nil 安全）。
func (s *Server) SetCredentialValidator(v NodeCredValidator) { s.credAuth = v }

// New 构造。
func New(st *store.Store, mon *monitor.Monitor, joinAuth *auth.Validator, log *slog.Logger) *Server {
	return &Server{st: st, mon: mon, joinAuth: joinAuth, log: log}
}

// SetCoreNodeSyncer 注入 core 节点表同步器（可选；nil = 只写 legacy）。
func (s *Server) SetCoreNodeSyncer(sync CoreNodeSyncer) { s.coreSync = sync }

// syncCore 把节点快照同步进 core 表；失败只记日志（不阻断注册/心跳）。
func (s *Server) syncCore(n *model.Node) {
	if s.coreSync == nil || n == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.coreSync.SyncCoreNode(ctx, n); err != nil {
		s.log.Warn("core node sync failed", "node", n.Hostname, "err", err)
	}
}

// Listen 在 addr 上启动 gRPC（阻塞）。
func (s *Server) Listen(ctx context.Context, addr string) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	gs := grpc.NewServer()
	cloudv1.RegisterNodeServiceServer(gs, s)
	cloudv1.RegisterQoSServiceServer(gs, s)
	go func() {
		<-ctx.Done()
		gs.GracefulStop()
	}()
	s.log.Info("grpc listening", "addr", addr)
	return gs.Serve(lis)
}

// Register 节点注册：token 校验；同 node_name 幂等返回已有 ID；注册后节点置 online。
func (s *Server) Register(ctx context.Context, req *cloudv1.RegisterRequest) (*cloudv1.RegisterResponse, error) {
	if err := s.joinAuth.Validate(req.Token); err != nil {
		s.log.Warn("register denied", "node", req.GetNodeName(), "err", err)
		return nil, status.Error(codes.PermissionDenied, "invalid join token")
	}
	hostname := req.GetHostname()
	if hostname == "" {
		hostname = req.GetNodeName()
	}
	ip := req.GetIp()
	if ip == "" {
		if p, ok := peer.FromContext(ctx); ok {
			if addr, ok := p.Addr.(*net.TCPAddr); ok {
				ip = addr.IP.String()
			}
		}
	}

	n := &model.Node{
		Hostname:            req.GetNodeName(),
		Status:              model.NodeStatusOnline,
		PhysicalVCPUs:       req.GetPhysicalVcpus(),
		PhysicalMemMB:       req.GetPhysicalMemMb(),
		PhysicalDiskGB:      req.GetPhysicalDiskGb(),
		PhysicalNICBwKbps:   req.GetPhysicalNicBandwidthKbps(),
		CPUOvercommitRatio:  req.GetCpuRatio(),
		MemOvercommitRatio:  req.GetMemRatio(),
		DiskOvercommitRatio: req.GetDiskRatio(),
		BWOvercommitRatio:   req.GetBwRatio(),
	}
	if n.CPUOvercommitRatio < 1 {
		n.CPUOvercommitRatio = 4.0
	}
	if n.MemOvercommitRatio < 1 {
		n.MemOvercommitRatio = 1.5
	}
	if n.DiskOvercommitRatio < 1 {
		n.DiskOvercommitRatio = 2.0
	}
	if n.BWOvercommitRatio < 1 {
		n.BWOvercommitRatio = 1.0
	}

	// 幂等：先查同名节点；存在则回填最新上报的物理容量/超开比（非零值生效）
	if existing, err := s.st.GetNodeByName(ctx, n.Hostname); err == nil {
		if err := s.st.UpdateNodeCapacity(ctx, existing.ID, n); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		merged, gerr := s.st.GetNode(ctx, existing.ID)
		if gerr != nil {
			return nil, status.Error(codes.Internal, gerr.Error())
		}
		s.syncCore(merged)
		return s.response(ctx, merged, false), nil
	} else if err != store.ErrNotFound {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := s.st.CreateNode(ctx, n); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	_ = ip // 预留：后续入库 agent 元数据
	s.touchSeen(n.ID)
	s.syncCore(n)
	s.log.Info("node registered", "node", n.Hostname, "id", n.ID)
	return s.response(ctx, n, true), nil
}

func (s *Server) response(ctx context.Context, n *model.Node, created bool) *cloudv1.RegisterResponse {
	return &cloudv1.RegisterResponse{NodeId: n.ID, Created: created, ControlHttpAddr: ""}
}

// Heartbeat 心跳：上报快照、刷新节点状态、评估水位（触发 overcommit_alerts）。
func (s *Server) Heartbeat(ctx context.Context, req *cloudv1.HeartbeatRequest) (*cloudv1.HeartbeatResponse, error) {
	n, err := s.st.GetNode(ctx, req.GetNodeId())
	if err != nil {
		return nil, status.Error(codes.NotFound, "node not registered")
	}
	// 心跳凭据（v0.9.6，H-01）：token 字段携带节点 enroll 签发的 secret。
	// 未 enroll（hash 空）时 ValidateNodeCredential 放行 —— 存量 Agent 的
	// 心跳（带的是 JOIN_TOKEN）继续工作；一旦该节点 enroll 过（新版 Agent
	// 启动即 enroll），伪造心跳（含容量覆盖）即被拒，容量不再可被污染。
	if s.credAuth != nil && n.Hostname != "" {
		if err := s.credAuth.ValidateNodeCredentialByHostname(ctx, n.Hostname,
			"", req.GetToken()); err != nil {
			s.log.Warn("heartbeat credential rejected", "node", n.ID, "err", err)
			return nil, status.Error(codes.PermissionDenied, "node credential mismatch")
		}
	}
	s.touchSeen(n.ID)
	if n.Status != model.NodeStatusOnline {
		if err := s.st.SetNodeStatus(ctx, n.ID, model.NodeStatusOnline); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	var w monitor.Watermarks
	if snap := req.GetSnapshot(); snap != nil {
		if snap.GetPhysicalVcpus() > 0 {
			n.PhysicalVCPUs = snap.GetPhysicalVcpus()
		}
		if snap.GetPhysicalMemMb() > 0 {
			n.PhysicalMemMB = snap.GetPhysicalMemMb()
		}
		if snap.GetPhysicalDiskGb() > 0 {
			n.PhysicalDiskGB = snap.GetPhysicalDiskGb()
		}
		if snap.GetPhysicalNicBandwidthKbps() > 0 {
			n.PhysicalNICBwKbps = snap.GetPhysicalNicBandwidthKbps()
		}
	}
	w = s.mon.EvaluateNode(ctx, n)
	// 心跳同时刷新 core 节点表（last_seen_at/容量/state），否则 coreapi 调度
	// 的 90s 心跳新鲜度守卫会把节点判为过期，建机永远无候选节点。
	s.syncCore(n)
	return &cloudv1.HeartbeatResponse{
		Ok:            true,
		CpuWatermark:  w.CPU,
		MemWatermark:  w.Mem,
		DiskWatermark: w.Disk,
		BwWatermark:   w.BW,
	}, nil
}

// Watchdog 节点离线看门狗：超过 staleAfter 无心跳则置 offline。
func (s *Server) Watchdog(ctx context.Context, staleAfter time.Duration, interval time.Duration) {
	// 当前心跳状态存内存；生产可扩展至 Redis。注册/心跳会刷新 lastSeen。
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for id, ts := range s.lastSeen() {
				if time.Since(ts) > staleAfter {
					if err := s.st.SetNodeStatus(ctx, id, model.NodeStatusOffline); err != nil {
						s.log.Error("watchdog mark offline", "node", id, "err", err)
					} else {
						s.log.Warn("node marked offline (heartbeat stale)", "node", id)
					}
				}
			}
		}
	}
}

var (
	seenMu sync.Mutex
	seen   = map[string]time.Time{}
)

func (s *Server) lastSeen() map[string]time.Time {
	seenMu.Lock()
	defer seenMu.Unlock()
	out := make(map[string]time.Time, len(seen))
	for k, v := range seen {
		out[k] = v
	}
	return out
}

func (s *Server) touchSeen(nodeID string) {
	seenMu.Lock()
	defer seenMu.Unlock()
	seen[nodeID] = time.Now()
}
