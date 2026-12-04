package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// runNew 保持向后兼容的最小签名。
func runNew(root, id, lang string) error {
	return runNewOpts(root, id, lang, false, "")
}

// runNewOpts 从 templates/<lang>-service（或 --full 时的 templates/go-fullstack + web-inertia-vue）
// 生成服务/插件骨架，支持通过 outDir 直接生成到外部独立项目目录。
func runNewOpts(root, id, lang string, full bool, outDir string) error {
	if !strings.HasPrefix(id, "svc-") {
		return fmt.Errorf("服务 id 必须以 svc- 开头，收到 %q", id)
	}
	if full && lang != "go" {
		return fmt.Errorf("--full（pform + pfinertia + Vue 3 全栈骨架）当前仅支持 --lang go")
	}

	tplName := lang + "-service"
	if full {
		tplName = "go-fullstack"
	}
	templateDir := filepath.Join(root, "templates", tplName)
	if _, err := os.Stat(templateDir); err != nil {
		return fmt.Errorf("模板 %s 不存在（当前支持: go/rust/py/php 及 go --full）: %w", templateDir, err)
	}

	destDir := filepath.Join(root, "services", id)
	if strings.TrimSpace(outDir) != "" {
		cleanOut := filepath.Clean(outDir)
		if filepath.Base(cleanOut) == id {
			destDir = cleanOut
		} else {
			destDir = filepath.Join(cleanOut, id)
		}
	}
	if _, err := os.Stat(destDir); err == nil {
		return fmt.Errorf("%s 已存在，拒绝覆盖", destDir)
	}

	short := strings.TrimPrefix(id, "svc-")
	mount := "/api/" + short
	dbSuffix := strings.ReplaceAll(short, "-", "_")
	dbName := "pf_svc_" + dbSuffix
	envPrefix := strings.ToUpper(dbSuffix)

	replacer := strings.NewReplacer(
		"__SVC_ID__", id,
		"__MOUNT__", mount,
		"__DB_NAME__", dbName,
		"__ENV_PREFIX__", envPrefix,
		"/api/hello", mount,
		"svc-hello", id,
	)

	copyRendered := func(srcRoot, dstRoot string, skipReadme bool) error {
		return filepath.WalkDir(srcRoot, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(srcRoot, path)
			if err != nil {
				return err
			}
			if skipReadme && strings.EqualFold(rel, "README.md") {
				return nil
			}
			dest := filepath.Join(dstRoot, rel)
			if d.IsDir() {
				return os.MkdirAll(dest, 0o755)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(dest, []byte(replacer.Replace(string(raw))), 0o644)
		})
	}

	if err := copyRendered(templateDir, destDir, false); err != nil {
		return fmt.Errorf("生成骨架失败: %w", err)
	}

	if full {
		webTpl := filepath.Join(root, "templates", "web-inertia-vue")
		if err := copyRendered(webTpl, filepath.Join(destDir, "web"), true); err != nil {
			return fmt.Errorf("生成 Vue 控制台骨架失败: %w", err)
		}
		if sumBytes, rerr := os.ReadFile(filepath.Join(root, "services", "svc-config", "go.sum")); rerr == nil {
			_ = os.WriteFile(filepath.Join(destDir, "go.sum"), sumBytes, 0o644)
		}
	}

	// 立刻把平台 SDK（pfauth / pform / pfinertia / metrics / otelx）同步进构建上下文，支持独立仓脱离底座直接编译测试。
	if err := stageSDK(root, []Manifest{{Lang: lang, Dir: destDir}}); err != nil {
		return fmt.Errorf("写入 SDK 失败: %w", err)
	}

	fmt.Printf("已生成 %s（挂载点 %s）\n", destDir, mount)
	if full {
		fmt.Printf("  内置全栈组件：pform (库 %s) + migrations/001_init.sql + pfinertia + Vue 3 (%s/console)\n", dbName, mount)
		fmt.Println("  前端构建：cd web && npm install && npm run build")
	}
	if strings.TrimSpace(outDir) != "" {
		fmt.Printf("  外部插件热挂载：pctl install %s\n", destDir)
	} else {
		fmt.Println("  下一步：实现业务 → pctl sync → docker compose up -d --build → pctl reload → pctl check --e2e")
	}
	return nil
}
