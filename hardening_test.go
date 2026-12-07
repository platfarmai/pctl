package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestKongLuaSandboxAndThreeWayRedisRevocationGate(t *testing.T) {
	composeOut := renderServicesCompose([]Manifest{apiManifest("svc-demo")}, false)
	wantSandbox := "KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES: cjson,resty.redis,resty.openssl.kdf,resty.openssl.cipher,resty.random"
	if !strings.Contains(composeOut, wantSandbox) {
		t.Fatalf("renderGateway missing %q:\n%s", wantSandbox, composeOut)
	}

	releaseRaw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "compose.release.yml"))
	if err != nil {
		t.Fatalf("read compose.release.yml: %v", err)
	}
	if !strings.Contains(string(releaseRaw), wantSandbox) {
		t.Fatalf("deploy/compose.release.yml missing %q", wantSandbox)
	}

	// 1) Password == "" -> must NOT call red:auth(...)
	t.Setenv("PF_REDIS_URL", "redis://redis:6379/0")
	luaNoAuth := revocationGateLua()
	if strings.Contains(luaNoAuth, "red:auth(") {
		t.Fatalf("empty password must NOT emit red:auth(...):\n%s", luaNoAuth)
	}
	if !strings.Contains(luaNoAuth, `require("resty.redis")`) || !strings.Contains(luaNoAuth, `x-pf-user-token`) {
		t.Fatalf("revocationGateLua must require resty.redis and inspect x-pf-user-token:\n%s", luaNoAuth)
	}

	// 2) Password != "" && Username == "" -> single-arg red:auth("s3cret")
	t.Setenv("PF_REDIS_URL", "redis://:s3cret@redis:6379/1")
	luaPassOnly := revocationGateLua()
	if !strings.Contains(luaPassOnly, `if red:auth("s3cret") then`) {
		t.Fatalf("expected single-arg red:auth(\"s3cret\"), got:\n%s", luaPassOnly)
	}
	if !strings.Contains(luaPassOnly, "red:select(1)") {
		t.Fatalf("expected red:select(1), got:\n%s", luaPassOnly)
	}

	// 3) Password != "" && Username != "" -> two-arg red:auth("acluser", "s3cret")
	t.Setenv("PF_REDIS_URL", "redis://acluser:s3cret@redis:6379/6")
	luaUserPass := revocationGateLua()
	if !strings.Contains(luaUserPass, `if red:auth("acluser", "s3cret") then`) {
		t.Fatalf("expected two-arg red:auth(\"acluser\", \"s3cret\"), got:\n%s", luaUserPass)
	}
	if !strings.Contains(luaUserPass, "red:select(6)") {
		t.Fatalf("expected red:select(6), got:\n%s", luaUserPass)
	}
}

func TestKongPublicRoutesMethodsBoundariesOpenAPIDualTrackAndGates(t *testing.T) {
	t.Setenv("PF_REDIS_URL", "redis://redis:6379/0")

	m := apiManifest("svc-users")
	m.Auth.Required = true
	m.Limits.RatePerMinute = 120
	m.Mount.PublicRoutes = []string{
		"GET /console/*",
		"POST /webhook/*",
		"/account",
	}
	m.Mount.AdminRoutes = []string{
		"POST /admin/purge/*",
	}
	m.Exposes.Scopes = []NamedDecl{{Name: "users.read", Desc: "读取用户"}}
	m.OpenAPI = []OpenRoute{{Route: "GET /api/users/v1/profile", Scope: "users.read"}}

	kongYAML := renderKong([]Manifest{m}, "-----BEGIN PUBLIC KEY-----\ntest\n-----END PUBLIC KEY-----", true)

	var doc struct {
		Services []struct {
			Name   string `yaml:"name"`
			Routes []struct {
				Name    string   `yaml:"name"`
				Paths   []string `yaml:"paths"`
				Methods []string `yaml:"methods"`
				Plugins []struct {
					Name   string         `yaml:"name"`
					Config map[string]any `yaml:"config"`
				} `yaml:"plugins"`
			} `yaml:"routes"`
		} `yaml:"services"`
		Plugins []struct {
			Name   string         `yaml:"name"`
			Config map[string]any `yaml:"config"`
		} `yaml:"plugins"`
	}
	if err := yaml.Unmarshal([]byte(kongYAML), &doc); err != nil {
		t.Fatalf("invalid generated kong.yml: %v\n%s", err, kongYAML)
	}

	// Verify /platform/console has 60/min IP rate-limiting
	foundConsoleRL := false
	for _, svc := range doc.Services {
		if svc.Name == "console" {
			for _, rt := range svc.Routes {
				if rt.Name == "platform-console" {
					for _, pl := range rt.Plugins {
						if pl.Name == "rate-limiting" && pl.Config["minute"] == 60 {
							foundConsoleRL = true
						}
					}
				}
			}
		}
	}
	if !foundConsoleRL {
		t.Fatalf("expected 60/min rate-limiting on platform-console route:\n%s", kongYAML)
	}

	routeMap := map[string]struct {
		paths   []string
		methods []string
		plugins []string
	}{}
	for _, svc := range doc.Services {
		if svc.Name != "svc-users" {
			continue
		}
		for _, rt := range svc.Routes {
			var pnames []string
			for _, pl := range rt.Plugins {
				pnames = append(pnames, pl.Name)
				if pl.Name == "jwt" && pl.Config["run_on_preflight"] != false {
					t.Fatalf("route %s jwt plugin must set run_on_preflight: false, got %+v", rt.Name, pl.Config)
				}
			}
			routeMap[rt.Name] = struct {
				paths   []string
				methods []string
				plugins []string
			}{rt.Paths, rt.Methods, pnames}
		}
	}

	// 1. GET /console/* -> methods [GET, HEAD], regex boundary, rate-limiting attached
	pub0 := routeMap["svc-users-public-0"]
	if !reflect.DeepEqual(pub0.methods, []string{"GET", "HEAD"}) {
		t.Fatalf("svc-users-public-0 methods = %v, want [GET HEAD]", pub0.methods)
	}
	if !reflect.DeepEqual(pub0.plugins, []string{"rate-limiting"}) {
		t.Fatalf("svc-users-public-0 plugins = %v, want [rate-limiting]", pub0.plugins)
	}
	reConsole := regexp.MustCompile(strings.TrimPrefix(pub0.paths[0], "~"))
	if !reConsole.MatchString("/api/users/console") || !reConsole.MatchString("/api/users/console/app.js") {
		t.Fatalf("console regex %q failed to match valid console paths", pub0.paths[0])
	}
	if reConsole.MatchString("/api/users/console_admin") {
		t.Fatalf("console regex %q must NOT match prefix-collision /api/users/console_admin", pub0.paths[0])
	}

	// 2. POST /webhook/* -> methods [POST]
	pub1 := routeMap["svc-users-public-1"]
	if !reflect.DeepEqual(pub1.methods, []string{"POST"}) {
		t.Fatalf("svc-users-public-1 methods = %v, want [POST]", pub1.methods)
	}

	// 3. /account (no method prefix) -> all methods allowed (nil), boundary safe (/account vs /account_admin)
	pub2 := routeMap["svc-users-public-2"]
	if len(pub2.methods) != 0 {
		t.Fatalf("svc-users-public-2 methods = %v, want empty (all methods)", pub2.methods)
	}
	reAccount := regexp.MustCompile(strings.TrimPrefix(pub2.paths[0], "~"))
	if !reAccount.MatchString("/api/users/account") || !reAccount.MatchString("/api/users/account/security") {
		t.Fatalf("account regex %q failed to match /account or /account/security", pub2.paths[0])
	}
	if reAccount.MatchString("/api/users/account_admin") {
		t.Fatalf("account regex %q must NOT match /api/users/account_admin", pub2.paths[0])
	}

	// 4. open_api dual-track gate: supports app + access + service without blocking non-app tokens
	if strings.Contains(kongYAML, "open API requires an app token") {
		t.Fatalf("open_api gate still contains legacy app-only rejection:\n%s", kongYAML)
	}
	for _, mustContain := range []string{
		`kong.ctx.shared.pf_app_key = ak`,
		`elseif claims.tokenType ~= "access" and claims.tokenType ~= "service" then`,
		`app token forbidden on admin route`,
		`kong.service.request.clear_header("X-PF-App-Key")`,
		`pf_app_key: "return kong.ctx.shared.pf_app_key or ''"`,
		`cross-site cookie request forbidden`,
		`origin mismatch`,
		`string.find(low_path, "%2e", 1, true)`,
	} {
		if !strings.Contains(kongYAML, mustContain) {
			t.Fatalf("generated kong.yml missing %q:\n%s", mustContain, kongYAML)
		}
	}
}

func TestRotateKeysEmitsExtraJWTSecretsInKong(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "gateway"), 0o755); err != nil {
		t.Fatal(err)
	}
	origPEM, err := ensureKeys(root)
	if err != nil {
		t.Fatalf("ensureKeys: %v", err)
	}
	oldKID := pubKeyID([]byte(origPEM))
	if oldKID == "unknown" {
		t.Fatalf("expected valid RSA kid, got unknown")
	}

	if err := runRotateKeys(root); err != nil {
		t.Fatalf("runRotateKeys: %v", err)
	}
	newPEMBytes, err := os.ReadFile(filepath.Join(root, ".keys", "pf-auth.pem.pub"))
	if err != nil {
		t.Fatal(err)
	}
	newKID := pubKeyID(newPEMBytes)
	if newKID == oldKID || newKID == "unknown" {
		t.Fatalf("expected rotated distinct kid: old=%s new=%s", oldKID, newKID)
	}

	if err := runSync(root); err != nil {
		t.Fatalf("runSync after rotate-keys: %v", err)
	}
	kongBytes, err := os.ReadFile(filepath.Join(root, "gateway", "kong.yml"))
	if err != nil {
		t.Fatal(err)
	}
	kongStr := string(kongBytes)
	if !strings.Contains(kongStr, "key: "+oldKID) || !strings.Contains(kongStr, "key: "+newKID) {
		t.Fatalf("expected both old kid (%s) and new kid (%s) in kong.yml jwt_secrets:\n%s", oldKID, newKID, kongStr)
	}
}

func TestOptionalCallsStandaloneMCPNormalizationAndAutoAcceptTokens(t *testing.T) {
	var desk Manifest
	if err := yaml.Unmarshal([]byte(`
manifest: v1
id: svc-desk
version: 0.1.0
lang: go
mount:
  path: /api/desk
runtime:
  port: 8080
permissions:
  calls:
    - svc-notify:send
  optional_calls:
    - svc-rag:rag.read
    - svc-pay:pay.refund
exposes:
  scopes:
    - { name: desk.write, desc: 工单处理 }
mcp_tools:
  - name: desk.resolve_ticket
    desc: 结单归档
    route: POST /tickets/resolve
    required_scope: desk.write
`), &desk); err != nil {
		t.Fatal(err)
	}
	desk.Dir = filepath.Join("services", "svc-desk")

	var notify Manifest
	if err := yaml.Unmarshal([]byte(`
manifest: v1
id: svc-notify
version: 0.1.0
lang: go
mount:
  path: /api/notify
auth:
  required: true
  accept_service_tokens:
    - svc-users
runtime:
  port: 8080
exposes:
  scopes:
    - { name: send, desc: 发送通知 }
`), &notify); err != nil {
		t.Fatal(err)
	}
	notify.Dir = filepath.Join("services", "svc-notify")

	// 1. Standalone (svc-rag & svc-pay NOT installed): must pass validation!
	standalone := []Manifest{notify, desk}
	if err := validateManifests(standalone); err != nil {
		t.Fatalf("standalone optional_calls should pass validation, got: %v", err)
	}
	if got := desk.EffectiveCalls(standalone); !reflect.DeepEqual(got, []string{"svc-notify:send"}) {
		t.Fatalf("standalone EffectiveCalls = %v, want [svc-notify:send]", got)
	}

	// 2. Installed sibling with WRONG scope in optional_calls -> must fail validation!
	ragBad := apiManifest("svc-rag")
	ragBad.Exposes.Scopes = []NamedDecl{{Name: "other.scope"}}
	if err := validateManifests([]Manifest{notify, desk, ragBad}); err == nil || !strings.Contains(err.Error(), "rag.read") {
		t.Fatalf("expected scope validation error when optional target is installed without scope, got: %v", err)
	}

	// 3. Installed sibling with matching scope + svc-mesh with calls_mcp_catalog: true
	ragOK := apiManifest("svc-rag")
	ragOK.Auth.Required = true
	ragOK.Exposes.Scopes = []NamedDecl{{Name: "rag.read", Desc: "知识检索"}}

	var mesh Manifest
	if err := yaml.Unmarshal([]byte(`
manifest: v1
id: svc-mesh
version: 0.1.0
lang: go
mount:
  path: /api/mesh
permissions:
  calls_mcp_catalog: true
runtime:
  port: 8080
`), &mesh); err != nil {
		t.Fatal(err)
	}
	mesh.Dir = filepath.Join("services", "svc-mesh")

	cluster := []Manifest{notify, desk, ragOK, mesh}
	if err := validateManifests(cluster); err != nil {
		t.Fatalf("cluster validation failed: %v", err)
	}

	if got := desk.EffectiveCalls(cluster); !reflect.DeepEqual(got, []string{"svc-notify:send", "svc-rag:rag.read"}) {
		t.Fatalf("cluster desk EffectiveCalls = %v", got)
	}
	// MCP tool normalization: POST /tickets/resolve -> /api/desk/tickets/resolve, required_scope -> svc-desk:desk.write
	cat := mcpCatalog(cluster)
	if len(cat) != 1 || cat[0].Path != "/api/desk/tickets/resolve" || cat[0].Scope != "svc-desk:desk.write" {
		t.Fatalf("unexpected normalized MCP catalog: %+v", cat)
	}
	if got := mesh.EffectiveCalls(cluster); !reflect.DeepEqual(got, []string{"svc-desk:desk.write"}) {
		t.Fatalf("mesh EffectiveCalls via calls_mcp_catalog = %v, want [svc-desk:desk.write]", got)
	}

	// 4. Auto PF_ACCEPT_SERVICE_TOKENS & /pf/mcp-catalog.json mount
	composeYAML := renderServicesCompose(cluster, true)
	var cdoc struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
			Volumes     []string          `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &cdoc); err != nil {
		t.Fatalf("invalid compose YAML: %v\n%s", err, composeYAML)
	}
	if got := cdoc.Services["svc-notify"].Environment["PF_ACCEPT_SERVICE_TOKENS"]; got != "svc-users,svc-desk" {
		t.Fatalf("svc-notify PF_ACCEPT_SERVICE_TOKENS = %q, want %q", got, "svc-users,svc-desk")
	}
	if got := cdoc.Services["svc-rag"].Environment["PF_ACCEPT_SERVICE_TOKENS"]; got != "svc-desk" {
		t.Fatalf("svc-rag PF_ACCEPT_SERVICE_TOKENS = %q, want %q", got, "svc-desk")
	}
	if got := cdoc.Services["svc-desk"].Environment["PF_ACCEPT_SERVICE_TOKENS"]; got != "svc-mesh" {
		t.Fatalf("svc-desk PF_ACCEPT_SERVICE_TOKENS = %q, want %q", got, "svc-mesh")
	}
	meshSvc := cdoc.Services["svc-mesh"]
	if meshSvc.Environment["PF_MCP_CATALOG_FILE"] != "/pf/mcp-catalog.json" {
		t.Fatalf("svc-mesh missing PF_MCP_CATALOG_FILE: %+v", meshSvc.Environment)
	}
	if meshSvc.Environment["PF_MCP_CATALOG"] == "" {
		t.Fatalf("expected inline PF_MCP_CATALOG when < 64KB")
	}
	hasMCPMount := false
	for _, v := range meshSvc.Volumes {
		if v == "./gateway/mcp-catalog.json:/pf/mcp-catalog.json:ro" {
			hasMCPMount = true
		}
	}
	if !hasMCPMount {
		t.Fatalf("svc-mesh missing /pf/mcp-catalog.json volume mount: %v", meshSvc.Volumes)
	}

	// 5. > 64KB MCP catalog must NOT inline PF_MCP_CATALOG env var
	var big strings.Builder
	renderService(&big, mesh, cluster, "[]", strings.Repeat("x", 70000), "localhost")
	if strings.Contains(big.String(), "PF_MCP_CATALOG:") {
		t.Fatalf("PF_MCP_CATALOG must be omitted when >= 64KB:\n%s", big.String())
	}
	if !strings.Contains(big.String(), "PF_MCP_CATALOG_FILE: /pf/mcp-catalog.json") {
		t.Fatalf("PF_MCP_CATALOG_FILE must still be present when >= 64KB:\n%s", big.String())
	}
}

func TestManifestLowercaseJSONWritePluginEnvUpsertAndConsoleSecurity(t *testing.T) {
	var m Manifest
	m.ID = "svc-pay"
	m.Mount.Path = "/api/pay"
	m.Mount.PublicRoutes = []string{"POST /webhook"}
	m.Permissions.NeedsIdentity = true
	m.Permissions.Calls = []string{"svc-billing:charge"}
	m.Permissions.OptionalCalls = []string{"svc-realtime:publish"}
	m.Permissions.Egress = []string{"api.stripe.com"}
	m.Runtime.Port = 8080

	rawJSON, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, bad := decoded["Permissions"]; bad {
		t.Fatalf("Manifest JSON leaked PascalCase Permissions: %s", string(rawJSON))
	}
	perms, ok := decoded["permissions"].(map[string]any)
	if !ok || perms["needs_identity"] != true {
		t.Fatalf("expected lowercase snake_case permissions.needs_identity, got: %s", string(rawJSON))
	}
	if _, ok := perms["optional_calls"]; !ok {
		t.Fatalf("expected permissions.optional_calls in JSON: %s", string(rawJSON))
	}

	// writePluginEnv key-value upsert without duplicate keys
	root := t.TempDir()
	envDir := filepath.Join(root, ".env.plugins")
	if err := os.MkdirAll(envDir, 0o755); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(envDir, "svc-pay.env")
	initial := "# custom header\nCUSTOM_FLAG=keep\nPF_CLIENT_SECRET=old_secret\n"
	if err := os.WriteFile(envPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writePluginEnv(root, "svc-pay", map[string]string{
		"PF_CLIENT_ID":     "svc-pay",
		"PF_CLIENT_SECRET": "new_secret",
	}); err != nil {
		t.Fatalf("writePluginEnv: %v", err)
	}
	gotEnvBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	gotEnv := string(gotEnvBytes)
	if strings.Count(gotEnv, "PF_CLIENT_SECRET=") != 1 || !strings.Contains(gotEnv, "PF_CLIENT_SECRET=new_secret") {
		t.Fatalf("expected single updated PF_CLIENT_SECRET, got:\n%s", gotEnv)
	}
	if !strings.Contains(gotEnv, "CUSTOM_FLAG=keep") || !strings.Contains(gotEnv, "PF_CLIENT_ID=svc-pay") {
		t.Fatalf("expected preserved CUSTOM_FLAG and new PF_CLIENT_ID, got:\n%s", gotEnv)
	}

	// serve.go path traversal rejection (`400 invalid plugin id`)
	s := &console{root: root}
	reqInfo := httptest.NewRequest(http.MethodGet, "/api/market/info?id=../../etc/passwd", nil)
	recInfo := httptest.NewRecorder()
	s.handleMarketInfo(recInfo, reqInfo, "admin")
	if recInfo.Code != http.StatusBadRequest || !strings.Contains(recInfo.Body.String(), "invalid plugin id") {
		t.Fatalf("handleMarketInfo path traversal: code=%d body=%s", recInfo.Code, recInfo.Body.String())
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/services/{id}/toggle", func(w http.ResponseWriter, r *http.Request) {
		s.handleToggle(w, r, "admin")
	})
	mux.HandleFunc("GET /api/services/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		s.handleLogs(w, r, "admin")
	})
	reqToggle := httptest.NewRequest(http.MethodPost, "/api/services/..%2Fevil/toggle", bytes.NewBufferString(`{"enable":true}`))
	reqToggle.SetPathValue("id", "../evil")
	recToggle := httptest.NewRecorder()
	s.handleToggle(recToggle, reqToggle, "admin")
	if recToggle.Code != http.StatusBadRequest {
		t.Fatalf("handleToggle traversal expected 400, got %d: %s", recToggle.Code, recToggle.Body.String())
	}

	reqLogs := httptest.NewRequest(http.MethodGet, "/api/services/bad..id/logs", nil)
	reqLogs.SetPathValue("id", "bad..id")
	recLogs := httptest.NewRecorder()
	s.handleLogs(recLogs, reqLogs, "admin")
	if recLogs.Code != http.StatusBadRequest {
		t.Fatalf("handleLogs traversal expected 400, got %d: %s", recLogs.Code, recLogs.Body.String())
	}

	// console.html TOTP & optional_calls UI presence + handleLogin totpCode proxy normalization
	htmlStr := string(consoleHTML)
	for _, needle := range []string{"totpCode", "mfaRequired", "optional_calls"} {
		if !strings.Contains(htmlStr, needle) {
			t.Fatalf("console.html missing %q", needle)
		}
	}
	var gotAuthBody map[string]any
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotAuthBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accessToken":"tok"}`))
	}))
	defer authSrv.Close()
	s.authURL = authSrv.URL
	reqLogin := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(`{"Username":"admin","Password":"pw","totpCode":"654321"}`))
	recLogin := httptest.NewRecorder()
	s.handleLogin(recLogin, reqLogin)
	if recLogin.Code != http.StatusOK || gotAuthBody["totp"] != "654321" || gotAuthBody["totpCode"] != "654321" {
		t.Fatalf("expected handleLogin to forward both totpCode and totp=654321, got code=%d body=%+v", recLogin.Code, gotAuthBody)
	}
}

func TestSDKSyncCommandGoPfnetAndRustStaging(t *testing.T) {
	root := t.TempDir()
	// Prepare sdk/go/{pfauth,pfnet} + sdk/rust (with target/ that must be skipped) + sdk/py
	for _, pkg := range []string{"pfauth", "pfnet"} {
		d := filepath.Join(root, "sdk", "go", pkg)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, "go.mod"), []byte("module github.com/platfarmai/sdk/go/"+pkg+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, pkg+".go"), []byte("package "+pkg+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, pkg+"_test.go"), []byte("package "+pkg+"\n"), 0o644)
	}
	rustSrc := filepath.Join(root, "sdk", "rust", "src")
	rustTarget := filepath.Join(root, "sdk", "rust", "target", "debug")
	if err := os.MkdirAll(rustSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rustTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "sdk", "rust", "Cargo.toml"), []byte("[package]\nname = \"pfauth\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rustSrc, "lib.rs"), []byte("pub struct Verifier;\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rustTarget, "big.rlib"), []byte("artifact"), 0o644)

	// External Go plugin directory + internal Rust service directory
	extGoDir := filepath.Join(t.TempDir(), "svc-ext-go")
	if err := os.MkdirAll(extGoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(extGoDir, "plugin.yaml"), []byte("id: svc-ext-go\nlang: go\nmount:\n  path: /api/ext\nruntime:\n  port: 8080\n"), 0o644)

	rustSvcDir := filepath.Join(root, "services", "svc-fast")
	if err := os.MkdirAll(rustSvcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(rustSvcDir, "service.yaml"), []byte("id: svc-fast\nlang: rust\nmount:\n  path: /api/fast\nruntime:\n  port: 8080\n"), 0o644)

	// 1. Explicit target dir: pctl sdk sync <extGoDir>
	if err := runSDK(root, []string{"sync", extGoDir}); err != nil {
		t.Fatalf("runSDK explicit dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extGoDir, "sdk", "pfnet", "pfnet.go")); err != nil {
		t.Fatalf("expected staged sdk/pfnet/pfnet.go: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extGoDir, "sdk", "pfnet", "pfnet_test.go")); err == nil {
		t.Fatalf("pfnet_test.go must NOT be staged")
	}

	// 2. Default discovery in PF_SERVICES_DIR: pctl sdk sync
	if err := runSDK(root, []string{"sync"}); err != nil {
		t.Fatalf("runSDK default discovery: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rustSvcDir, "sdk", "rust", "src", "lib.rs")); err != nil {
		t.Fatalf("expected staged Rust SDK src/lib.rs: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rustSvcDir, "sdk", "rust", "target")); err == nil {
		t.Fatalf("Rust target/ build artifacts must NOT be staged")
	}
}
