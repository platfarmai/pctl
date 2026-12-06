package main

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMCPCatalogExplicitAndOpenAPIAutoSynthesis(t *testing.T) {
	var rag Manifest
	if err := yaml.Unmarshal([]byte(`
manifest: v1
id: svc-rag
version: 0.1.0
lang: go
mount:
  path: /api/rag
runtime:
  port: 8080
exposes:
  scopes:
    - { name: rag.read, desc: 检索企业知识库 }
open_api:
  - { route: "POST /api/rag/query", scope: rag.read }
`), &rag); err != nil {
		t.Fatal(err)
	}
	rag.Dir = "/tmp/svc-rag"

	var pay Manifest
	if err := yaml.Unmarshal([]byte(`
manifest: v1
id: svc-pay
version: 0.1.0
lang: go
mount:
  path: /api/pay
runtime:
  port: 8080
exposes:
  scopes:
    - { name: write, desc: 发起收款或退款 }
mcp_tools:
  - name: pay.create_order
    desc: 创建收款订单并返回收银台链接
    route: POST /api/pay/orders
    scope: write
  - name: pay.refund_order
    desc: 对已支付订单发起原路退款（高危操作需人工审批）
    route: POST /api/pay/refund
    scope: write
    approval_required: true
`), &pay); err != nil {
		t.Fatal(err)
	}
	pay.Dir = "/tmp/svc-pay"

	var mesh Manifest
	if err := yaml.Unmarshal([]byte(`
manifest: v1
id: svc-mesh
version: 0.1.0
lang: go
mount:
  path: /api/mesh
runtime:
  port: 8080
  env:
    - PF_MCP_CATALOG
`), &mesh); err != nil {
		t.Fatal(err)
	}
	mesh.Dir = "/tmp/svc-mesh"

	if err := validateManifests([]Manifest{rag, pay, mesh}); err != nil {
		t.Fatalf("validateManifests failed: %v", err)
	}

	entries := mcpCatalog([]Manifest{rag, pay, mesh})
	if len(entries) != 3 {
		t.Fatalf("expected 3 MCP tools (2 explicit + 1 synthesized from open_api), got %d: %+v", len(entries), entries)
	}
	if entries[0].Service != "svc-rag" || entries[0].Path != "/api/rag/query" || entries[0].Scope != "svc-rag:rag.read" {
		t.Fatalf("unexpected auto-synthesized open_api tool: %+v", entries[0])
	}
	if !entries[2].ApprovalRequired || entries[2].Scope != "svc-pay:write" {
		t.Fatalf("unexpected explicit refund tool: %+v", entries[2])
	}

	composed := renderServicesCompose([]Manifest{rag, pay, mesh}, true)
	if !strings.Contains(composed, "PF_MCP_CATALOG:") || !strings.Contains(composed, "pay.refund_order") {
		t.Fatalf("expected PF_MCP_CATALOG injected into svc-mesh compose block:\n%s", composed)
	}
}
