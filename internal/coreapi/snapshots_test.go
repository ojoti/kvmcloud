package coreapi

import (
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"
)

func snapshotQuotaSteps(volumeCount, tenantCount int64) []sqlStep {
	return []sqlStep{
		{contains: "set_config", affected: 1},
		{contains: "INSERT INTO kvmcloud_core.idempotency_keys", affected: 1},
		{query: true, contains: "FROM kvmcloud_core.tenants", rows: [][]driver.Value{{testTenant.String()}}},
		{query: true, contains: "FROM kvmcloud_core.volumes", rows: [][]driver.Value{{"node-01", "qcow2", "available"}}},
		{query: true, contains: "COUNT(*) FILTER", rows: [][]driver.Value{{volumeCount, tenantCount}}},
	}
}

func TestCreateSnapshotRejectsQuotaExceeded(t *testing.T) {
	tests := []struct {
		name         string
		volumeCount  int64
		tenantCount  int64
	}{
		{name: "volume limit", volumeCount: maxSnapshotsPerVolume, tenantCount: maxSnapshotsPerVolume},
		{name: "tenant limit", volumeCount: 0, tenantCount: maxSnapshotsPerTenant},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api, script, _ := testAPI(t, snapshotQuotaSteps(tt.volumeCount, tt.tenantCount), "volumes:write")
			response := requestAPI(api, http.MethodPost,
				"/api/v1/volumes/"+testVM.String()+"/snapshots",
				`{"name":"before-upgrade"}`, "snapshot-quota-test-001")
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "snapshot_quota_exceeded") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if script.commits != 0 || script.aborts != 1 {
				t.Fatalf("quota rejection must roll back: %+v", script)
			}
		})
	}
}
