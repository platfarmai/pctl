package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// renderServicesCompose 生成 docker-compose.services.yml：
// gateway（多宿主进所有插件网络）+ plugin-pg（有第三方插件时）+ 各服务 + 插件网络。
// gateway/plugin-pg 放生成文件的原因：它们的 networks 列表随插件增减（附录 H.4）。
//
// servicesOnly=true 时只输出服务定义，不含 gateway / networks / volumes：
// 镜像部署（compose.release.yml）的运行目录自带 gateway 与网络，两边都定义会冲突
// （"service gateway depends on undefined service redis"）。开关见 PF_COMPOSE_SERVICES_ONLY。
func renderServicesCompose(manifests []Manifest, servicesOnly bool) string {
	var pluginNets []string
	hasThirdParty := false
	for _, m := range manifests {
		if m.IsThirdParty() {
			hasThirdParty = true
			pluginNets = append(pluginNets, m.NetworkName())
		}
	}

	var b strings.Builder
	b.WriteString(generatedHeader)
	b.WriteString("services:\n")
	if !servicesOnly {
		renderGateway(&b, pluginNets)
		if hasThirdParty {
			renderPluginPG(&b, pluginNets)
		}
	}
	hasEgress := false
	catalog := scopeCatalogJSON(manifests)
	mcpCat := mcpCatalogJSON(manifests)
	noProxy := synthesizedNoProxy(manifests)
	for _, m := range manifests {
		renderService(&b, m, manifests, catalog, mcpCat, noProxy)
		if m.IsThirdParty() && len(m.Permissions.Egress) > 0 {
			renderEgressProxy(&b, m)
			hasEgress = true
		}
	}
	if servicesOnly {
		// 网络与卷由运行目录的 compose.yml 负责，这里重复定义会冲突。
		return b.String()
	}
	if len(pluginNets) > 0 || hasEgress {
		b.WriteString("\nnetworks:\n")
		for _, n := range pluginNets {
			fmt.Fprintf(&b, "  %s:\n    internal: true # 断外网；需 egress 的插件走代理（附录 H.4 + specs/024）\n", n)
		}
		if hasEgress {
			b.WriteString("  egress-net: {} # egress sidecar 的出网侧（specs/024）\n")
		}
	}
	if hasThirdParty {
		b.WriteString("\nvolumes:\n  pf-plugin-pg-data:\n")
	}
	return b.String()
}

func renderGateway(b *strings.Builder, pluginNets []string) {
	b.WriteString(`  gateway:
    image: kong:3.9
    environment:
      KONG_DATABASE: "off"
      KONG_DECLARATIVE_CONFIG: /kong/kong.yml
      KONG_PROXY_ACCESS_LOG: /dev/stdout
      KONG_PROXY_ERROR_LOG: /dev/stderr
      KONG_ADMIN_LISTEN: "127.0.0.1:8001"
      KONG_DNS_ORDER: A,CNAME
      KONG_DNS_VALID_TTL: "5"
      KONG_NGINX_WORKER_PROCESSES: ${KONG_NGINX_WORKER_PROCESSES:-1} # Redis 限流时可改为 auto
      KONG_UNTRUSTED_LUA: sandbox # pre-function 需 require（SSO/scope 校验 specs/006+009，响应加密附录 F）
      KONG_UNTRUSTED_LUA_SANDBOX_REQUIRES: cjson,resty.redis,resty.openssl.kdf,resty.openssl.cipher,resty.random
    ports:
      - "${PF_GATEWAY_PORT:-18000}:8000"
    volumes:
      - ./gateway/kong.yml:/kong/kong.yml:ro
    depends_on:
      auth:
        condition: service_healthy` + redisDepends() + `
    healthcheck:
      test: ["CMD", "kong", "health"]
      interval: 5s
      timeout: 3s
      retries: 10
    networks:
` + netList(append([]string{"core-net"}, pluginNets...)))
}

func renderPluginPG(b *strings.Builder, pluginNets []string) {
	b.WriteString(`  plugin-pg: # 插件专属 PG 实例：平台 PG 与插件网络物理隔离（附录 H.3）
    image: postgres:18-alpine
    environment:
      POSTGRES_USER: postgres
      POSTGRES_PASSWORD: ${PLUGIN_PG_PASSWORD:-plugin_pg_local}
    volumes:
      - pf-plugin-pg-data:/var/lib/postgresql
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres"]
      interval: 5s
      timeout: 3s
      retries: 10
    networks:
` + netList(append([]string{"core-net"}, pluginNets...)))
}

// scopeCatalogEntry 开放平台可授权给 app 的一个 scope。
type scopeCatalogEntry struct {
	Service string   `json:"service"`
	Name    string   `json:"name"`
	Desc    string   `json:"desc"`
	Routes  []string `json:"routes"`
}

// scopeCatalog 汇总所有启用服务里被 open_api 路由引用的 scope（清单顺序 + 声明顺序）。
// 只在 exposes.scopes 声明、没有开放路由的 scope 是给服务 token 用的，授权给 app 没有意义，不收录。
func scopeCatalog(manifests []Manifest) []scopeCatalogEntry {
	out := []scopeCatalogEntry{}
	for _, m := range manifests {
		routes := map[string][]string{}
		for _, o := range m.OpenAPI {
			routes[o.Scope] = append(routes[o.Scope], o.Method()+" "+o.Path())
		}
		for _, s := range m.Exposes.Scopes {
			if len(routes[s.Name]) == 0 {
				continue
			}
			out = append(out, scopeCatalogEntry{Service: m.ID, Name: s.Name, Desc: s.Desc, Routes: routes[s.Name]})
		}
	}
	return out
}

func scopeCatalogJSON(manifests []Manifest) string {
	raw, err := json.Marshal(scopeCatalog(manifests))
	if err != nil {
		return "[]"
	}
	return string(raw)
}

type mcpCatalogEntry struct {
	Name             string         `json:"name"`
	Service          string         `json:"service"`
	Desc             string         `json:"desc"`
	Method           string         `json:"method"`
	Path             string         `json:"path"`
	Scope            string         `json:"scope"`
	ApprovalRequired bool           `json:"approvalRequired"`
	InputSchema      map[string]any `json:"inputSchema,omitempty"`
}

var nonToolIdentRE = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

// mcpCatalog 自动汇聚全平台所有启用服务的显式 mcp_tools，并为未显式声明但暴露了 open_api 的路由自动合成受控 MCP 工具。
func mcpCatalog(manifests []Manifest) []mcpCatalogEntry {
	out := []mcpCatalogEntry{}
	seenName := map[string]bool{}
	seenRoute := map[string]bool{}

	qualifyScope := func(svcID, sc string) string {
		sc = strings.TrimSpace(sc)
		if sc == "" || strings.Contains(sc, ":") {
			return sc
		}
		return svcID + ":" + sc
	}

	for _, m := range manifests {
		scopeDesc := map[string]string{}
		for _, s := range m.Exposes.Scopes {
			scopeDesc[s.Name] = s.Desc
		}
		for _, t := range m.MCPTools {
			tPath := t.NormalizedPath(m.Mount.Path)
			sc := t.EffectiveScope(m.ID)
			key := m.ID + ":" + t.Method() + " " + tPath
			seenRoute[key] = true
			seenName[t.Name] = true
			desc := strings.TrimSpace(t.Desc)
			if desc == "" {
				desc = scopeDesc[sc]
			}
			out = append(out, mcpCatalogEntry{
				Name:             t.Name,
				Service:          m.ID,
				Desc:             desc,
				Method:           t.Method(),
				Path:             tPath,
				Scope:            qualifyScope(m.ID, sc),
				ApprovalRequired: t.ApprovalRequired,
				InputSchema:      t.InputSchema,
			})
		}
		for _, o := range m.OpenAPI {
			key := m.ID + ":" + o.Method() + " " + o.Path()
			if seenRoute[key] || strings.Contains(o.Path(), "*") {
				continue
			}
			rawTail := strings.TrimPrefix(o.Path(), m.Mount.Path)
			clean := strings.Trim(nonToolIdentRE.ReplaceAllString(m.ID+"_"+strings.ToLower(o.Method())+"_"+rawTail, "_"), "_")
			if clean == "" || seenName[clean] {
				continue
			}
			seenName[clean] = true
			desc := scopeDesc[o.Scope]
			if desc == "" {
				desc = fmt.Sprintf("%s %s (%s)", o.Method(), o.Path(), m.ID)
			}
			out = append(out, mcpCatalogEntry{
				Name:             clean,
				Service:          m.ID,
				Desc:             desc,
				Method:           o.Method(),
				Path:             o.Path(),
				Scope:            qualifyScope(m.ID, o.Scope),
				ApprovalRequired: o.Method() == "DELETE",
			})
		}
	}
	return out
}

func mcpCatalogJSON(manifests []Manifest) string {
	raw, err := json.Marshal(mcpCatalog(manifests))
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// composeLiteral 把任意字符串写成 compose 里的 YAML 单引号标量：
// `'` 写成 `''`；`$` 写成 `$$`，否则 compose 会把它当变量插值。
func composeLiteral(s string) string {
	s = strings.ReplaceAll(s, "$", "$$")
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// synthesizedNoProxy 自动合成全平台内网直连白名单，杜绝声明 outbound_proxy 的服务把内网调用发往代理。
func synthesizedNoProxy(manifests []Manifest) string {
	hosts := []string{
		"localhost", "127.0.0.1", "::1", "host.docker.internal",
		"gateway", "auth", "console", "postgres", "plugin-pg", "redis", "minio",
		"loki", "promtail", "prometheus", "grafana", "outbound-proxy", "ai-cli-worker",
		".internal", ".local",
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range hosts {
		seen[h] = true
		out = append(out, h)
	}
	for _, m := range manifests {
		if m.ID != "" && !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m.ID)
		}
	}
	return strings.Join(out, ",")
}

const mcpCatalogInlineMaxBytes = 65536

// effectiveAcceptServiceTokens 自动合并显式声明的 auth.accept_service_tokens 与全平台所有经 EffectiveCalls 声明调用本服务的上游调用方 ID。
func effectiveAcceptServiceTokens(m Manifest, all []Manifest) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, s := range m.Auth.AcceptServiceTokens {
		add(s)
	}
	if m.ID != "" {
		for _, caller := range all {
			if caller.ID == "" {
				continue
			}
			for _, call := range caller.EffectiveCalls(all) {
				target, _, ok := strings.Cut(strings.TrimSpace(call), ":")
				if !ok {
					target = strings.TrimSpace(call)
				}
				if target == m.ID {
					add(caller.ID)
					break
				}
			}
		}
	}
	return out
}

func renderService(b *strings.Builder, m Manifest, all []Manifest, catalogJSON, mcpCatalogJSONStr, noProxy string) {
	fmt.Fprintf(b, "  %s:\n", m.ID)
	if m.IsThirdParty() {
		image := m.Source.Image
		if m.Source.Digest != "" {
			image = strings.SplitN(image, "@", 2)[0] + "@" + m.Source.Digest
		}
		fmt.Fprintf(b, "    image: %s\n", image)
		fmt.Fprintf(b, "    env_file: [.env.plugins/%s.env]\n", m.ID)
		b.WriteString("    read_only: true\n    security_opt: [\"no-new-privileges:true\"]\n")
		if m.Resources.Memory != "" {
			fmt.Fprintf(b, "    mem_limit: %s\n", m.Resources.Memory)
		}
		if m.Resources.Cpus != "" {
			fmt.Fprintf(b, "    cpus: %s\n", m.Resources.Cpus)
		}
	} else {
		fmt.Fprintf(b, "    build: %s\n", buildContext(m))
	}
	hasEgress := m.IsThirdParty() && len(m.Permissions.Egress) > 0
	wantsOutboundProxy := !m.IsThirdParty() && (m.Runtime.OutboundProxy == "optional" || m.Runtime.OutboundProxy == "required")
	needsIdentity := !m.IsThirdParty() || m.Permissions.NeedsIdentity
	consumesMCP := m.ConsumesMCPCatalog()
	acceptTokens := effectiveAcceptServiceTokens(m, all)
	effCalls := m.EffectiveCalls(all)
	dbSchema := ""
	if !m.IsThirdParty() {
		dbSchema = m.SchemaName()
	}
	if len(m.Runtime.Env) > 0 || len(acceptTokens) > 0 || (!m.IsThirdParty() && len(effCalls) > 0) || m.Data.TablePrefix != "" || dbSchema != "" || hasEgress || wantsOutboundProxy || needsIdentity || consumesMCP {
		b.WriteString("    environment:\n")
		emittedEnv := map[string]bool{}
		if needsIdentity {
			b.WriteString("      JWT_EXTRA_PUB_DIR: /pf/jwt-extra\n")
			emittedEnv["JWT_EXTRA_PUB_DIR"] = true
		}
		if dbSchema != "" {
			b.WriteString("      PF_SHARED_DATABASE_URL: ${DATABASE_URL:-}\n")
			fmt.Fprintf(b, "      PF_DB_SCHEMA: %s\n", dbSchema)
			emittedEnv["PF_SHARED_DATABASE_URL"] = true
			emittedEnv["PF_DB_SCHEMA"] = true
		}
		if hasEgress { // specs/024：出网只能走白名单代理
			fmt.Fprintf(b, "      HTTP_PROXY: http://egress-%s:3128\n", m.ID)
			fmt.Fprintf(b, "      HTTPS_PROXY: http://egress-%s:3128\n", m.ID)
			fmt.Fprintf(b, "      http_proxy: http://egress-%s:3128\n", m.ID)
			fmt.Fprintf(b, "      https_proxy: http://egress-%s:3128\n", m.ID)
			b.WriteString("      NO_PROXY: gateway,plugin-pg,localhost,127.0.0.1\n")
			b.WriteString("      no_proxy: gateway,plugin-pg,localhost,127.0.0.1\n")
			for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy"} {
				emittedEnv[k] = true
			}
		}
		if wantsOutboundProxy {
			b.WriteString("      PF_OUTBOUND_PROXY: ${PF_OUTBOUND_PROXY:-}\n")
			b.WriteString("      HTTP_PROXY: ${PF_OUTBOUND_PROXY:-}\n")
			b.WriteString("      HTTPS_PROXY: ${PF_OUTBOUND_PROXY:-}\n")
			b.WriteString("      ALL_PROXY: ${PF_OUTBOUND_PROXY:-}\n")
			b.WriteString("      http_proxy: ${PF_OUTBOUND_PROXY:-}\n")
			b.WriteString("      https_proxy: ${PF_OUTBOUND_PROXY:-}\n")
			b.WriteString("      all_proxy: ${PF_OUTBOUND_PROXY:-}\n")
			fmt.Fprintf(b, "      NO_PROXY: %s\n", noProxy)
			fmt.Fprintf(b, "      no_proxy: %s\n", noProxy)
			for _, k := range []string{"PF_OUTBOUND_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy"} {
				emittedEnv[k] = true
			}
		}
		if consumesMCP {
			b.WriteString("      PF_MCP_CATALOG_FILE: /pf/mcp-catalog.json\n")
			emittedEnv["PF_MCP_CATALOG_FILE"] = true
			emittedEnv["PF_MCP_CATALOG"] = true
			if len(mcpCatalogJSONStr) < mcpCatalogInlineMaxBytes {
				fmt.Fprintf(b, "      PF_MCP_CATALOG: %s\n", composeLiteral(mcpCatalogJSONStr))
			}
		}
		for _, v := range m.Runtime.Env {
			if emittedEnv[v] {
				continue
			}
			emittedEnv[v] = true
			if v == "PF_REDIS_URL" {
				fmt.Fprintf(b, "      %s: ${PF_REDIS_URL:-redis://redis:6379/0}\n", v)
				continue
			}
			if v == "LOKI_URL" { // specs/013：默认空 → 用量视图显示"未启用"
				fmt.Fprintf(b, "      %s: ${LOKI_URL:-}\n", v)
				continue
			}
			if v == "PF_SCOPE_CATALOG" { // 开放 scope 目录由清单生成，不从 .env 取（svc-openapi 用它渲染授权勾选项）
				fmt.Fprintf(b, "      %s: %s\n", v, composeLiteral(catalogJSON))
				continue
			}
			// 服务专属变量优先，未配置时静默置空并由服务内 pform.EnvDSN 自动回落到单库 PF_SHARED_DATABASE_URL + PF_DB_SCHEMA。
			fmt.Fprintf(b, "      %s: ${%s:-${%s:-}}\n", v, scopedEnvName(m.ID, v), v)
		}
		if !m.IsThirdParty() && len(effCalls) > 0 {
			for _, credVar := range []string{"PF_CLIENT_ID", "PF_CLIENT_SECRET"} {
				if !emittedEnv[credVar] {
					emittedEnv[credVar] = true
					fmt.Fprintf(b, "      %s: ${%s:-${%s:-}}\n", credVar, scopedEnvName(m.ID, credVar), credVar)
				}
			}
		}
		if len(acceptTokens) > 0 {
			joined := strings.Join(acceptTokens, ",")
			if strings.Contains(joined, "*") {
				joined = composeLiteral(joined)
			}
			fmt.Fprintf(b, "      PF_ACCEPT_SERVICE_TOKENS: %s\n", joined)
		}
		if m.Data.TablePrefix != "" { // specs/007：仅非空时注入
			fmt.Fprintf(b, "      PF_TABLE_PREFIX: %s\n", m.Data.TablePrefix)
		}
	}
	// 验签公钥挂载：第一方默认给；第三方按 needs_identity（公钥非密，可安全下发）；MCP 消费方挂载只读目录文件
	var vols []string
	if !m.IsThirdParty() || m.Permissions.NeedsIdentity {
		vols = append(vols,
			"./.keys/pf-auth.pem.pub:/pf/jwt.pub:ro",
			"./.keys/jwks-extra:/pf/jwt-extra:ro",
		)
	}
	if consumesMCP {
		vols = append(vols, "./gateway/mcp-catalog.json:/pf/mcp-catalog.json:ro")
	}
	if len(vols) > 0 {
		b.WriteString("    volumes:\n")
		for _, vol := range vols {
			b.WriteString("      - " + vol + "\n")
		}
	}
	if wantsOutboundProxy {
		b.WriteString("    extra_hosts:\n      - \"host.docker.internal:host-gateway\"\n")
	}
	drain := m.Runtime.DrainSeconds
	if drain <= 0 {
		drain = 25
	}
	port := m.Runtime.Port
	if port <= 0 {
		port = 8080
	}
	fmt.Fprintf(b, "    stop_grace_period: %ds\n", drain+5)
	renderHealthcheck(b, m, port)
	nets := []string{m.NetworkName()}
	if wantsOutboundProxy {
		nets = append(nets, "proxy-net")
	}
	for _, en := range m.Runtime.ExtraNetworks {
		en = strings.TrimSpace(en)
		if en != "" && en != m.NetworkName() && !(wantsOutboundProxy && en == "proxy-net") {
			nets = append(nets, en)
		}
	}
	b.WriteString("    networks:\n" + netList(nets))
}

// composeServicesOnly 判断是否只输出服务定义。
// 显式设 PF_COMPOSE_SERVICES_ONLY 优先；否则自动检测：运行目录的 compose.yml
// 若已定义 gateway（镜像部署 compose.release.yml 就是如此），生成文件里再定义一次会冲突。
func composeServicesOnly(root string) bool {
	switch strings.ToLower(strings.TrimSpace(envFromRoot(root, "PF_COMPOSE_SERVICES_ONLY"))) {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	}
	raw, err := os.ReadFile(filepath.Join(root, "compose.yml"))
	if err != nil {
		return false
	}
	return regexp.MustCompile(`(?m)^\s{2}gateway:`).Match(raw)
}

// buildContext 返回第一方服务的构建上下文（相对运行目录）。
// 清单可能来自 PF_SERVICES_DIR 指定的其它目录（如 _src/services），
// 写死 ./services/<id> 会让 compose 找不到 Dockerfile。
func buildContext(m Manifest) string {
	if m.Dir == "" {
		return "./services/" + m.ID
	}
	rel, err := filepath.Rel(m.Root, m.Dir)
	if err != nil {
		return "./services/" + m.ID
	}
	return "./" + filepath.ToSlash(rel)
}

// scopedEnvName 把 svc-ads + DATABASE_URL 变成 SVC_ADS_DATABASE_URL，
// 让每个服务能独立配置同名变量，互不影响。
func scopedEnvName(id, name string) string {
	prefix := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(id))
	return prefix + "_" + name
}

// renderHealthcheck 生成健康检查。
// 默认探活方式不能假设镜像里有 wget：精简 Alpine / distroless / scratch 都没有，
// 会导致服务明明正常却一直 unhealthy。默认改用 PID 1 存活检查（任何镜像都可用）。
// 需要真正的就绪探测时，在清单里写 runtime.healthcheck: http（要求镜像自带 wget 或 curl）。
func renderHealthcheck(b *strings.Builder, m Manifest, port int) {
	b.WriteString("    healthcheck:\n")
	switch strings.ToLower(strings.TrimSpace(m.Runtime.Healthcheck)) {
	case "http":
		fmt.Fprintf(b, "      test: [\"CMD\", \"wget\", \"-qO-\", \"http://127.0.0.1:%d/readyz\"]\n", port)
	case "none":
		b.WriteString("      disable: true\n")
		return
	default:
		b.WriteString("      test: [\"CMD-SHELL\", \"kill -0 1\"]\n")
	}
	b.WriteString("      interval: 5s\n      timeout: 3s\n      retries: 3\n      start_period: 15s\n")
}

// renderEgressProxy 域名白名单出网代理 sidecar（specs/024）：
// 双宿主（插件网 + egress-net），插件容器经 HTTP(S)_PROXY 出网，白名单外一律拒绝。
func renderEgressProxy(b *strings.Builder, m Manifest) {
	fmt.Fprintf(b, "  egress-%s:\n", m.ID)
	b.WriteString("    image: ubuntu/squid:latest\n")
	fmt.Fprintf(b, "    volumes:\n      - ./gateway/egress-%s.conf:/etc/squid/squid.conf:ro\n", m.ID)
	b.WriteString("    extra_hosts:\n      - \"host.docker.internal:host-gateway\"\n")
	b.WriteString("    networks:\n" + netList([]string{m.NetworkName(), "egress-net", "proxy-net"}))
}

func redisDepends() string {
	// PF_REDIS_EXTERNAL=1：redis 不在本 compose 内（宿主/外部实例），不能声明依赖。
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("PF_REDIS_EXTERNAL"))); v == "1" || v == "true" || v == "yes" {
		return ""
	}
	if redisRateLimit() {
		return `
      redis:
        condition: service_started`
	}
	return ""
}

func netList(nets []string) string {
	var b strings.Builder
	for _, n := range nets {
		b.WriteString("      - " + n + "\n")
	}
	return b.String()
}
