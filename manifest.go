package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Manifest：service.yaml（第一方）/ plugin.yaml（第三方，超集）的类型化表示。
// 契约见 docs/architecture-v2.md §3 + 附录 H.1。
type Manifest struct {
	SpecVersion string `yaml:"manifest,omitempty" json:"manifest,omitempty"` // 权限声明规范版本（specs/003）；空 = v1
	ID          string `yaml:"id" json:"id"`
	Version     string `yaml:"version,omitempty" json:"version,omitempty"`
	Lang        string `yaml:"lang,omitempty" json:"lang,omitempty"`
	Trust       string `yaml:"trust,omitempty" json:"trust,omitempty"` // ""/first-party | third-party
	Source      struct {
		Type   string `yaml:"type,omitempty" json:"type,omitempty"` // build（默认）| image
		Image  string `yaml:"image,omitempty" json:"image,omitempty"`
		Digest string `yaml:"digest,omitempty" json:"digest,omitempty"`
	} `yaml:"source,omitempty" json:"source,omitempty"`
	Mount struct {
		Path         string   `yaml:"path" json:"path"`
		StripPath    bool     `yaml:"strip_path,omitempty" json:"strip_path,omitempty"`
		PublicRoutes []string `yaml:"public_routes,omitempty" json:"public_routes,omitempty"`
		AdminRoutes  []string `yaml:"admin_routes,omitempty" json:"admin_routes,omitempty"`
		// Website 根站点插件（企业官网等）：mount.path 必须为 "/"，全站公开、免认证，
		// 网关根路由改指该服务（替代 auth 的平台索引）。每实例至多一个。
		Website bool `yaml:"website,omitempty" json:"website,omitempty"`
		// BrowserPages 仅根站点可用：浏览器（Accept 含 text/html）访问这些平台保留路径时
		// 交给站点渲染成页面；程序调用（Accept 不含 text/html）仍由 auth 返回 JSON。
		// 可选值见 websiteBrowserPages。不声明则这些路径只有 JSON。
		BrowserPages []string `yaml:"browser_pages,omitempty" json:"browser_pages,omitempty"`
	} `yaml:"mount" json:"mount"`
	Auth struct {
		Required            bool     `yaml:"required" json:"required"`
		AcceptServiceTokens []string `yaml:"accept_service_tokens,omitempty" json:"accept_service_tokens,omitempty"`
	} `yaml:"auth" json:"auth"`
	// Crypto 响应加密（附录 F）：网关对匹配响应做 AES-GCM，默认关。
	Crypto struct {
		EncryptResponse bool     `yaml:"encrypt_response,omitempty" json:"encrypt_response,omitempty"`
		Exempt          []string `yaml:"exempt,omitempty" json:"exempt,omitempty"`
	} `yaml:"crypto,omitempty" json:"crypto,omitempty"`
	Permissions struct {
		NeedsIdentity   bool     `yaml:"needs_identity,omitempty" json:"needs_identity,omitempty"`
		Calls           []string `yaml:"calls,omitempty" json:"calls,omitempty"`
		OptionalCalls   []string `yaml:"optional_calls,omitempty" json:"optional_calls,omitempty"`
		CallsMCPCatalog bool     `yaml:"calls_mcp_catalog,omitempty" json:"calls_mcp_catalog,omitempty"`
		Egress          []string `yaml:"egress,omitempty" json:"egress,omitempty"`
	} `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	Limits struct {
		RatePerMinute int `yaml:"rate_per_minute,omitempty" json:"rate_per_minute,omitempty"`
	} `yaml:"limits,omitempty" json:"limits,omitempty"`
	Resources struct {
		Memory string `yaml:"memory,omitempty" json:"memory,omitempty"`
		Cpus   string `yaml:"cpus,omitempty" json:"cpus,omitempty"`
	} `yaml:"resources,omitempty" json:"resources,omitempty"`
	Runtime struct {
		Port   int    `yaml:"port" json:"port"`
		Health string `yaml:"health,omitempty" json:"health,omitempty"`
		// Healthcheck 探活方式：""/pid（默认，任何镜像可用）| http（需镜像自带 wget）| none
		Healthcheck   string   `yaml:"healthcheck,omitempty" json:"healthcheck,omitempty"`
		DrainSeconds  int      `yaml:"drain_seconds,omitempty" json:"drain_seconds,omitempty"` // SIGTERM 优雅上限，默认 25（specs/005）
		OutboundProxy string   `yaml:"outbound_proxy,omitempty" json:"outbound_proxy,omitempty"` // "" | optional | required（第一方服务按需接入统一出网代理）
		ExtraNetworks []string `yaml:"extra_networks,omitempty" json:"extra_networks,omitempty"` // 第一方服务受控附加网络（如 ai-worker-net）
		Env           []string `yaml:"env,omitempty" json:"env,omitempty"`
	} `yaml:"runtime" json:"runtime"`
	Data struct {
		Database    string `yaml:"database,omitempty" json:"database,omitempty"`
		Schema      string `yaml:"schema,omitempty" json:"schema,omitempty"`             // 可选独立 Schema 名（默认自动由 id 派生，如 svc_oauth）
		TablePrefix string `yaml:"table_prefix,omitempty" json:"table_prefix,omitempty"` // 可选表前缀（specs/007）；空=不加，否则须 ^[a-z][a-z0-9_]*_$
	} `yaml:"data,omitempty" json:"data,omitempty"`
	Roles struct { // ② 我定义什么角色给用户（specs/003；语义永远在服务代码）
		Vocabulary []NamedDecl `yaml:"vocabulary,omitempty" json:"vocabulary,omitempty"`
		Bootstrap  string      `yaml:"bootstrap,omitempty" json:"bootstrap,omitempty"` // 仅允许 platform-admin=<role>
	} `yaml:"roles,omitempty" json:"roles,omitempty"`
	Exposes struct { // ③ 我暴露什么 scope 给其它服务（calls 的校验目标）
		Scopes []NamedDecl `yaml:"scopes,omitempty" json:"scopes,omitempty"`
	} `yaml:"exposes,omitempty" json:"exposes,omitempty"`
	OpenAPI  []OpenRoute   `yaml:"open_api,omitempty" json:"open_api,omitempty"`   // 开放平台路由→scope 映射（specs/009）
	MCPTools []MCPToolDecl `yaml:"mcp_tools,omitempty" json:"mcp_tools,omitempty"` // Agent Mesh / MCP 工具契约声明（零 Sidecar 自动汇聚）
	Docs     struct {      // 可选：服务自己的 OpenAPI 文档地址，聚合进网关 /docs
		OpenAPI string `yaml:"openapi,omitempty" json:"openapi,omitempty"`
	} `yaml:"docs,omitempty" json:"docs,omitempty"`
	AdminUI struct { // 可嵌入的管理后台入口（specs/006）
		Path  string `yaml:"path,omitempty" json:"path,omitempty"`   // 相对 mount.path，如 /console
		Embed bool   `yaml:"embed,omitempty" json:"embed,omitempty"` // 允许被平台壳 iframe 嵌入
		Title string `yaml:"title,omitempty" json:"title,omitempty"` // 壳里显示的名字
		Icon  string `yaml:"icon,omitempty" json:"icon,omitempty"`   // 可选图标 key
	} `yaml:"admin_ui,omitempty" json:"admin_ui,omitempty"`
	Test struct {
		Command string `yaml:"command,omitempty" json:"command,omitempty"`
		Extra   string `yaml:"extra,omitempty" json:"extra,omitempty"` // 业务自有测试命令，check --e2e 在三件套之后执行
	} `yaml:"test,omitempty" json:"test,omitempty"`

	Dir  string `yaml:"-" json:"-"` // 清单所在目录
	Root string `yaml:"-" json:"-"` // 运行目录，用于把 Dir 算成相对的构建上下文
}

// NamedDecl 角色/scope 声明：name 给机器，desc 给通用 UI 与市场弹窗渲染。
type NamedDecl struct {
	Name string `yaml:"name" json:"name"`
	Desc string `yaml:"desc,omitempty" json:"desc,omitempty"`
}

// OpenRoute 开放平台路由声明（specs/009）：route 如 "GET /api/demo/data"，scope 须在 exposes.scopes。
type OpenRoute struct {
	Route string `yaml:"route" json:"route"`
	Scope string `yaml:"scope" json:"scope"`
}

// MCPToolDecl Agent Mesh 工具声明：允许服务或插件向 svc-mesh / MCP 客户端自描述可调用能力与高危审批要求。
type MCPToolDecl struct {
	Name             string         `yaml:"name" json:"name"`
	Desc             string         `yaml:"desc,omitempty" json:"desc,omitempty"`
	Route            string         `yaml:"route" json:"route"`
	Scope            string         `yaml:"scope,omitempty" json:"scope,omitempty"`
	RequiredScope    string         `yaml:"required_scope,omitempty" json:"-"`
	ApprovalRequired bool           `yaml:"approval_required,omitempty" json:"approval_required,omitempty"`
	InputSchema      map[string]any `yaml:"input_schema,omitempty" json:"input_schema,omitempty"`
}

func (t MCPToolDecl) Method() string {
	f := strings.Fields(t.Route)
	if len(f) == 2 {
		return strings.ToUpper(f[0])
	}
	return "POST"
}

func (t MCPToolDecl) Path() string {
	f := strings.Fields(t.Route)
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

// EffectiveScope 返回工具声明的有效本地 scope 名（支持 required_scope 别名及可选 <svc-id>: 前缀剥离）。
func (t MCPToolDecl) EffectiveScope(svcID string) string {
	s := strings.TrimSpace(t.Scope)
	if s == "" {
		s = strings.TrimSpace(t.RequiredScope)
	}
	if svcID != "" && strings.HasPrefix(s, svcID+":") {
		s = strings.TrimPrefix(s, svcID+":")
	}
	return s
}

// NormalizedPath 归一化 MCP 工具路由路径：若路径以 "/" 开头且尚未包含 mount.path 前缀，则自动补全 mount.path。
func (t MCPToolDecl) NormalizedPath(mountPath string) string {
	p := t.Path()
	if !strings.HasPrefix(p, "/") {
		return p
	}
	base := strings.TrimRight(strings.TrimSpace(mountPath), "/")
	if base == "" {
		return p
	}
	if p != base && !strings.HasPrefix(p, base+"/") {
		return base + p
	}
	return p
}

func normalizeManifest(m *Manifest) {
	if m == nil {
		return
	}
	for i := range m.MCPTools {
		if strings.TrimSpace(m.MCPTools[i].Scope) == "" && strings.TrimSpace(m.MCPTools[i].RequiredScope) != "" {
			m.MCPTools[i].Scope = m.MCPTools[i].EffectiveScope(m.ID)
		} else if m.MCPTools[i].Scope != "" {
			m.MCPTools[i].Scope = m.MCPTools[i].EffectiveScope(m.ID)
		}
		if norm := m.MCPTools[i].NormalizedPath(m.Mount.Path); norm != "" && norm != m.MCPTools[i].Path() {
			f := strings.Fields(m.MCPTools[i].Route)
			if len(f) == 2 {
				m.MCPTools[i].Route = strings.ToUpper(f[0]) + " " + norm
			} else {
				m.MCPTools[i].Route = norm
			}
		}
	}
}

// Method 返回 route 的 HTTP 方法（默认 GET）。
func (o OpenRoute) Method() string {
	f := strings.Fields(o.Route)
	if len(f) == 2 {
		return strings.ToUpper(f[0])
	}
	return "GET"
}

// Path 返回 route 的路径部分。
func (o OpenRoute) Path() string {
	f := strings.Fields(o.Route)
	return f[len(f)-1]
}

// KongPath 返回写进 Kong 路由 paths 的值。
// 不含通配符的路径原样返回（Kong 按前缀匹配）；含 `*` 段的路径转成带锚点的正则路径
// （Kong 3.x 以 `~` 开头表示正则），每个 `*` 只匹配一段：
//
//	/api/pay/v1/orders/*        → ~/api/pay/v1/orders/[^/]+$
//	/api/pay/v1/orders/*/close  → ~/api/pay/v1/orders/[^/]+/close$
//
// Kong 不认识 `*`：原样写进 paths 只会被当成字面前缀，永远匹配不到真实请求，
// 请求会落到 -protected 路由，scope 校验与按 app 限流都不生效。
// 结尾加 `$` 让同一前缀下的多条通配路由互不重叠（正则路由之间没有“最长匹配”）。
func (o OpenRoute) KongPath() string {
	p := o.Path()
	if !strings.Contains(p, "*") {
		return p
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if s == "*" {
			segs[i] = "[^/]+"
		} else {
			segs[i] = regexp.QuoteMeta(s)
		}
	}
	return "~" + strings.Join(segs, "/") + "$"
}

func (m Manifest) IsThirdParty() bool { return m.Trust == "third-party" }

// AdminURL 返回可嵌入后台的网关绝对路径（mount.path + admin_ui.path），无则空。
func (m Manifest) AdminURL() string {
	if m.AdminUI.Path == "" {
		return ""
	}
	return strings.TrimRight(m.Mount.Path, "/") + "/" + strings.TrimLeft(m.AdminUI.Path, "/")
}

// IsEnabled 以 .disabled 标记文件为准（pctl enable/disable 管理）。
func (m Manifest) IsEnabled() bool {
	_, err := os.Stat(filepath.Join(m.Dir, ".disabled"))
	return err != nil
}

func (m Manifest) NetworkName() string {
	if m.IsThirdParty() {
		return "net-plugin-" + strings.TrimPrefix(m.ID, "svc-plugin-")
	}
	return "core-net"
}

var schemaNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// SchemaName 返回服务在单库多 Schema 模式下的独立 PostgreSQL Schema 名称。
// 显式声明 data.schema 优先；否则若声明了 data.database，则由服务 ID 自动派生（如 svc-oauth → svc_oauth）。
func (m Manifest) SchemaName() string {
	if s := strings.TrimSpace(m.Data.Schema); s != "" {
		return s
	}
	if strings.TrimSpace(m.Data.Database) != "" && strings.TrimSpace(m.ID) != "" {
		return strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(strings.TrimSpace(m.ID)))
	}
	return ""
}

var reservedPrefixes = []string{"/auth", "/platform", "/internal", "/docs"}

// websiteBrowserPages 根站点可以接管浏览器展示的平台路径（mount.browser_pages）。
// 这些路径在 auth 上只有 JSON，浏览器直接打开是一段原始 JSON。
var websiteBrowserPages = []string{"/docs", "/platform/info"}

// servicesDirs 返回要扫描清单的目录列表。
// 镜像部署（compose.release.yml）的运行目录没有 services/，插件源码常放在别处（如 _src/services），
// 此时 sync 会扫不到任何清单，生成出只含 auth 的 kong.yml。
// 用 PF_SERVICES_DIR 指定实际位置（多个用 os.PathListSeparator 分隔），相对路径相对 root 解析。
func servicesDirs(root string) []string {
	raw := strings.TrimSpace(envFromRoot(root, "PF_SERVICES_DIR"))
	if raw == "" {
		return []string{filepath.Join(root, "services")}
	}
	var out []string
	for _, dir := range strings.Split(raw, string(os.PathListSeparator)) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		out = append(out, dir)
	}
	if len(out) == 0 {
		return []string{filepath.Join(root, "services")}
	}
	return out
}

func loadManifests(root string) ([]Manifest, error) {
	var files []string
	for _, dir := range servicesDirs(root) {
		for _, name := range []string{"service.yaml", "plugin.yaml"} {
			matched, err := filepath.Glob(filepath.Join(dir, "*", name))
			if err != nil {
				return nil, err
			}
			files = append(files, matched...)
		}
	}
	sort.Strings(files)
	manifests := make([]Manifest, 0, len(files))
	for _, f := range files {
		m, err := loadManifestFile(f)
		if err != nil {
			return nil, err
		}
		m.Root = root
		manifests = append(manifests, m)
	}
	return manifests, nil
}

func loadManifestFile(path string) (Manifest, error) {
	var m Manifest
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("parse %s: %w", path, err)
	}
	m.Dir = filepath.Dir(path)
	normalizeManifest(&m)
	return m, nil
}

func validateManifests(manifests []Manifest) error {
	var problems []string
	seenID := map[string]bool{}
	seenPath := map[string]string{}
	seenTool := map[string]string{}
	toolNameRE := regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{1,63}$`)
	websiteOwner := ""

	for _, m := range manifests {
		dirName := filepath.Base(m.Dir)
		switch {
		case m.ID == "":
			problems = append(problems, fmt.Sprintf("%s: id 缺失", m.Dir))
		case m.ID != dirName:
			problems = append(problems, fmt.Sprintf("%s: id(%q) 必须与目录名一致", m.Dir, m.ID))
		case seenID[m.ID]:
			problems = append(problems, fmt.Sprintf("%s: id %q 重复", m.Dir, m.ID))
		}
		seenID[m.ID] = true

		p := m.Mount.Path
		switch {
		case m.Mount.Website:
			// 根站点插件（企业官网）：独占 "/"，全站公开，网关不挂 JWT。
			if p != "/" {
				problems = append(problems, fmt.Sprintf("%s: mount.website=true 时 mount.path 必须为 \"/\"（当前 %q）", m.ID, p))
			}
			if websiteOwner != "" {
				problems = append(problems, fmt.Sprintf("%s: 根站点插件重复（%s 已占用 /）", m.ID, websiteOwner))
			}
			websiteOwner = m.ID
			if m.Auth.Required {
				problems = append(problems, fmt.Sprintf("%s: 根站点插件必须 auth.required=false（全站公开）", m.ID))
			}
			if m.IsThirdParty() {
				problems = append(problems, fmt.Sprintf("%s: 根站点插件必须为 first-party（占据根路由）", m.ID))
			}
			if len(m.Mount.PublicRoutes)+len(m.Mount.AdminRoutes)+len(m.OpenAPI) > 0 {
				problems = append(problems, fmt.Sprintf("%s: 根站点插件不支持 public_routes/admin_routes/open_api", m.ID))
			}
			seenPage := map[string]bool{}
			for _, page := range m.Mount.BrowserPages {
				switch {
				case !slices.Contains(websiteBrowserPages, page):
					problems = append(problems, fmt.Sprintf("%s: mount.browser_pages 不支持 %q（可选：%s）", m.ID, page, strings.Join(websiteBrowserPages, "、")))
				case seenPage[page]:
					problems = append(problems, fmt.Sprintf("%s: mount.browser_pages %q 重复", m.ID, page))
				}
				seenPage[page] = true
			}
		case !strings.HasPrefix(p, "/api/"):
			problems = append(problems, fmt.Sprintf("%s: mount.path %q 必须位于 /api/ 命名空间", m.ID, p))
		default:
			for _, r := range reservedPrefixes {
				if strings.HasPrefix(p, r) {
					problems = append(problems, fmt.Sprintf("%s: mount.path %q 占用保留段 %s", m.ID, p, r))
				}
			}
			for owner, existing := range seenPath {
				if strings.HasPrefix(p+"/", existing+"/") || strings.HasPrefix(existing+"/", p+"/") {
					problems = append(problems, fmt.Sprintf("%s: mount.path %q 与 %s 的 %q 冲突", m.ID, p, owner, existing))
				}
			}
			seenPath[m.ID] = p
		}

		if !m.Mount.Website && len(m.Mount.BrowserPages) > 0 {
			problems = append(problems, fmt.Sprintf("%s: mount.browser_pages 只能用于根站点插件（mount.website=true）", m.ID))
		}

		if m.Runtime.Port <= 0 {
			problems = append(problems, fmt.Sprintf("%s: runtime.port 缺失", m.ID))
		}
		if m.Data.Database != "" && !strings.HasPrefix(m.Data.Database, "pf_") {
			problems = append(problems, fmt.Sprintf("%s: data.database %q 必须以 pf_ 前缀命名", m.ID, m.Data.Database))
		}
		if s := strings.TrimSpace(m.Data.Schema); s != "" {
			if s == "public" || !schemaNameRE.MatchString(s) {
				problems = append(problems, fmt.Sprintf("%s: data.schema %q 非法（须小写字母开头 a-z0-9_，且不得占用 public）", m.ID, s))
			}
		}
		// specs/015：第一方声明自有存储（schema 或 database）⇒ 必须携带迁移文件（启动时自应用，append-only）
		if (m.Data.Database != "" || m.Data.Schema != "") && !m.IsThirdParty() {
			matched, _ := filepath.Glob(filepath.Join(m.Dir, "migrations", "*.sql"))
			if len(matched) == 0 {
				problems = append(problems, fmt.Sprintf("%s: 声明了 data.database 但缺少 migrations/*.sql（specs/015）", m.ID))
			}
		}
		if op := strings.TrimSpace(m.Runtime.OutboundProxy); op != "" && op != "optional" && op != "required" {
			problems = append(problems, fmt.Sprintf("%s: runtime.outbound_proxy %q 非法（仅支持 optional 或 required）", m.ID, op))
		}
		for _, tool := range m.MCPTools {
			tName := strings.TrimSpace(tool.Name)
			tPath := tool.NormalizedPath(m.Mount.Path)
			switch {
			case !toolNameRE.MatchString(tName):
				problems = append(problems, fmt.Sprintf("%s: mcp_tools.name %q 非法（须字母开头 2..64 位字母数字_.-）", m.ID, tName))
			case seenTool[tName] != "":
				problems = append(problems, fmt.Sprintf("%s: mcp_tools.name %q 与 %s 重复", m.ID, tName, seenTool[tName]))
			default:
				seenTool[tName] = m.ID
			}
			if tPath == "" || strings.Contains(tPath, "..") || (!m.Mount.Website && !strings.HasPrefix(tPath, m.Mount.Path)) {
				problems = append(problems, fmt.Sprintf("%s: mcp_tools[%s].route %q 路径必须位于 %s 下", m.ID, tName, tool.Route, m.Mount.Path))
			}
		}
		if m.IsThirdParty() {
			if m.Runtime.OutboundProxy != "" || len(m.Runtime.ExtraNetworks) > 0 {
				problems = append(problems, fmt.Sprintf("%s: trust=third-party 禁止声明 runtime.outbound_proxy / extra_networks（出网请用 permissions.egress）", m.ID))
			}
			if m.Source.Image == "" {
				problems = append(problems, fmt.Sprintf("%s: trust=third-party 必须提供 source.image", m.ID))
			}
			if m.Source.Digest == "" {
				fmt.Printf("⚠️  %s: 未提供 source.digest（生产环境必须按 digest 锁定）\n", m.ID)
			}
		}
	}
	problems = append(problems, validatePermissionDecls(manifests)...)
	if len(problems) > 0 {
		return errors.New("清单校验失败:\n  - " + strings.Join(problems, "\n  - "))
	}
	return nil
}

// EffectiveCalls 汇总本服务在当前已安装清单集合下实际生效的跨服务调用授权（calls + 已安装的 optional_calls + 动态 MCP 目录）。
func (m Manifest) EffectiveCalls(all []Manifest) []string {
	installed := map[string]bool{}
	for _, x := range all {
		if x.ID != "" {
			installed[x.ID] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(c string) {
		c = strings.TrimSpace(c)
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, c := range m.Permissions.Calls {
		add(c)
	}
	for _, c := range m.Permissions.OptionalCalls {
		target, _, ok := strings.Cut(strings.TrimSpace(c), ":")
		if ok && installed[target] {
			add(c)
		}
	}
	if m.Permissions.CallsMCPCatalog {
		for _, e := range mcpCatalog(all) {
			if e.Scope != "" {
				add(e.Scope)
			}
		}
	}
	return out
}

// ConsumesMCPCatalog 判断服务是否消费全局 MCP 工具目录（声明了 calls_mcp_catalog 或环境变量 PF_MCP_CATALOG / PF_MCP_CATALOG_FILE）。
func (m Manifest) ConsumesMCPCatalog() bool {
	if m.Permissions.CallsMCPCatalog {
		return true
	}
	for _, v := range m.Runtime.Env {
		if v == "PF_MCP_CATALOG" || v == "PF_MCP_CATALOG_FILE" {
			return true
		}
	}
	return false
}

// boundaryKongPath 生成严格按路径段边界匹配的 Kong 3.x 正则路径（`~/api/foo/bar(/.*)?$`），
// 防止 `/account` 前缀误命中 `/account_admin`。
// Kong 3.x 要求正则路径以 `~/` 开头（`~^/` 会被 schema 拒绝、网关无法启动），且会自动锚定开头。
func boundaryKongPath(mountPath, rel string) string {
	base := strings.TrimRight(strings.TrimSpace(mountPath), "/")
	p := strings.TrimSpace(rel)
	if base != "" && (p == base || strings.HasPrefix(p, base+"/")) {
		p = strings.TrimPrefix(p, base)
	}
	p = strings.TrimSuffix(p, "/*")
	p = strings.TrimSuffix(p, "/")
	full := base
	if p != "" {
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		full = base + p
	}
	if full == "" {
		full = "/"
	}
	segs := strings.Split(full, "/")
	for i, s := range segs {
		if s == "*" {
			segs[i] = "[^/]+"
		} else {
			segs[i] = regexp.QuoteMeta(s)
		}
	}
	return "~" + strings.Join(segs, "/") + "(/.*)?$"
}

func expandRouteMethods(raw string) []string {
	raw = strings.TrimSpace(strings.ToUpper(raw))
	if raw == "" || raw == "*" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "*" {
			return nil
		}
		add(part)
		if part == "GET" {
			add("HEAD")
		}
	}
	return out
}

type publicRouteSpec struct {
	KongPath string
	Methods  []string // nil = 允许全部 HTTP 方法
}

func publicRouteSpecs(m Manifest) []publicRouteSpec {
	idxByPath := map[string]int{}
	var out []publicRouteSpec
	for _, r := range m.Mount.PublicRoutes {
		fields := strings.Fields(r)
		if len(fields) == 0 {
			continue
		}
		var methods []string
		rel := fields[len(fields)-1]
		if len(fields) >= 2 {
			methods = expandRouteMethods(fields[0])
		}
		kp := boundaryKongPath(m.Mount.Path, rel)
		if idx, exists := idxByPath[kp]; exists {
			if out[idx].Methods == nil || methods == nil {
				out[idx].Methods = nil
			} else {
				for _, mth := range methods {
					if !slices.Contains(out[idx].Methods, mth) {
						out[idx].Methods = append(out[idx].Methods, mth)
					}
				}
			}
			continue
		}
		idxByPath[kp] = len(out)
		out = append(out, publicRouteSpec{KongPath: kp, Methods: methods})
	}
	return out
}

func publicPrefixes(m Manifest) []string {
	specs := publicRouteSpecs(m)
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.KongPath)
	}
	return out
}
