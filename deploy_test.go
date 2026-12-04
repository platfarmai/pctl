package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedEnvName_whenHyphenatedID_thenUpperSnake(t *testing.T) {
	if got := scopedEnvName("svc-ads", "DATABASE_URL"); got != "SVC_ADS_DATABASE_URL" {
		t.Fatalf("got %q", got)
	}
	if got := scopedEnvName("auth", "DATABASE_URL"); got != "AUTH_DATABASE_URL" {
		t.Fatalf("got %q", got)
	}
}

func TestRenderHealthcheck_whenDefault_thenNoWgetDependency(t *testing.T) {
	// 精简镜像没有 wget，默认探活不能依赖它，否则服务正常也会一直 unhealthy。
	var b strings.Builder
	renderHealthcheck(&b, Manifest{}, 8080)
	out := b.String()
	if strings.Contains(out, "wget") {
		t.Fatalf("default healthcheck must not need wget:\n%s", out)
	}
	if !strings.Contains(out, "kill -0 1") {
		t.Fatalf("want PID check, got:\n%s", out)
	}
}

func TestRenderHealthcheck_whenHTTPOptIn_thenUsesReadyz(t *testing.T) {
	var m Manifest
	m.Runtime.Healthcheck = "http"
	var b strings.Builder
	renderHealthcheck(&b, m, 9000)
	out := b.String()
	if !strings.Contains(out, "http://127.0.0.1:9000/readyz") {
		t.Fatalf("got:\n%s", out)
	}
}

func TestRenderHealthcheck_whenNone_thenDisabled(t *testing.T) {
	var m Manifest
	m.Runtime.Healthcheck = "none"
	var b strings.Builder
	renderHealthcheck(&b, m, 8080)
	out := b.String()
	if !strings.Contains(out, "disable: true") {
		t.Fatalf("got:\n%s", out)
	}
	if strings.Contains(out, "interval") {
		t.Fatalf("disabled healthcheck must not emit interval:\n%s", out)
	}
}

func TestBuildContext_whenCustomServicesDir_thenFollowsManifest(t *testing.T) {
	// 清单来自 _src/services 时，构建上下文必须跟着走，
	// 否则 compose 会去 ./services/ 找 Dockerfile 而找不到。
	m := Manifest{ID: "svc-ads", Root: "/run", Dir: "/run/_src/services/svc-ads"}
	if got := buildContext(m); got != "./_src/services/svc-ads" {
		t.Fatalf("got %q", got)
	}
}

func TestBuildContext_whenDefaultLayout_thenServicesPath(t *testing.T) {
	m := Manifest{ID: "svc-demo", Root: "/run", Dir: "/run/services/svc-demo"}
	if got := buildContext(m); got != "./services/svc-demo" {
		t.Fatalf("got %q", got)
	}
}

func TestBuildContext_whenDirMissing_thenFallback(t *testing.T) {
	if got := buildContext(Manifest{ID: "svc-x"}); got != "./services/svc-x" {
		t.Fatalf("got %q", got)
	}
}

func TestRenderServicesCompose_whenServicesOnly_thenNoGatewayOrNetworks(t *testing.T) {
	// 镜像部署的 compose.yml 自带 gateway 与网络；生成文件再定义一次会让
	// docker compose 报 "gateway depends on undefined service redis"。
	m := Manifest{ID: "svc-ads", Root: "/run", Dir: "/run/_src/services/svc-ads"}
	out := renderServicesCompose([]Manifest{m}, true)
	for _, forbidden := range []string{"  gateway:", "\nnetworks:", "\nvolumes:"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("services-only 输出不应含 %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "  svc-ads:") {
		t.Fatalf("服务定义丢失:\n%s", out)
	}
}

func TestRenderServicesCompose_whenFullMode_thenKeepsGateway(t *testing.T) {
	m := Manifest{ID: "svc-ads", Root: "/run", Dir: "/run/services/svc-ads"}
	out := renderServicesCompose([]Manifest{m}, false)
	if !strings.Contains(out, "  gateway:") {
		t.Fatalf("完整模式必须含 gateway:\n%s", out)
	}
}

func TestComposeServicesOnly_whenRunDirHasGateway_thenAutoDetect(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "compose.yml"),
		[]byte("services:\n  gateway:\n    image: kong:3.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !composeServicesOnly(root) {
		t.Fatal("运行目录已有 gateway 时应自动切到 services-only")
	}
}

func TestComposeServicesOnly_whenNoComposeYml_thenFull(t *testing.T) {
	if composeServicesOnly(t.TempDir()) {
		t.Fatal("源码仓布局应保持完整模式")
	}
}

func TestComposeServicesOnly_whenExplicitlyDisabled_thenFull(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "compose.yml"),
		[]byte("services:\n  gateway:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"),
		[]byte("PF_COMPOSE_SERVICES_ONLY=0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if composeServicesOnly(root) {
		t.Fatal("显式关闭应优先于自动检测")
	}
}

func TestServicesDirs_whenUnset_thenDefaultServices(t *testing.T) {
	root := t.TempDir()
	got := servicesDirs(root)
	want := filepath.Join(root, "services")
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %v want [%s]", got, want)
	}
}

func TestServicesDirs_whenEnvSet_thenResolvedRelativeToRoot(t *testing.T) {
	// 镜像部署没有 services/，插件源码放在 _src/services，必须能指过去。
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"),
		[]byte("PF_SERVICES_DIR=_src/services\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := servicesDirs(root)
	want := filepath.Join(root, "_src", "services")
	if len(got) != 1 || got[0] != want {
		t.Fatalf("got %v want [%s]", got, want)
	}
}

func TestLoadManifests_whenCustomServicesDir_thenFound(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "_src", "services", "svc-demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "id: svc-demo\nname: Demo\ntrust: first-party\nenabled: true\n"
	if err := os.WriteFile(filepath.Join(dir, "plugin.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"),
		[]byte("PF_SERVICES_DIR=_src/services\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := loadManifests(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "svc-demo" {
		t.Fatalf("got %+v", got)
	}
}

func TestStageSDK_whenGoService_thenCopiesAllGoSDKPackagesWithoutTests(t *testing.T) {
	root := t.TempDir()
	for _, pkg := range []string{"pfauth", "pform", "pfinertia"} {
		dir := filepath.Join(root, "sdk", "go", pkg)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/platfarmai/sdk/go/"+pkg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.sum"), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pkg+".go"), []byte("package "+pkg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pkg+"_test.go"), []byte("package "+pkg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	svcDir := filepath.Join(root, "services", "svc-demo")
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := stageSDK(root, []Manifest{{ID: "svc-demo", Lang: "go", Dir: svcDir}}); err != nil {
		t.Fatalf("stageSDK failed: %v", err)
	}

	for _, pkg := range []string{"pfauth", "pform", "pfinertia"} {
		for _, wantFile := range []string{"go.mod", "go.sum", pkg + ".go"} {
			if _, err := os.Stat(filepath.Join(svcDir, "sdk", pkg, wantFile)); err != nil {
				t.Fatalf("missing staged file sdk/%s/%s: %v", pkg, wantFile, err)
			}
		}
		if _, err := os.Stat(filepath.Join(svcDir, "sdk", pkg, pkg+"_test.go")); err == nil {
			t.Fatalf("unexpected *_test.go staged into sdk/%s", pkg)
		}
	}
}

func TestRenderKong_whenMultiHostUpstreamsConfigured_thenEmitsUpstreamGroupWithHealthcheck(t *testing.T) {
	t.Setenv("SVC_AI_UPSTREAMS", "10.0.1.11:8080, 10.0.1.12:8080")
	var m Manifest
	m.ID = "svc-ai"
	m.Mount.Path = "/api/ai"
	m.Runtime.Port = 8080

	out := renderKong([]Manifest{m}, "-----BEGIN PUBLIC KEY-----\ntest\n-----END PUBLIC KEY-----", false)
	for _, want := range []string{
		"url: http://svc-ai.upstream:8080",
		"upstreams:",
		"name: svc-ai.upstream",
		"target: 10.0.1.11:8080",
		"target: 10.0.1.12:8080",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("renderKong missing %q in output:\n%s", want, out)
		}
	}
}

func TestPermissionTierAndMarketSources(t *testing.T) {
	var m Manifest
	if got := permissionTier(m); got != "green" {
		t.Fatalf("want green, got %s", got)
	}
	m.Permissions.NeedsIdentity = true
	if got := permissionTier(m); got != "yellow" {
		t.Fatalf("want yellow, got %s", got)
	}
	m.Permissions.Calls = []string{"svc-file:read"}
	if got := permissionTier(m); got != "orange" {
		t.Fatalf("want orange, got %s", got)
	}

	t.Setenv("PF_MARKET_REGISTRIES", "https://a.example.com/idx/, file:///tmp/local-market/")
	srcs := marketIndexSources()
	if len(srcs) != 2 || srcs[0] != "https://a.example.com/idx" || srcs[1] != "file:///tmp/local-market" {
		t.Fatalf("unexpected marketIndexSources: %+v", srcs)
	}
}

func TestOutboundProxyComposeInjectionAndSquidCachePeer(t *testing.T) {
	var ai, demo, plugin Manifest
	ai.ID = "svc-ai"
	ai.Mount.Path = "/api/ai"
	ai.Runtime.Port = 8080
	ai.Runtime.OutboundProxy = "optional"
	ai.Runtime.ExtraNetworks = []string{"ai-worker-net"}

	demo.ID = "svc-demo"
	demo.Mount.Path = "/api/demo"
	demo.Runtime.Port = 8080

	plugin.ID = "svc-plugin-rss"
	plugin.Trust = "third-party"
	plugin.Source.Image = "ghcr.io/org/rss:1.0"
	plugin.Mount.Path = "/api/rss"
	plugin.Runtime.Port = 8080
	plugin.Permissions.Egress = []string{".openai.com"}

	compose := renderServicesCompose([]Manifest{ai, demo, plugin}, false)
	for _, want := range []string{
		"PF_OUTBOUND_PROXY: ${PF_OUTBOUND_PROXY:-}",
		"HTTPS_PROXY: ${PF_OUTBOUND_PROXY:-}",
		"NO_PROXY: localhost,127.0.0.1,::1,host.docker.internal,gateway,auth,console,postgres,plugin-pg,redis,minio,loki,promtail,prometheus,grafana,outbound-proxy,ai-cli-worker,.internal,.local,svc-ai,svc-demo,svc-plugin-rss",
		"- proxy-net",
		"- ai-worker-net",
	} {
		if !strings.Contains(compose, want) {
			t.Fatalf("compose missing %q:\n%s", want, compose)
		}
	}

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "gateway"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PF_OUTBOUND_PROXY", "http://outbound-proxy:7897")
	if err := writeEgressConfs(root, []Manifest{plugin}); err != nil {
		t.Fatalf("writeEgressConfs: %v", err)
	}
	conf, err := os.ReadFile(filepath.Join(root, "gateway", "egress-svc-plugin-rss.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(conf), "cache_peer outbound-proxy parent 7897 0 no-query default") {
		t.Fatalf("squid conf missing cache_peer chaining:\n%s", string(conf))
	}
}
