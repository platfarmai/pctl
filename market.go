package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// 插件市场 M1+M2（specs/008 + 多源联邦 + 静态商城门户双源容灾 + 权限评级）：
// 默认优先读取官方静态市场站 CDN（platfarmai.github.io/market-index，国内裸机可达），
// 异常时无缝回退至 GitHub Raw（raw.githubusercontent.com/platfarmai/market-index/main）。

const (
	defaultMarketCDN = "https://platfarmai.github.io/market-index"
	defaultMarketRaw = "https://raw.githubusercontent.com/platfarmai/market-index/main"
	defaultMarketWeb = "https://platfarmai.github.io/market-index/"
)

type marketVersion struct {
	Version   string   `yaml:"version" json:"version"`
	Image     string   `yaml:"image" json:"image"`
	Digest    string   `yaml:"digest" json:"digest"`
	Manifest  Manifest `yaml:"manifest" json:"manifest"`
	Published string   `yaml:"published" json:"published"`
	Signature *sigRef  `yaml:"signature" json:"signature,omitempty"` // cosign 验签引用（specs/012）
}

type sigRef struct {
	Mode      string `yaml:"mode" json:"mode"`
	Identity  string `yaml:"identity" json:"identity,omitempty"`
	Issuer    string `yaml:"issuer" json:"issuer,omitempty"`
	PublicKey string `yaml:"publicKey" json:"publicKey,omitempty"`
}

type marketEntry struct {
	ID         string          `yaml:"id" json:"id"`
	Title      string          `yaml:"title" json:"title"`
	Desc       string          `yaml:"desc" json:"desc"`
	Category   string          `yaml:"category" json:"category,omitempty"`
	Tags       []string        `yaml:"tags" json:"tags,omitempty"`
	Author     string          `yaml:"author" json:"author,omitempty"`
	License    string          `yaml:"license" json:"license,omitempty"`
	Repo       string          `yaml:"repo" json:"repo,omitempty"`
	GitInstall string          `yaml:"git_install" json:"gitInstall,omitempty"`
	Icon       string          `yaml:"icon" json:"icon,omitempty"`
	Highlights []string        `yaml:"highlights" json:"highlights,omitempty"`
	Source     string          `yaml:"-" json:"source,omitempty"`
	Versions   []marketVersion `yaml:"versions" json:"versions"`
}

type marketCatalogItem struct {
	ID             string   `yaml:"id" json:"id"`
	Title          string   `yaml:"title" json:"title"`
	Desc           string   `yaml:"desc" json:"desc"`
	Category       string   `yaml:"category" json:"category,omitempty"`
	Tags           []string `yaml:"tags" json:"tags,omitempty"`
	Icon           string   `yaml:"icon" json:"icon,omitempty"`
	Repo           string   `yaml:"repo" json:"repo,omitempty"`
	GitInstall     string   `yaml:"git_install" json:"gitInstall,omitempty"`
	Source         string   `yaml:"-" json:"source"`
	PortalURL      string   `yaml:"-" json:"portalUrl,omitempty"`
	LatestVersion  string   `yaml:"-" json:"latestVersion,omitempty"`
	MountPath      string   `yaml:"-" json:"mountPath,omitempty"`
	PermissionTier string   `yaml:"-" json:"permissionTier,omitempty"`
	Installed      bool     `yaml:"-" json:"installed"`
	Enabled        bool     `yaml:"-" json:"enabled"`
}

// marketIndexSources 返回按优先级排序的市场索引源列表：
// PF_MARKET_REGISTRIES（逗号分隔多源联邦） > PF_MARKET_INDEX > 官方默认源（CDN 主 + Raw 备）。
func marketIndexSources() []string {
	if raw := strings.TrimSpace(os.Getenv("PF_MARKET_REGISTRIES")); raw != "" {
		var out []string
		for _, part := range strings.Split(raw, ",") {
			if s := strings.TrimRight(strings.TrimSpace(part), "/"); s != "" {
				out = append(out, s)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{marketIndexBase()}
}

func marketIndexBase() string {
	if v := strings.TrimSpace(os.Getenv("PF_MARKET_INDEX")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return defaultMarketCDN
}

// permissionTier 计算插件权限风险等级（green=零特权 / yellow=仅需身份 / orange=跨服务调用或外网出站）。
func permissionTier(m Manifest) string {
	if len(m.Permissions.Calls) > 0 || len(m.Permissions.OptionalCalls) > 0 || m.Permissions.CallsMCPCatalog || len(m.Permissions.Egress) > 0 {
		return "orange"
	}
	if m.Permissions.NeedsIdentity {
		return "yellow"
	}
	return "green"
}

func marketHTTPClient() *http.Client {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if raw := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); raw != "" {
		if pu, err := url.Parse(raw); err == nil && pu.Hostname() != "" {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{Timeout: 6 * time.Second, Transport: tr}
}

func fetchHTTPOnce(client *http.Client, fullURL string) ([]byte, error) {
	resp, err := client.Get(fullURL)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", fullURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("fetch %s: HTTP %d", fullURL, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// fetchIndexFile 读取索引下的一个相对路径，支持 file:// 与 http(s)；
// 当使用官方默认 CDN 源失败时自动降级到 GitHub Raw 源。
func fetchIndexFile(base, rel string) ([]byte, error) {
	if strings.HasPrefix(base, "file://") {
		p := strings.TrimPrefix(base, "file://")
		if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		return os.ReadFile(filepath.Join(filepath.FromSlash(p), filepath.FromSlash(rel)))
	}
	client := marketHTTPClient()
	primary := strings.TrimRight(base, "/") + "/" + rel
	data, err := fetchHTTPOnce(client, primary)
	if err == nil {
		return data, nil
	}
	if strings.TrimRight(base, "/") == defaultMarketCDN {
		fallback := defaultMarketRaw + "/" + rel
		if fbData, fbErr := fetchHTTPOnce(client, fallback); fbErr == nil {
			return fbData, nil
		}
	}
	return nil, err
}

func loadMarketEntry(base, id string) (marketEntry, error) {
	var e marketEntry
	raw, err := fetchIndexFile(base, "plugins/"+id+"/index.yaml")
	if err != nil {
		return e, err
	}
	if err := yaml.Unmarshal(raw, &e); err != nil {
		return e, fmt.Errorf("parse index for %s: %w", id, err)
	}
	if e.ID == "" {
		e.ID = id
	}
	e.Source = base
	return e, nil
}

func loadMarketEntryAnySource(id string) (marketEntry, error) {
	var lastErr error
	for _, src := range marketIndexSources() {
		e, err := loadMarketEntry(src, id)
		if err == nil {
			return e, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no market registries configured")
	}
	return marketEntry{}, lastErr
}

// listAllMarketCatalog 聚合全部已配置市场源的 catalog.yaml，供 CLI 搜索与管理台商店 UI 展示。
func listAllMarketCatalog() ([]marketCatalogItem, []string) {
	sources := marketIndexSources()
	seen := map[string]bool{}
	var items []marketCatalogItem
	var errs []string
	for _, src := range sources {
		raw, err := fetchIndexFile(src, "catalog.yaml")
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		var catalog struct {
			Plugins []marketCatalogItem `yaml:"plugins"`
		}
		if err := yaml.Unmarshal(raw, &catalog); err != nil {
			errs = append(errs, fmt.Sprintf("parse %s/catalog.yaml: %v", src, err))
			continue
		}
		for _, p := range catalog.Plugins {
			if p.ID == "" || seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			p.Source = src
			if src == defaultMarketCDN || src == defaultMarketRaw {
				p.PortalURL = defaultMarketWeb + "#plugin=" + p.ID
			}
			if entry, eerr := loadMarketEntry(src, p.ID); eerr == nil {
				if p.Category == "" {
					p.Category = entry.Category
				}
				if len(p.Tags) == 0 {
					p.Tags = entry.Tags
				}
				if p.Repo == "" {
					p.Repo = entry.Repo
				}
				if p.GitInstall == "" {
					p.GitInstall = entry.GitInstall
				}
				if p.Icon == "" {
					p.Icon = entry.Icon
				}
				if latest, verr := pickVersion(entry, ""); verr == nil {
					p.LatestVersion = latest.Version
					p.MountPath = latest.Manifest.Mount.Path
					p.PermissionTier = permissionTier(latest.Manifest)
				}
			}
			items = append(items, p)
		}
	}
	return items, errs
}

// pickVersion 选指定版本；ver 为空取最新（按 published 倒序，退化为切片末尾）。
func pickVersion(e marketEntry, ver string) (marketVersion, error) {
	if len(e.Versions) == 0 {
		return marketVersion{}, fmt.Errorf("%s: 索引无任何版本", e.ID)
	}
	if ver != "" {
		for _, v := range e.Versions {
			if v.Version == ver {
				return v, nil
			}
		}
		return marketVersion{}, fmt.Errorf("%s 无版本 %s", e.ID, ver)
	}
	sorted := append([]marketVersion(nil), e.Versions...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Published > sorted[j].Published })
	return sorted[0], nil
}

func splitIDVer(arg string) (id, ver string) {
	if i := strings.LastIndex(arg, "@"); i > 0 {
		return arg[:i], arg[i+1:]
	}
	return arg, ""
}

// normalizeThirdPartyManifest 将任意插件清单归一化为沙箱隔离的 third-party 清单。
func normalizeThirdPartyManifest(m *Manifest, id string) {
	if id != "" {
		m.ID = id
	}
	m.Trust = "third-party"
	// third-party 插件出网统一经 permissions.egress -> Squid 隔离网关（自动级联 PF_OUTBOUND_PROXY），
	// 不允许挂载第一方内部直连代理网络或 extra_networks。
	m.Runtime.OutboundProxy = ""
	m.Runtime.ExtraNetworks = nil
}

// resolveTagDigest 拉取带 tag 的 OCI 镜像并提取真实 RepoDigests sha256。
func resolveTagDigest(imageWithTag string) (string, error) {
	cli := containerCLI()
	pullCmd := exec.Command(cli, "pull", imageWithTag)
	pullCmd.Stdout = os.Stdout
	pullCmd.Stderr = os.Stderr
	if err := pullCmd.Run(); err != nil {
		return "", fmt.Errorf("拉取镜像 %s 失败: %w", imageWithTag, err)
	}
	out, err := exec.Command(cli, "image", "inspect", imageWithTag).Output()
	if err != nil {
		return "", fmt.Errorf("读取镜像摘要失败: %w", err)
	}
	var inspected []struct {
		RepoDigests []string `json:"RepoDigests"`
	}
	if err := json.Unmarshal(out, &inspected); err != nil || len(inspected) == 0 {
		return "", fmt.Errorf("解析镜像摘要失败: %w", err)
	}
	for _, rd := range inspected[0].RepoDigests {
		if _, dig, ok := strings.Cut(rd, "@"); ok && strings.HasPrefix(dig, "sha256:") {
			return dig, nil
		}
	}
	return "", fmt.Errorf("镜像 %s 未包含可用 sha256 RepoDigest", imageWithTag)
}

func runMarket(root string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: pctl market <search|info|install> ...")
	}
	switch args[0] {
	case "search":
		q := ""
		if len(args) >= 2 {
			q = args[1]
		}
		return marketSearch(q)
	case "info":
		if len(args) < 2 {
			return fmt.Errorf("用法: pctl market info <id>[@版本]")
		}
		id, ver := splitIDVer(args[1])
		return marketInfo(id, ver)
	case "install":
		dryRun := false
		var target string
		for _, a := range args[1:] {
			if a == "--dry-run" {
				dryRun = true
				continue
			}
			target = a
		}
		if target == "" {
			return fmt.Errorf("用法: pctl market install <id>[@版本] [--dry-run]")
		}
		id, ver := splitIDVer(target)
		return marketInstall(root, id, ver, dryRun)
	default:
		return fmt.Errorf("未知子命令 %q（search|info|install）", args[0])
	}
}

func marketSearch(q string) error {
	items, errs := listAllMarketCatalog()
	if len(items) == 0 && len(errs) > 0 {
		return fmt.Errorf("读取市场目录失败: %s", strings.Join(errs, "; "))
	}
	ql := strings.ToLower(q)
	fmt.Printf("%-20s %-10s %-8s %-14s %-20s %s\n", "ID", "LATEST", "PERM", "CATEGORY", "TITLE", "DESC")
	for _, p := range items {
		hay := strings.ToLower(p.ID + " " + p.Title + " " + p.Desc + " " + p.Category + " " + strings.Join(p.Tags, " "))
		if ql == "" || strings.Contains(hay, ql) {
			cat := p.Category
			if cat == "" {
				cat = "-"
			}
			fmt.Printf("%-20s %-10s %-8s %-14s %-20s %s\n", p.ID, p.LatestVersion, p.PermissionTier, cat, p.Title, p.Desc)
		}
	}
	fmt.Printf("\n🌐 在线市场展厅: %s\n", defaultMarketWeb)
	return nil
}

func marketInfo(id, ver string) error {
	e, err := loadMarketEntryAnySource(id)
	if err != nil {
		return err
	}
	fmt.Printf("%s — %s (源: %s)\n%s\n", e.ID, e.Title, e.Source, e.Desc)
	if e.Category != "" || len(e.Tags) > 0 {
		fmt.Printf("分类: %s | 标签: %s\n", e.Category, strings.Join(e.Tags, ", "))
	}
	if e.Repo != "" {
		fmt.Printf("源码仓: %s\n", e.Repo)
	}
	if e.GitInstall != "" {
		fmt.Printf("源码构建安装: %s\n", e.GitInstall)
	}
	fmt.Println()
	for _, v := range e.Versions {
		if ver != "" && v.Version != ver {
			continue
		}
		ref := v.Image + "@" + v.Digest
		if v.Digest == "auto" {
			ref = v.Image + ":" + v.Version + " (安装时自动锁定 sha256)"
		}
		fmt.Printf("版本 %s (%s) [权限评级: %s]\n  镜像: %s\n  挂载: %s\n",
			v.Version, v.Published, permissionTier(v.Manifest), ref, v.Manifest.Mount.Path)
		if len(v.Manifest.Permissions.Calls) > 0 {
			fmt.Printf("  权限-调用: %s\n", strings.Join(v.Manifest.Permissions.Calls, ", "))
		}
		if len(v.Manifest.Permissions.OptionalCalls) > 0 {
			fmt.Printf("  权限-可选协同: %s\n", strings.Join(v.Manifest.Permissions.OptionalCalls, ", "))
		}
		if len(v.Manifest.Permissions.Egress) > 0 {
			fmt.Printf("  权限-出网: %s\n", strings.Join(v.Manifest.Permissions.Egress, ", "))
		}
		if v.Manifest.Permissions.NeedsIdentity {
			fmt.Printf("  权限-身份: 需要用户身份\n")
		}
	}
	return nil
}

func marketInstall(root, id, ver string, dryRun bool) error {
	e, err := loadMarketEntryAnySource(id)
	if err != nil {
		return err
	}
	v, err := pickVersion(e, ver)
	if err != nil {
		return err
	}
	if v.Digest == "" {
		return fmt.Errorf("%s@%s 索引缺 digest，拒绝安装（强制 digest 锁定）", id, v.Version)
	}

	m := v.Manifest
	normalizeThirdPartyManifest(&m, id)
	m.Source.Type = "image"

	imageBase := v.Image
	resolvedDigest := v.Digest
	if v.Digest == "auto" || strings.HasPrefix(v.Digest, "sha256:PLACEHOLDER") {
		taggedImg := imageBase
		if !strings.Contains(taggedImg, ":") {
			taggedImg = imageBase + ":" + v.Version
		}
		if dryRun {
			m.Source.Image = taggedImg
			m.Source.Digest = ""
		} else {
			fmt.Printf("正在从注册表拉取 %s 并锁定真实 sha256 摘要...\n", taggedImg)
			dig, rerr := resolveTagDigest(taggedImg)
			if rerr != nil {
				if e.GitInstall != "" {
					return fmt.Errorf("%w\n💡 提示：也可直接使用源码构建安装：%s", rerr, e.GitInstall)
				}
				return rerr
			}
			resolvedDigest = dig
			m.Source.Image = imageBase
			m.Source.Digest = resolvedDigest
		}
	} else {
		m.Source.Image = imageBase
		m.Source.Digest = resolvedDigest
	}

	displayRef := m.Source.Image
	if m.Source.Digest != "" {
		displayRef = m.Source.Image + "@" + m.Source.Digest
	}
	fmt.Printf("即将安装 %s@%s [权限评级: %s]\n  镜像: %s\n",
		id, v.Version, permissionTier(m), displayRef)
	if len(m.Permissions.Calls) > 0 {
		fmt.Printf("  申请权限（calls）: %s\n", strings.Join(m.Permissions.Calls, ", "))
	}
	if len(m.Permissions.OptionalCalls) > 0 {
		fmt.Printf("  可选协同（optional_calls）: %s\n", strings.Join(m.Permissions.OptionalCalls, ", "))
	}
	if len(m.Permissions.Egress) > 0 {
		fmt.Printf("  申请出网（egress）: %s\n", strings.Join(m.Permissions.Egress, ", "))
	}

	if !dryRun && m.Source.Digest != "" {
		if err := verifySignature(m.Source.Image+"@"+m.Source.Digest, v.Signature); err != nil {
			return err
		}
	}

	stage, err := os.MkdirTemp("", "pf-market-"+id+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	out, err := yaml.Marshal(&m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "plugin.yaml"), out, 0o644); err != nil {
		return err
	}
	if dryRun {
		fmt.Println("--- dry-run：生成的 plugin.yaml（不安装）---")
		fmt.Print(string(out))
		return nil
	}
	return runInstall(root, stage)
}
