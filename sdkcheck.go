// SDK 完整性与漂移检查：核验 sdk/{go,py,php,rust} 权威验签实现存在、模板正确引用 pfauth，
// 并检测各服务已暂存的 <svc>/sdk/* 是否落后于最新平台 SDK。
package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type sdkSpec struct {
	canonRel    string
	tmplRel     string
	stagedRel   string
	tmplKeyword string
}

var sdkSpecs = map[string]sdkSpec{
	"go": {
		canonRel:    filepath.Join("sdk", "go", "pfauth", "pfauth.go"),
		tmplRel:     filepath.Join("templates", "go-service", "main.go"),
		stagedRel:   filepath.Join("sdk", "pfauth", "pfauth.go"),
		tmplKeyword: "pfauth",
	},
	"py": {
		canonRel:    filepath.Join("sdk", "py", "pfauth.py"),
		tmplRel:     filepath.Join("templates", "py-service", "main.py"),
		stagedRel:   filepath.Join("sdk", "pfauth.py"),
		tmplKeyword: "pfauth",
	},
	"php": {
		canonRel:    filepath.Join("sdk", "php", "pfauth.php"),
		tmplRel:     filepath.Join("templates", "php-service", "router.php"),
		stagedRel:   filepath.Join("sdk", "pfauth.php"),
		tmplKeyword: "pfauth.php",
	},
	"rust": {
		canonRel:    filepath.Join("sdk", "rust", "src", "lib.rs"),
		tmplRel:     filepath.Join("templates", "rust-service", "src", "main.rs"),
		stagedRel:   filepath.Join("sdk", "rust", "src", "lib.rs"),
		tmplKeyword: "pfauth",
	},
}

func reportSDKDrift(root string) {
	manifests, _ := loadManifests(root)
	for _, lang := range []string{"go", "py", "php", "rust"} {
		spec := sdkSpecs[lang]
		canonPath := filepath.Join(root, spec.canonRel)
		cb, errC := os.ReadFile(canonPath)
		if errC != nil {
			continue // 镜像部署工作区无 sdk/ 源码目录时静默跳过
		}
		tmplPath := filepath.Join(root, spec.tmplRel)
		if tb, errT := os.ReadFile(tmplPath); errT != nil {
			fmt.Printf("⚠️  %s 存在但模板缺失 %s\n", spec.canonRel, spec.tmplRel)
		} else if !strings.Contains(string(tb), spec.tmplKeyword) {
			fmt.Printf("⚠️  %s 未接入 %s（%s）\n", spec.tmplRel, spec.tmplKeyword, spec.canonRel)
		}

		canonSum := sha256.Sum256(cb)
		for _, m := range manifests {
			if m.IsThirdParty() || m.Dir == "" || strings.ToLower(strings.TrimSpace(m.Lang)) != lang {
				continue
			}
			if lang == "go" {
				reportGoSDKSubpkgDrift(root, m)
				continue
			}
			stagedPath := filepath.Join(m.Dir, spec.stagedRel)
			sb, errS := os.ReadFile(stagedPath)
			if errS != nil {
				continue
			}
			if sha256.Sum256(sb) != canonSum {
				fmt.Printf("⚠️  %s 的暂存 SDK (%s) 与 %s 漂移（可执行 pctl sdk sync 同步）\n",
					m.ID, spec.stagedRel, spec.canonRel)
			}
		}
	}
}

// reportGoSDKSubpkgDrift 遍历 sdk/go/* 全部子包（pfauth、pform、pfinertia、pfclient、pfnet、pfcrypto、metrics、otelx），
// 比对所有非测试源码与 go.mod 的 SHA-256，防止仅校验 pfauth.go 而漏掉其它 Go SDK 子包漂移。
func reportGoSDKSubpkgDrift(root string, m Manifest) {
	goSDKRoot := filepath.Join(root, "sdk", "go")
	pkgs, err := os.ReadDir(goSDKRoot)
	if err != nil {
		return
	}
	for _, pkg := range pkgs {
		if !pkg.IsDir() || strings.HasPrefix(pkg.Name(), ".") {
			continue
		}
		pkgSrc := filepath.Join(goSDKRoot, pkg.Name())
		pkgDst := filepath.Join(m.Dir, "sdk", pkg.Name())
		if _, err := os.Stat(pkgDst); err != nil {
			continue
		}
		_ = filepath.WalkDir(pkgSrc, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			isModFile := name == "go.mod"
			isGoSource := strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
			if !isModFile && !isGoSource {
				return nil
			}
			rel, err := filepath.Rel(pkgSrc, path)
			if err != nil {
				return nil
			}
			cb, errC := os.ReadFile(path)
			if errC != nil {
				return nil
			}
			stagedRel := filepath.Join("sdk", pkg.Name(), rel)
			sb, errS := os.ReadFile(filepath.Join(m.Dir, stagedRel))
			if errS != nil || sha256.Sum256(sb) != sha256.Sum256(cb) {
				canonRel := filepath.Join("sdk", "go", pkg.Name(), rel)
				fmt.Printf("⚠️  %s 的暂存 SDK (%s) 与 %s 漂移（可执行 pctl sdk sync 同步）\n",
					m.ID, stagedRel, canonRel)
			}
			return nil
		})
	}
}
