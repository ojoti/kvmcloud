package main

// 命令循环端到端（httptest）：领取 → 分发（unsupported kind 确定性失败）→ 回报。
// 串行互斥锁与建机循环共用，这里只验证命令路径自身。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kvm-cloud/platform/internal/agentlib"
)

func TestCommandLoop_UnsupportedKindFailsDeterministically(t *testing.T) {
	var reportBody map[string]any
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/commands/pending":
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": []map[string]any{{
				"event_id": "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee",
				"task_id":  "tttttttt-tttt-4ttt-8ttt-tttttttttttt",
				"vm_id":    "vvvvvvvv-vvvv-4vvv-8vvv-vvvvvvvvvvvv",
				// v0.9.1：vm.reset_password 已实现；这里用仍未支持的类型
				// （跨集群存储复制属独立工程）验证"未知 kind 确定性失败"。
				"kind":     "volume.replicate",
				"payload":  json.RawMessage(`{"event_id":"e","task_id":"t","volume_id":"v"}`),
			}}})
		case "/api/v1/agent/commands/report":
			_ = json.NewDecoder(r.Body).Decode(&reportBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	cc := &commandClient{http: srv.Client(), baseURL: srv.URL, hostname: "node-01"}
	prov := &agentlib.Provisioner{R: &agentlib.FakeRunner{}, DataDir: t.TempDir()}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	commands, err := cc.fetchPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0].Kind != "volume.replicate" {
		t.Fatalf("unexpected commands: %+v", commands)
	}
	cc.handleCommand(ctx, log, prov, commands[0])

	if reportBody == nil {
		t.Fatal("no report received")
	}
	if ok, _ := reportBody["ok"].(bool); ok {
		t.Fatal("unsupported kind must report failure")
	}
	if code, _ := reportBody["error"].(string); code != "unsupported_kind" {
		t.Fatalf("error code = %v", reportBody["error"])
	}
}
