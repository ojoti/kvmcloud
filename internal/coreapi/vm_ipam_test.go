package coreapi

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func TestFirstFreeIPv4(t *testing.T) {
	full := make(map[string]bool)
	for i := 10; i <= 249; i++ {
		full[fmt.Sprintf("10.0.0.%d", i)] = true
	}
	for _, tc := range []struct {
		cidr string
		used map[string]bool
		want string
	}{
		{"10.0.0.0/24", nil, "10.0.0.10/24"},
		{"10.0.0.0/24", full, ""},
		{"10.0.0.0/23", full, "10.0.1.10/23"},
		{"10.0.0.128/25", nil, "10.0.0.138/25"},
		{"10.0.0.240/28", full, "10.0.0.250/28"},
		{"10.0.0.248/29", nil, "10.0.0.250/29"},
		{"10.0.0.252/30", nil, "10.0.0.254/30"},
		{"10.0.0.252/30", map[string]bool{"10.0.0.254": true}, ""},
		{"10.0.0.254/31", nil, ""},
		{"255.255.255.255/32", nil, ""},
	} {
		t.Run(tc.cidr, func(t *testing.T) {
			got, err := firstFreeIPv4(netip.MustParsePrefix(tc.cidr), tc.used)
			if tc.want == "" {
				if !errors.Is(err, errIPv4PoolExhausted) || got.IsValid() {
					t.Fatalf("expected exhaustion, got %v, %v", got, err)
				}
			} else if err != nil || got.String() != tc.want {
				t.Fatalf("want %s, got %v, %v", tc.want, got, err)
			}
		})
	}
}

func TestCreateVMAllocatesAndDispatchesStaticIPv4(t *testing.T) {
	const cidr, want = "10.0.0.128/25", "10.0.0.139"
	var steps []sqlStep
	for _, step := range creationSteps() {
		switch step.contains {
		case "ipv4_cidr":
			step.rows = [][]driver.Value{{cidr}}
			steps = append(steps, step)
			step = sqlStep{query: true, contains: "host(private_ipv4)", rows: [][]driver.Value{{"10.0.0.138"}}}
		case "INSERT INTO kvmcloud_core.vm_nics":
			step.check = func(args []driver.NamedValue) {
				if args[5].Value != want {
					t.Errorf("NIC address = %v", args[5].Value)
				}
			}
		case "INSERT INTO kvmcloud_core.outbox_events":
			step.check = func(args []driver.NamedValue) {
				var payload struct {
					IP   string `json:"private_ipv4"`
					CIDR string `json:"private_ipv4_cidr"`
				}
				if err := json.Unmarshal([]byte(args[5].Value.(string)), &payload); err != nil ||
					payload.IP != want || payload.CIDR != cidr {
					t.Errorf("unexpected network payload: %+v, %v", payload, err)
				}
			}
		}
		steps = append(steps, step)
	}
	a, _, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(a, http.MethodPost, "/api/v1/vms", vmBody(), "create-ipam-static-001")
	if w.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestCreateVMExhaustedIPv4RollsBack(t *testing.T) {
	var steps []sqlStep
	for _, step := range creationSteps() {
		if step.contains == "ipv4_cidr" {
			step.rows = [][]driver.Value{{"10.0.0.0/30"}}
			steps = append(steps, step, sqlStep{query: true, contains: "host(private_ipv4)", rows: [][]driver.Value{{"10.0.0.2"}}})
			break
		}
		steps = append(steps, step)
	}
	a, script, _ := testAPI(t, steps, "vms:write")
	w := requestAPI(a, http.MethodPost, "/api/v1/vms", vmBody(), "create-ipam-exhausted-001")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "ipv4_pool_exhausted") ||
		script.aborts != 1 || script.commits != 0 {
		t.Fatalf("expected conflict and rollback: %d %s, %+v", w.Code, w.Body.String(), script)
	}
}
