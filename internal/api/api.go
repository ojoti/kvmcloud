// Package api 控制面 REST API（Gin）。
// 路由：节点、VM 放置（四维超开校验）、带宽策略、共享池、借用仲裁、告警、事件。
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/kvm-cloud/platform/internal/coreapi"
	"github.com/kvm-cloud/platform/internal/model"
	"github.com/kvm-cloud/platform/internal/monitor"
	"github.com/kvm-cloud/platform/internal/store"
)

// Server HTTP API 服务。
type Server struct {
	st      *store.Store
	mon     *monitor.Monitor
	log     *slog.Logger
	version string
	core    *coreapi.API // 新架构租户面（12 模块）；nil = 未挂载（降级为 legacy-only）
}

// New 构造。
func New(st *store.Store, mon *monitor.Monitor, log *slog.Logger, version string) *Server {
	return &Server{st: st, mon: mon, log: log, version: version}
}

// SetCoreAPI 注入新架构租户面 API（可选；缺省时 /api/v1 仅剩 legacy 路由）。
func (s *Server) SetCoreAPI(core *coreapi.API) { s.core = core }

// Router 组装路由。
func (s *Server) Router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery(), requestLogger(s.log))

	r.GET("/healthz", func(c *gin.Context) {
		if err := s.st.Ping(c.Request.Context()); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "db_unreachable", "error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "version": s.version, "time": time.Now().UTC()})
	})

	api := r.Group("/api/v1")
	{
		// 节点
		api.GET("/nodes", s.listNodes)
		api.GET("/nodes/:id", s.getNode)
		api.POST("/nodes", s.createNode)
		api.PUT("/nodes/:id/ratios", s.setNodeRatios)   // 超开比调优
		api.PUT("/nodes/:id/region", s.setNodeRegion)   // 位置标签（仪表盘地图定位）
		api.GET("/nodes/:id/watermarks", s.nodeWatermarks)

		// 经典模式 VM（public schema）只读可见；创建/生命周期走新架构 coreapi
		//（POST /vms、任务轮询等由 SetCoreAPI 注入后挂载）。
		api.GET("/legacy/vms", s.listVMs)

		// Agent 内部 API：建机任务拉取与结果回报（见 agent.go）
		api.GET("/agent/tasks/pending", s.agentPendingTasks)
		api.POST("/agent/tasks/report", s.agentReportTask)

		// 共享带宽池
		api.POST("/pools", s.createPool)
		api.GET("/pools", s.listPools)
		api.GET("/pools/:id", s.getPool)

		// 端口带宽策略（三场景之一：创建时保障总量校验）
		api.POST("/policies", s.createPolicy)
		api.GET("/policies", s.listPolicies)
		api.GET("/policies/:id", s.getPolicy)

		// 借用仲裁（场景 2/3）与回收
		api.POST("/policies/:id/borrow", s.requestBorrow)
		api.POST("/policies/:id/release", s.releaseBorrow)
		api.GET("/events", s.listEvents)

		// 超开水位告警
		api.GET("/alerts", s.listAlerts)
	}
	if s.core != nil {
		s.core.Register(api)
	}
	return r
}

// ListenAndServe 阻塞提供 HTTP 服务。
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{Addr: addr, Handler: s.Router(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	s.log.Info("http listening", "addr", addr)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func requestLogger(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.Info("http", "method", c.Request.Method, "path", c.Request.URL.Path,
			"status", c.Writer.Status(), "dur", time.Since(start).String())
	}
}

func errStatus(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, store.ErrOvercommit):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "overcommit_exceeded"})
	case errors.Is(err, store.ErrInsufficientBW):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "insufficient_bandwidth"})
	case errors.Is(err, store.ErrConflict):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
}

func queryLimit(c *gin.Context) int {
	n, _ := strconv.Atoi(c.DefaultQuery("limit", "200"))
	return n
}

// ---------------- nodes ----------------

func (s *Server) listNodes(c *gin.Context) {
	nodes, err := s.st.ListNodes(c.Request.Context())
	if err != nil {
		errStatus(c, err)
		return
	}
	// 附带水位
	type nodeWithWM struct {
		*model.Node
		Watermarks monitor.Watermarks `json:"watermarks"`
	}
	out := make([]nodeWithWM, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodeWithWM{Node: n, Watermarks: monitor.ComputeWatermarks(n)})
	}
	c.JSON(http.StatusOK, out)
}

func (s *Server) getNode(c *gin.Context) {
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": n, "watermarks": monitor.ComputeWatermarks(n)})
}

type createNodeReq struct {
	Hostname          string  `json:"hostname" binding:"required"`
	PhysicalVCPUs     int32   `json:"physical_vcpus" binding:"required,min=1"`
	PhysicalMemMB     int64   `json:"physical_mem_mb" binding:"required,min=1"`
	PhysicalDiskGB    int64   `json:"physical_disk_gb" binding:"required,min=1"`
	PhysicalNICBwKbps int64   `json:"physical_nic_bandwidth_kbps" binding:"required,min=1"`
	CPU_ratio         float64 `json:"cpu_overcommit_ratio"`
	Mem_ratio         float64 `json:"mem_overcommit_ratio"`
	Disk_ratio        float64 `json:"disk_overcommit_ratio"`
	BW_ratio          float64 `json:"bw_overcommit_ratio"`
}

func (s *Server) createNode(c *gin.Context) {
	var q createNodeReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	n := &model.Node{
		Hostname: q.Hostname, Status: model.NodeStatusOnline,
		PhysicalVCPUs: q.PhysicalVCPUs, PhysicalMemMB: q.PhysicalMemMB,
		PhysicalDiskGB: q.PhysicalDiskGB, PhysicalNICBwKbps: q.PhysicalNICBwKbps,
		CPUOvercommitRatio: orDefault(q.CPU_ratio, 4.0), MemOvercommitRatio: orDefault(q.Mem_ratio, 1.5),
		DiskOvercommitRatio: orDefault(q.Disk_ratio, 2.0), BWOvercommitRatio: orDefault(q.BW_ratio, 1.0),
	}
	if err := s.st.CreateNode(c.Request.Context(), n); err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusCreated, n)
}

func orDefault(v, def float64) float64 {
	if v < 1 {
		return def
	}
	return v
}

type setRatiosReq struct {
	CPU  float64 `json:"cpu_overcommit_ratio" binding:"required,gte=1"`
	Mem  float64 `json:"mem_overcommit_ratio" binding:"required,gte=1"`
	Disk float64 `json:"disk_overcommit_ratio" binding:"required,gte=1"`
	BW   float64 `json:"bw_overcommit_ratio" binding:"required,gte=1"`
}

func (s *Server) setNodeRatios(c *gin.Context) {
	var q setRatiosReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := s.st.SetNodeRatios(c.Request.Context(), c.Param("id"), q.CPU, q.Mem, q.Disk, q.BW); err != nil {
		errStatus(c, err)
		return
	}
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": n, "watermarks": monitor.ComputeWatermarks(n)})
}

func (s *Server) nodeWatermarks(c *gin.Context) {
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, monitor.ComputeWatermarks(n))
}

type setRegionReq struct {
	Region string `json:"region" binding:"max=64"`
}

// setNodeRegion 设置节点位置标签；空串 = 清除（地图回落到默认位置）。
func (s *Server) setNodeRegion(c *gin.Context) {
	var q setRegionReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	region := strings.ToLower(strings.TrimSpace(q.Region))
	if err := s.st.SetNodeRegion(c.Request.Context(), c.Param("id"), region); err != nil {
		errStatus(c, err)
		return
	}
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": n, "watermarks": monitor.ComputeWatermarks(n)})
}

// ---------------- vms（经典模式：public schema 只读） ----------------

func (s *Server) listVMs(c *gin.Context) {
	vms, err := s.st.ListVMs(c.Request.Context(), c.Query("node_id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, vms)
}

// ---------------- pools / policies / borrow ----------------

type createPoolReq struct {
	TenantName        string `json:"tenant_name" binding:"required"`
	Name              string `json:"name" binding:"required"`
	TotalCapacityKbps int64  `json:"total_capacity_kbps" binding:"required,min=1"`
}

func (s *Server) createPool(c *gin.Context) {
	var q createPoolReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tenantID, err := s.st.EnsureTenant(c.Request.Context(), q.TenantName)
	if err != nil {
		errStatus(c, err)
		return
	}
	p := &model.SharedBandwidthPool{TenantID: tenantID, Name: q.Name, TotalCapacityKbps: q.TotalCapacityKbps}
	if err := s.st.CreatePool(c.Request.Context(), p); err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusCreated, p)
}

func (s *Server) listPools(c *gin.Context) {
	pools, err := s.st.ListPools(c.Request.Context(), c.Query("tenant_id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, pools)
}

func (s *Server) getPool(c *gin.Context) {
	p, err := s.st.GetPool(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

type createPolicyReq struct {
	VNICID       string  `json:"vnic_id" binding:"required"`
	Direction    string  `json:"direction" binding:"required"`
	MinKbps      int64   `json:"min_kbps" binding:"gte=0"`
	MaxKbps      int64   `json:"max_kbps" binding:"required,min=1"`
	SharedPoolID *string `json:"shared_pool_id"`
	Priority     int     `json:"priority"`
}

func (s *Server) createPolicy(c *gin.Context) {
	var q createPolicyReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	p, err := s.st.CreatePolicy(c.Request.Context(), &model.PortBandwidthPolicy{
		VNICID: q.VNICID, Direction: q.Direction,
		MinKbps: q.MinKbps, MaxKbps: q.MaxKbps, SharedPoolID: q.SharedPoolID, Priority: q.Priority,
	})
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusCreated, p)
}

func (s *Server) listPolicies(c *gin.Context) {
	list, err := s.st.ListPolicies(c.Request.Context(), c.Query("vnic_id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, list)
}

func (s *Server) getPolicy(c *gin.Context) {
	p, err := s.st.GetPolicy(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

type borrowReq struct {
	RequestedKbps int64 `json:"requested_kbps" binding:"required,min=1"`
}

// requestBorrow 场景 2（直接授予）与场景 3（抢占）统一入口。
func (s *Server) requestBorrow(c *gin.Context) {
	var q borrowReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	d, pol, err := s.st.RequestBorrow(c.Request.Context(), c.Param("id"), q.RequestedKbps)
	if err != nil {
		errStatus(c, err)
		return
	}
	httpStatus := http.StatusOK
	if d.Reason == model.BorrowReasonDenied {
		httpStatus = http.StatusConflict
	}
	c.JSON(httpStatus, gin.H{"decision": d, "policy": pol})
}

func (s *Server) releaseBorrow(c *gin.Context) {
	pol, err := s.st.ReleaseBorrow(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, pol)
}

func (s *Server) listEvents(c *gin.Context) {
	events, err := s.st.ListBorrowEvents(c.Request.Context(), c.Query("policy_id"), queryLimit(c))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, events)
}

func (s *Server) listAlerts(c *gin.Context) {
	alerts, err := s.st.ListAlerts(c.Request.Context(), c.Query("node_id"), queryLimit(c))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, alerts)
}
