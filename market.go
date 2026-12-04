package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// 插件市场 M1+M2（specs/008 + 多源联邦与权限评级）：
// 支持官方市场 + 企业私有市场多源聚合（PF_MARKET_REGISTRIES），强制 digest 锁定与权限分级展示。

const defaultMarketIndex = "https://raw.githubusercontent.com/platfarmai/market-index/main"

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
	ID       string          `yaml:"id" json:"id"`
	Title    string          `yaml:"title" json:"title"`
	Desc     string          `yaml:"desc" json:"desc"`
	Source   string          `yaml:"-" json:"source,omitempty"`
	Versions []marketVersion `yaml:"versions" json:"versions"`
}

type marketCatalogItem struct {
	ID             string `yaml:"id" json:"id"`
	Title          string `yaml:"title" json:"title"`
	Desc           string `yaml:"desc" json:"desc"`
	Source         string `yaml:"-" json:"source"`
	LatestVersion  string `yaml:"-" json:"latestVersion,omitempty"`
	PermissionTier string `yaml:"-" json:"permissionTier,omitempty"`
	Installed      bool   `yaml:"-" json:"installed"`
	Enabled        bool   `yaml:"-" json:"enabled"`
}

// marketIndexSources 返回按优先级排序的市场索引源列表：
// PF_MARKET_REGISTRIES（逗号分隔多源联邦） > PF_MARKET_INDEX > 官方默认源。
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
	return defaultMarketIndex
}

// permissionTier 计算插件权限风险等级（green=零特权 / yellow=仅需身份 / orange=跨服务调用或外网出站）。
func permissionTier(m Manifest) string {
	if len(m.Permissions.Calls) > 0 || len(m.Permissions.Egress) > 0 {
		return "orange"
	}
	if m.Permissions.NeedsIdentity {
		return "yellow"
	}
	return "green"
}

// fetchIndexFile 读取索引下的一个相对路径，支持 file:// 与 http(s)。
func fetchIndexFile(base, rel string) ([]byte, error) {
	if strings.HasPrefix(base, "file://") {
		p := strings.TrimPrefix(base, "file://")
		if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
		return os.ReadFile(filepath.Join(filepath.FromSlash(p), filepath.FromSlash(rel)))
	}
	url := base + "/" + rel
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("fetch %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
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
			Plugins []struct {
				ID    string `yaml:"id"`
				Title string `yaml:"title"`
				Desc  string `yaml:"desc"`
			} `yaml:"plugins"`
		}
		if err := yaml.Unmarshal(raw, &catalog); err != nil {
			errs = append(errs, fmt.Sprintf("parse %s/catalog.yaml: %v", src, err))
			continue
		}
		for _, p := range catalog.Plugins {
			if seen[p.ID] {
				continue
			}
			seen[p.ID] = true
			item := marketCatalogItem{
				ID:     p.ID,
				Title:  p.Title,
				Desc:   p.Desc,
				Source: src,
			}
			if entry, eerr := loadMarketEntry(src, p.ID); eerr == nil {
				if latest, verr := pickVersion(entry, ""); verr == nil {
					item.LatestVersion = latest.Version
					item.PermissionTier = permissionTier(latest.Manifest)
				}
			}
			items = append(items, item)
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
	fmt.Printf("%-24s %-12s %-10s %-20s %s\n", "ID", "LATEST", "PERM", "TITLE", "DESC")
	for _, p := range items {
		hay := strings.ToLower(p.ID + " " + p.Title + " " + p.Desc)
		if ql == "" || strings.Contains(hay, ql) {
			fmt.Printf("%-24s %-12s %-10s %-20s %s\n", p.ID, p.LatestVersion, p.PermissionTier, p.Title, p.Desc)
		}
	}
	return nil
}

func marketInfo(id, ver string) error {
	e, err := loadMarketEntryAnySource(id)
	if err != nil {
		return err
	}
	fmt.Printf("%s — %s (源: %s)\n%s\n\n", e.ID, e.Title, e.Source, e.Desc)
	for _, v := range e.Versions {
		if ver != "" && v.Version != ver {
			continue
		}
		fmt.Printf("版本 %s (%s) [权限评级: %s]\n  镜像: %s@%s\n",
			v.Version, v.Published, permissionTier(v.Manifest), v.Image, v.Digest)
		if len(v.Manifest.Permissions.Calls) > 0 {
			fmt.Printf("  权限-调用: %s\n", strings.Join(v.Manifest.Permissions.Calls, ", "))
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
	m.ID = id
	m.Trust = "third-party"
	m.Source.Type = "image"
	m.Source.Image = v.Image
	m.Source.Digest = v.Digest

	fmt.Printf("即将安装 %s@%s [权限评级: %s]\n  镜像: %s@%s\n",
		id, v.Version, permissionTier(m), v.Image, v.Digest)
	if len(m.Permissions.Calls) > 0 {
		fmt.Printf("  申请权限（calls）: %s\n", strings.Join(m.Permissions.Calls, ", "))
	}
	if len(m.Permissions.Egress) > 0 {
		fmt.Printf("  申请出网（egress）: %s\n", strings.Join(m.Permissions.Egress, ", "))
	}

	if !dryRun {
		if err := verifySignature(v.Image+"@"+v.Digest, v.Signature); err != nil {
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
