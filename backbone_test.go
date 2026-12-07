package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackboneInitAndCrossBorderRelayRender(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "gateway"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docker-compose.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runBackbone(root, []string{"init"}); err != nil {
		t.Fatalf("backbone init failed: %v", err)
	}
	topoPath := filepath.Join(root, "deploy", "backbone", "topology.yaml")
	outDir := filepath.Join(root, "deploy", "backbone", "out")
	if err := runBackboneRender(root, topoPath, outDir); err != nil {
		t.Fatalf("backbone render failed: %v", err)
	}

	// Verify cn-shenzhen routes us-west (10.200.0.3/32) via hk-relay (10.200.0.2/32) without 0.0.0.0/0 hijack!
	cnWG, err := os.ReadFile(filepath.Join(outDir, "cn-shenzhen", "wg0.conf"))
	if err != nil {
		t.Fatalf("read cn-shenzhen wg0.conf: %v", err)
	}
	cnStr := string(cnWG)
	if strings.Contains(cnStr, "\nAllowedIPs = 0.0.0.0/0") {
		t.Fatalf("wg0.conf must NEVER hijack default route 0.0.0.0/0:\n%s", cnStr)
	}
	if !strings.Contains(cnStr, "AllowedIPs = 10.200.0.2/32, 10.200.0.3/32") {
		t.Fatalf("expected cn-shenzhen to route us-west VIP via hk-relay, got:\n%s", cnStr)
	}

	// Verify hk-relay enables strict CIDR forwarding
	hkWG, err := os.ReadFile(filepath.Join(outDir, "hk-relay", "wg0.conf"))
	if err != nil {
		t.Fatalf("read hk-relay wg0.conf: %v", err)
	}
	if !strings.Contains(string(hkWG), "net.ipv4.ip_forward=1") || !strings.Contains(string(hkWG), "10.200.0.0/24") {
		t.Fatalf("expected hk-relay CIDR forwarding rules, got:\n%s", string(hkWG))
	}

	// Verify generated Kong *_UPSTREAMS snippet
	upEnv, err := os.ReadFile(filepath.Join(outDir, "upstreams.env"))
	if err != nil {
		t.Fatalf("read upstreams.env: %v", err)
	}
	if !strings.Contains(string(upEnv), "SVC_PAY_UPSTREAMS=10.200.0.3:8080") ||
		!strings.Contains(string(upEnv), "SVC_CATALOG_UPSTREAMS=10.200.0.1:8080") {
		t.Fatalf("unexpected upstreams.env:\n%s", string(upEnv))
	}
}
