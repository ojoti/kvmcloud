package main

// 命令循环端到端（httptest）：领取 → 分发（unsupported kind 确定性失败）→ 回报。
// 串行互斥锁与建机循环共用，这里只验证命令路径自身。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kvm-cloud/platform/internal/agentlib"
)

func TestCreateWritesStaticNetworkFromPayload(t *testing.T) {
	const vmID = "11111111-2222-4333-8444-555555555555"
	for _, tc := range []struct {
		name, ip, cidr, address, gateway string
	}{
		{"legacy", "192.168.122.10", "", "192.168.122.10/24", "192.168.122.1"},
		{"upper subnet", "10.0.0.139", "10.0.0.128/25", "10.0.0.139/25", "10.0.0.129"},
		{"cross octet", "10.0.1.10", "10.0.0.0/23", "10.0.1.10/23", "10.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			seedDir := filepath.Join(dir, "seed", vmID)
			if err := os.MkdirAll(seedDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// FakeRunner 不执行 genisoimage，预置它的输出文件。
			if err := os.WriteFile(filepath.Join(seedDir, "seed.iso"), []byte("seed"), 0o600); err != nil {
				t.Fatal(err)
			}
			base := filepath.Join(dir, "base.qcow2")
			r := &agentlib.FakeRunner{Responses: map[string]string{
				"qemu-img info -U --output=json " + base: `{"virtual-size":8589934592}`,
			}}
			prov := &agentlib.Provisioner{R: r, DataDir: dir, BaseImage: base}
			payload, err := json.Marshal(map[string]any{
				"vm_id": vmID, "private_ipv4": tc.ip, "private_ipv4_cidr": tc.cidr,
				"spec": map[string]any{"name": "web-01", "memory_mib": 1024, "vcpus": 1, "root_disk_gib": 8},
			})
			if err != nil {
				t.Fatal(err)
			}
			ok, msg, _ := (&commandClient{}).execute(context.Background(), slog.Default(), prov,
				agentCommand{Kind: "vm.create", Payload: payload})
			if !ok {
				t.Fatal(msg)
			}
			path := filepath.Join(seedDir, "network-config")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.Join(r.Calls, "\n"), path) ||
				!strings.Contains(string(data), "addresses: ["+tc.address+"]") ||
				!strings.Contains(string(data), "via: "+tc.gateway+"\n") ||
				!strings.Contains(string(data), "addresses: ["+tc.gateway+"]") {
				t.Fatalf("unexpected network-config: %s, calls: %v", data, r.Calls)
			}
		})
	}
}

func TestCreateAppliesQoSToDomainMAC(t *testing.T) {
	const vmID = "11111111-2222-4333-8444-555555555555"
	dom := agentlib.DomainName(vmID)
	for _, tc := range []struct {
		name, mac string
		min, max  int64
		tcFails   bool
	}{
		{"assigned MAC", "52:54:00:AB:CD:EF", 1000, 5000, false},
		{"legacy MAC", "", 1000, 5000, false},
		{"no policy", "", 0, 0, false},
		{"best effort", "", 0, 5000, false},
		{"QoS failure leaves VM running", "52:54:00:ab:cd:ef", 1000, 5000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mac := strings.ToLower(tc.mac)
			if mac == "" {
				mac = agentlib.MACFromVMID(vmID)
			}
			r := &agentlib.FakeRunner{Responses: map[string]string{
				"virsh dominfo " + dom:   "Id: 1",
				"virsh domstate " + dom:  "running",
				"virsh domiflist " + dom: "vnet1 bridge virbr0 virtio 52:54:00:00:00:01\nvnet7 bridge virbr0 virtio " + mac,
			}}
			if tc.tcFails {
				r.ErrByCmd = map[string]error{
					"tc qdisc replace dev vnet7 root handle 1: htb default 10": errors.New("tc failed"),
				}
			}
			var p createPayload
			p.VMID, p.MAC = vmID, tc.mac
			p.Spec.Name, p.Spec.VCPUs, p.Spec.MemoryMiB, p.Spec.RootDiskGiB = "web-01", 2, 2048, 20
			p.Spec.Bandwidth.MinKbps, p.Spec.Bandwidth.MaxKbps = tc.min, tc.max
			payload, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			ok, msg, state := (&commandClient{}).execute(context.Background(), log,
				&agentlib.Provisioner{R: r}, agentCommand{Kind: "vm.create", Payload: payload})
			if !ok || msg != "" || state != "running" {
				t.Fatalf("unexpected result: %v %q %q", ok, msg, state)
			}
			calls := strings.Join(r.Calls, "\n")
			switch {
			case tc.max == 0:
				if strings.Contains(calls, "domiflist") || strings.Contains(calls, "tc ") {
					t.Fatalf("no policy should skip QoS: %s", calls)
				}
			case tc.min == 0:
				if !strings.Contains(calls, "rate 1kbit ceil 5000kbit") || strings.Contains(calls, "qdisc del") {
					t.Fatalf("best effort must retain the ceiling: %s", calls)
				}
			case tc.tcFails:
				if !strings.Contains(calls, "tc qdisc replace dev vnet7") || strings.Contains(calls, "tc class") {
					t.Fatalf("expected tc to stop at failed qdisc: %s", calls)
				}
			default:
				if strings.Count(calls, "dev vnet7") != 3 || !strings.Contains(calls, "rate 1000kbit ceil 5000kbit") {
					t.Fatalf("missing QoS on assigned interface: %s", calls)
				}
			}
		})
	}
}

func TestBandwidthCommandKeepsZeroGuaranteeBounded(t *testing.T) {
	const vmID = "11111111-2222-4333-8444-555555555555"
	const mac = "52:54:00:ab:cd:ef"
	for _, tc := range []struct {
		min, max int64
		want     string
	}{
		{0, 1, "rate 1kbit ceil 1kbit"},
		{0, 10000, "rate 1kbit ceil 10000kbit"},
		{500, 10000, "rate 500kbit ceil 10000kbit"},
		{-1, 100, ""}, {0, 0, ""}, {100, 99, ""}, {1, 1_000_000_000_001, ""},
	} {
		r := &agentlib.FakeRunner{Responses: map[string]string{
			"virsh domiflist " + agentlib.DomainName(vmID): "vnet7 bridge virbr0 virtio " + mac,
		}}
		payload, err := json.Marshal(bandwidthPayload{VMID: vmID, MAC: mac, MinKbps: tc.min, MaxKbps: tc.max})
		if err != nil {
			t.Fatal(err)
		}
		ok, msg, _ := (&commandClient{}).execute(context.Background(), slog.Default(),
			&agentlib.Provisioner{R: r}, agentCommand{Kind: "vm.bandwidth", Payload: payload})
		if tc.want == "" {
			if ok || msg != "invalid_bandwidth_spec" || len(r.Calls) != 0 {
				t.Errorf("invalid policy %+v: %v %q calls %v", tc, ok, msg, r.Calls)
			}
		} else if !ok || len(r.Calls) != 4 || !strings.Contains(r.Calls[2], tc.want) {
			t.Errorf("policy %+v: %v %q calls %v", tc, ok, msg, r.Calls)
		}
	}
}

func TestReinstallWithoutImageFailsBeforeDomainOperations(t *testing.T) {
	for _, payload := range []string{`{}`, `{"image":null}`, `{"image":{}}`} {
		r := &agentlib.FakeRunner{}
		cmd := agentCommand{Kind: "vm.reinstall", VMID: "11111111-2222-4333-8444-555555555555", Payload: json.RawMessage(payload)}
		ok, msg, state := (&commandClient{}).execute(context.Background(), slog.Default(), &agentlib.Provisioner{R: r}, cmd)
		if ok || msg != "reinstall_image_unavailable" || state != "" || len(r.Calls) != 0 {
			t.Fatalf("payload %s: got %v %q %q, calls %v", payload, ok, msg, state, r.Calls)
		}
	}
}

func TestRestoreCommandHonorsPowerTarget(t *testing.T) {
	const vm = "11111111-2222-4333-8444-555555555555"
	dom := agentlib.DomainName(vm)
	for _, tc := range []struct {
		name, target, listed, current, want string
		define, start, noDisk               bool
	}{
		{"stopped", "stopped", "", "shut off", "stopped", true, false, false},
		{"stopped replay", "stopped", dom, "shut off", "stopped", false, false, false},
		{"running", "running", "", "shut off", "running", true, true, false},
		{"running replay", "running", dom, "running", "running", false, false, false},
		{"legacy", "", "", "shut off", "running", true, true, false},
		{"unexpected power", "stopped", dom, "running", "", false, false, false},
		{"invalid target", "deleted", "", "shut off", "", false, false, false},
		{"missing disk", "stopped", "", "shut off", "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			vmDir := filepath.Join(dir, "vms", vm)
			if err := os.MkdirAll(vmDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"domain.xml", "disk.qcow2"} {
				if name == "disk.qcow2" && tc.noDisk {
					continue
				}
				if err := os.WriteFile(filepath.Join(vmDir, name), []byte("fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := &agentlib.FakeRunner{Responses: map[string]string{
				"virsh list --all --name": tc.listed,
				"virsh domstate " + dom:   tc.current,
			}}
			payload, err := json.Marshal(recyclePayload{VMID: vm, RestoreTarget: tc.target})
			if err != nil {
				t.Fatal(err)
			}
			ok, msg, state := (&commandClient{}).execute(context.Background(), slog.Default(),
				&agentlib.Provisioner{R: r, DataDir: dir}, agentCommand{Kind: "vm.restore", Payload: payload})
			calls := strings.Join(r.Calls, "\n")
			if ok != (tc.want != "") || state != tc.want ||
				strings.Contains(calls, "virsh define ") != tc.define || strings.Contains(calls, "virsh start ") != tc.start ||
				strings.Contains(calls, "virsh destroy ") {
				t.Fatalf("got ok=%v state=%q err=%q calls=%v", ok, state, msg, r.Calls)
			}
		})
	}
}

func TestManagedRootSnapshotCommands(t *testing.T) {
	const vm = "11111111-2222-4333-8444-555555555555"
	const volume = "452c258f-55f5-44dd-a83d-238015aa1a19"
	const snapshot = "1d88f518-bd08-427f-95ae-16ba358f6deb"
	const empty = `{"format":"qcow2"}`
	const present = `{"format":"qcow2","snapshots":[{"name":"` + snapshot + `"}]}`
	for _, tc := range []struct {
		name, action, state, info, flag string
		ok                              bool
	}{
		{"create", "", "shut off", empty, "-c", true},
		{"delete", "delete", "shut off", present, "-d", true},
		{"replayed create", "", "shut off", present, "", true},
		{"replayed delete", "delete", "shut off", empty, "", true},
		{"running", "", "running", empty, "", false},
		{"unknown state", "delete", "", present, "", false},
		{"bad metadata", "", "shut off", "invalid", "", false},
		{"wrong format", "delete", "shut off", `{"format":"raw"}`, "", false},
		{"unknown action", "other", "shut off", empty, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			vmDir := filepath.Join(dir, "vms", vm)
			if err := os.MkdirAll(vmDir, 0o755); err != nil {
				t.Fatal(err)
			}
			disk := filepath.Join(vmDir, "disk.qcow2")
			if err := os.WriteFile(disk, []byte("disk"), 0o600); err != nil {
				t.Fatal(err)
			}
			r := &agentlib.FakeRunner{Responses: map[string]string{
				"virsh domstate " + agentlib.DomainName(vm): tc.state,
				"qemu-img info --output=json " + disk:       tc.info,
			}}
			payload, err := json.Marshal(map[string]string{
				"root_vm_id": vm, "backend": "qcow2", "volume_id": volume, "volume_ref": volume,
				"snapshot_id": snapshot, "snapshot_name": snapshot, "action": tc.action,
			})
			if err != nil {
				t.Fatal(err)
			}
			ok, msg, _ := (&commandClient{}).execute(context.Background(), slog.Default(),
				&agentlib.Provisioner{DataDir: dir, R: r}, agentCommand{Kind: "volume.snapshot", Payload: payload})
			if ok != tc.ok {
				t.Fatalf("unexpected result: ok=%t error=%s calls=%v", ok, msg, r.Calls)
			}
			if tc.flag == "" {
				if strings.Contains(strings.Join(r.Calls, "\n"), "qemu-img snapshot") {
					t.Fatalf("unexpected disk mutation: %v", r.Calls)
				}
			} else if len(r.Calls) != 3 || r.Calls[2] != "qemu-img snapshot "+tc.flag+" "+snapshot+" "+disk {
				t.Fatalf("wrong snapshot command: %v", r.Calls)
			}
		})
	}
}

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
