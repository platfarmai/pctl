// pctl sdk sync [dir...]：将平台最新 SDK（sdk/go/* 不含 *_test.go，或 sdk/{py,php,rust}）
// 同步暂存至指定服务/独立插件目录的 <dir>/sdk/*（未传参时默认同步 PF_SERVICES_DIR 下全部已发现服务）。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func runSDK(root string, args []string) error {
	if len(args) == 0 || args[0] != "sync" {
		return fmt.Errorf("用法: pctl sdk sync [服务或插件目录...]")
	}
	return runSDKSync(root, args[1:])
}

func runSDKSync(root string, dirs []string) error {
	if len(dirs) == 0 {
		manifests, err := loadManifests(root)
		if err != nil {
			return err
		}
		var synced int
		for _, m := range manifests {
			if m.IsThirdParty() && m.Source.Type == "image" {
				continue
			}
			if m.Dir == "" {
				continue
			}
			lang := strings.ToLower(strings.TrimSpace(m.Lang))
			if lang == "" {
				lang = detectServiceLang(m.Dir)
			}
			if lang == "" {
				continue
			}
			if err := stageServiceSDK(root, lang, m.Dir); err != nil {
				return fmt.Errorf("sdk sync %s (%s): %w", m.ID, m.Dir, err)
			}
			synced++
		}
		fmt.Printf("sdk sync 完成：已同步 %d 个服务的 SDK\n", synced)
		return nil
	}

	var synced int
	for _, rawDir := range dirs {
		rawDir = strings.TrimSpace(rawDir)
		if rawDir == "" {
			continue
		}
		absDir, err := filepath.Abs(rawDir)
		if err != nil {
			return err
		}
		info, err := os.Stat(absDir)
		if err != nil {
			return fmt.Errorf("目录不存在 %s: %w", absDir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s 不是目录", absDir)
		}

		lang := detectManifestOrSourceLang(absDir)
		if lang != "" {
			if err := stageServiceSDK(root, lang, absDir); err != nil {
				return fmt.Errorf("sdk sync %s: %w", absDir, err)
			}
			fmt.Printf("  ✅ %s (%s) → sdk/\n", absDir, lang)
			synced++
			continue
		}

		// 支持直接传入包含多个子服务的父目录（如 E:\work\demos\incubating）
		children := discoverChildServiceDirs(absDir)
		if len(children) == 0 {
			return fmt.Errorf("%s 未检测到 service.yaml/plugin.yaml 或已知语言工程（go.mod/Cargo.toml/main.py/router.php）", absDir)
		}
		for _, child := range children {
			cLang := detectManifestOrSourceLang(child)
			if cLang == "" {
				continue
			}
			if err := stageServiceSDK(root, cLang, child); err != nil {
				return fmt.Errorf("sdk sync %s: %w", child, err)
			}
			fmt.Printf("  ✅ %s (%s) → sdk/\n", child, cLang)
			synced++
		}
	}
	fmt.Printf("sdk sync 完成：共更新 %d 个目录\n", synced)
	return nil
}

func detectManifestOrSourceLang(dir string) string {
	if m, err := loadPluginOrServiceManifest(dir); err == nil {
		if l := strings.ToLower(strings.TrimSpace(m.Lang)); l != "" {
			return l
		}
	}
	return detectServiceLang(dir)
}

func detectServiceLang(dir string) string {
	checks := []struct {
		file string
		lang string
	}{
		{"go.mod", "go"},
		{"Cargo.toml", "rust"},
		{"main.py", "py"},
		{"pyproject.toml", "py"},
		{"requirements.txt", "py"},
		{"router.php", "php"},
		{"composer.json", "php"},
	}
	for _, c := range checks {
		if _, err := os.Stat(filepath.Join(dir, c.file)); err == nil {
			return c.lang
		}
	}
	return ""
}

func discoverChildServiceDirs(parent string) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range []string{"service.yaml", "plugin.yaml"} {
		matches, _ := filepath.Glob(filepath.Join(parent, "*", name))
		for _, f := range matches {
			d := filepath.Dir(f)
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	sort.Strings(out)
	return out
}
