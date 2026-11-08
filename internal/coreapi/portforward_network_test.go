package coreapi

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

var testPublicIP = uuid.MustParse("55555555-5555-4555-8555-555555555555")

func TestDeletePublicIPSchedulesNATSyncForExistingMappings(t *testing.T) {
	steps := []sqlStep{
		{contains: "set_config"},
		{query: true, contains: "FROM kvmcloud_core.public_ips", rows: [][]driver.Value{{testNode.String(), "active"}}},
		{contains: "UPDATE kvmcloud_core.public_ips", affected: 1},
		{query: true, contains: "FROM kvmcloud_core.port_forwardings pf", rows: [][]driver.Value{{testVM.String()}}},
		{contains: "UPDATE kvmcloud_core.port_forwardings", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.tasks", check: func(args []driver.NamedValue) {
			if args[2].Value != testVM.String() || args[3].Value != testNode.String() || args[4].Value != "vm.nat" {
				t.Errorf("unexpected NAT task args: %#v", args)
			}
		}},
		{contains: "INSERT INTO kvmcloud_core.outbox_events", check: func(args []driver.NamedValue) {
			if args[3].Value != testNode.String() || args[4].Value != "kvmcloud.commands."+testNode.String() {
				t.Errorf("unexpected NAT outbox args: %#v", args)
			}
			var payload struct {
				VMID   string `json:"vm_id"`
				Action string `json:"action"`
			}
			if err := json.Unmarshal([]byte(args[5].Value.(string)), &payload); err != nil {
				t.Errorf("decode NAT payload: %v", err)
			} else if payload.VMID != testVM.String() || payload.Action != "sync" {
				t.Errorf("unexpected NAT payload: %+v", payload)
			}
		}},
		{contains: "INSERT INTO kvmcloud_core.audit_logs"},
	}
	a, script, _ := testAPI(t, steps, "settings:write")
	response := requestAPI(a, http.MethodDelete, "/api/v1/public-ips/"+testPublicIP.String(), "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if script.commits != 1 || script.aborts != 0 {
		t.Fatalf("disable plus NAT sync must commit atomically: %+v", script)
	}
}

func TestDeletePublicIPWithoutMappingsDoesNotScheduleNATSync(t *testing.T) {
	steps := []sqlStep{
		{contains: "set_config"},
		{query: true, contains: "FROM kvmcloud_core.public_ips", rows: [][]driver.Value{{testNode.String(), "active"}}},
		{contains: "UPDATE kvmcloud_core.public_ips", affected: 1},
		{query: true, contains: "FROM kvmcloud_core.port_forwardings pf"},
		{contains: "INSERT INTO kvmcloud_core.audit_logs"},
	}
	a, script, _ := testAPI(t, steps, "settings:write")
	response := requestAPI(a, http.MethodDelete, "/api/v1/public-ips/"+testPublicIP.String(), "", "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if script.commits != 1 || script.aborts != 0 {
		t.Fatalf("disable should commit without scheduling an empty NAT sync: %+v", script)
	}
}

func TestCreatePortForwardingRejectsDisabledIPAndGatewayMismatch(t *testing.T) {
	cases := []struct {
		name          string
		gatewayNodeID string
		ipState       string
		wantStatus    int
	}{
		{name: "disabled IP", gatewayNodeID: testNode.String(), ipState: "disabled", wantStatus: http.StatusConflict},
		{name: "gateway on another node", gatewayNodeID: testCluster.String(), ipState: "active", wantStatus: http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := []sqlStep{
				{contains: "set_config"},
				{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1},
				{query: true, contains: "FROM kvmcloud_core.vms v", rows: [][]driver.Value{{"running", testNode.String(), testNetwork.String(), "10.0.0.7"}}},
				{query: true, contains: "FROM kvmcloud_core.public_ips", rows: [][]driver.Value{{"38.55.252.16", tc.gatewayNodeID, tc.ipState}}},
			}
			a, script, _ := testAPI(t, steps, "vms:write")
			body := `{"public_ip_id":"` + testPublicIP.String() + `","protocol":"tcp","external_port":8443,"internal_port":443}`
			response := requestAPI(a, http.MethodPost, "/api/v1/vms/"+testVM.String()+"/port-forwardings", body, "network-check-16")
			if response.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", response.Code, tc.wantStatus, response.Body.String())
			}
			if script.commits != 0 || script.aborts != 1 {
				t.Fatalf("rejected mapping should roll back before writes: %+v", script)
			}
		})
	}
}
