package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMarketFileSourceSearchAndNormalize(t *testing.T) {
	tmp := t.TempDir()
	catYAML := `plugins:
  - id: svc-pay
    title: 多渠道支付中心
    desc: Stripe / PayPal / 微信 / 支付宝 收付退查插件
    category: payment
    tags: [stripe, paypal, wxpay, alipay]
`
	if err := os.WriteFile(filepath.Join(tmp, "catalog.yaml"), []byte(catYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	pdir := filepath.Join(tmp, "plugins", "svc-pay")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	idxYAML := `id: svc-pay
title: 多渠道支付中心
desc: Stripe / PayPal / 微信 / 支付宝 收付退查插件
category: payment
tags: [stripe, paypal, wxpay, alipay]
versions:
  - version: 0.1.0
    image: ghcr.io/platfarmai/svc-pay
    digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    published: "2026-12-04"
    manifest:
      manifest: v1
      id: svc-pay
      version: 0.1.0
      mount:
        path: /api/pay
      auth:
        required: true
      permissions:
        needs_identity: true
        calls: [svc-billing:write]
        egress: [api.stripe.com]
      runtime:
        port: 8080
        health: /healthz
        outbound_proxy: optional
`
	if err := os.WriteFile(filepath.Join(pdir, "index.yaml"), []byte(idxYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PF_MARKET_INDEX", "file:///"+filepath.ToSlash(tmp))
	items, errs := listAllMarketCatalog()
	if len(errs) > 0 {
		t.Fatalf("unexpected errs: %v", errs)
	}
	if len(items) != 1 || items[0].ID != "svc-pay" {
		t.Fatalf("expected 1 item svc-pay, got %+v", items)
	}
	if items[0].PermissionTier != "orange" {
		t.Fatalf("expected orange tier, got %s", items[0].PermissionTier)
	}
	if items[0].MountPath != "/api/pay" {
		t.Fatalf("expected mount /api/pay, got %s", items[0].MountPath)
	}

	entry, err := loadMarketEntryAnySource("svc-pay")
	if err != nil {
		t.Fatalf("loadMarketEntryAnySource: %v", err)
	}
	v, err := pickVersion(entry, "")
	if err != nil {
		t.Fatalf("pickVersion: %v", err)
	}
	m := v.Manifest
	normalizeThirdPartyManifest(&m, "svc-pay")
	if !m.IsThirdParty() || m.Runtime.OutboundProxy != "" {
		t.Fatalf("expected third-party with cleared outbound_proxy, got trust=%q outbound_proxy=%q", m.Trust, m.Runtime.OutboundProxy)
	}
	if len(m.Permissions.Egress) != 1 || m.Permissions.Egress[0] != "api.stripe.com" {
		t.Fatalf("expected egress preserved, got %+v", m.Permissions.Egress)
	}
}

func TestFetchHTTPOnceStatusCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/catalog.yaml") {
			_, _ = w.Write([]byte("plugins: []\n"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	data, err := fetchIndexFile(srv.URL, "catalog.yaml")
	if err != nil || !strings.Contains(string(data), "plugins:") {
		t.Fatalf("expected catalog.yaml, got data=%q err=%v", string(data), err)
	}
	if _, err := fetchIndexFile(srv.URL, "missing.yaml"); err == nil {
		t.Fatalf("expected error on 404")
	}
}
