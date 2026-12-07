package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// preflightPlugin 安装前静态预检：镜像须带 tag 或 digest，内存限制须可解析。
func preflightPlugin(m Manifest) error {
	if m.Source.Image == "" {
		return fmt.Errorf("%s: 缺少 source.image", m.ID)
	}
	if m.Source.Digest == "" && !strings.Contains(m.Source.Image, ":") {
		return fmt.Errorf("%s: source.image 既无 tag 也无 digest，无法锁定版本", m.ID)
	}
	if m.Resources.Memory != "" && !validMemory(m.Resources.Memory) {
		return fmt.Errorf("%s: resources.memory %q 无法解析（示例 128m / 1g）", m.ID, m.Resources.Memory)
	}
	return nil
}

func validMemory(v string) bool {
	v = strings.TrimSpace(strings.ToLower(v))
	for _, suf := range []string{"k", "m", "g"} {
		if strings.HasSuffix(v, suf) && len(v) > 1 {
			return true
		}
	}
	return false
}

// isOCIImageRef 判断 install 参数是否为 OCI 镜像引用（而非本地目录）。
func isOCIImageRef(target string) bool {
	if _, err := os.Stat(target); err == nil {
		return false
	}
	return strings.Contains(target, ":") || strings.Contains(target, "@sha256:") || strings.Count(target, "/") >= 1
}

// stageFromOCIImage 从自包含 OCI 插件镜像（Label io.platfarm.manifest 或镜像内 /.platfarm/plugin.yaml）
// 提取清单并自动锁定 sha256 digest，实现脱离索引仓也能单镜像自由流通直装。
func stageFromOCIImage(imageRef string) (string, func(), error) {
	cli := containerCLI()
	// 若本地尚未加载该镜像（如离线 docker load 场景已存在），尝试拉取
	if inspectErr := exec.Command(cli, "image", "inspect", imageRef).Run(); inspectErr != nil {
		pullCmd := exec.Command(cli, "pull", imageRef)
		pullCmd.Stdout = os.Stdout
		pullCmd.Stderr = os.Stderr
		if err := pullCmd.Run(); err != nil {
			return "", nil, fmt.Errorf("拉取镜像 %s 失败: %w", imageRef, err)
		}
	}

	out, err := exec.Command(cli, "image", "inspect", imageRef).Output()
	if err != nil {
		return "", nil, fmt.Errorf("读取镜像元数据失败: %w", err)
	}
	var inspected []struct {
		RepoDigests []string `json:"RepoDigests"`
		Config      struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(out, &inspected); err != nil || len(inspected) == 0 {
		return "", nil, fmt.Errorf("解析镜像元数据失败: %w", err)
	}

	var rawManifest []byte
	if lbl := strings.TrimSpace(inspected[0].Config.Labels["io.platfarm.manifest"]); lbl != "" {
		if decoded, berr := base64.StdEncoding.DecodeString(lbl); berr == nil && strings.Contains(string(decoded), "mount:") {
			rawManifest = decoded
		} else {
			rawManifest = []byte(lbl)
		}
	}

	// 若未写 Label，尝试从镜像内固定路径 /.platfarm/plugin.yaml 或 /plugin.yaml 提取
	if len(rawManifest) == 0 {
		cidBytes, cerr := exec.Command(cli, "create", imageRef).Output()
		if cerr == nil {
			cid := strings.TrimSpace(string(cidBytes))
			defer func() { _ = exec.Command(cli, "rm", "-f", cid).Run() }()
			tmpExtract, terr := os.MkdirTemp("", "pf-oci-extract-")
			if terr == nil {
				defer os.RemoveAll(tmpExtract)
				dst := filepath.Join(tmpExtract, "plugin.yaml")
				for _, candidate := range []string{"/.platfarm/plugin.yaml", "/plugin.yaml", "/app/plugin.yaml"} {
					if exec.Command(cli, "cp", cid+":"+candidate, dst).Run() == nil {
						if b, rerr := os.ReadFile(dst); rerr == nil && len(b) > 0 {
							rawManifest = b
							break
						}
					}
				}
			}
		}
	}

	if len(rawManifest) == 0 {
		return "", nil, fmt.Errorf("镜像 %s 未内嵌插件清单（需包含 Label io.platfarm.manifest 或 /.platfarm/plugin.yaml）", imageRef)
	}

	var m Manifest
	if err := yaml.Unmarshal(rawManifest, &m); err != nil {
		return "", nil, fmt.Errorf("解析镜像内嵌 plugin.yaml 失败: %w", err)
	}
	if m.ID == "" {
		return "", nil, fmt.Errorf("镜像内嵌 plugin.yaml 缺少 id 字段")
	}
	if m.Trust == "" {
		m.Trust = "third-party"
	}
	if m.IsThirdParty() {
		normalizeThirdPartyManifest(&m, m.ID)
	}
	normalizeManifest(&m)
	m.Source.Type = "image"
	baseImg := imageRef
	if idx := strings.Index(imageRef, "@sha256:"); idx > 0 {
		baseImg = imageRef[:idx]
		m.Source.Digest = imageRef[idx+1:]
	} else if len(inspected[0].RepoDigests) > 0 {
		if _, dig, ok := strings.Cut(inspected[0].RepoDigests[0], "@"); ok && strings.HasPrefix(dig, "sha256:") {
			m.Source.Digest = dig
		}
	}
	m.Source.Image = baseImg

	stage, err := os.MkdirTemp("", "pf-oci-stage-"+m.ID+"-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(stage) }
	marshaled, err := yaml.Marshal(&m)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(stage, "plugin.yaml"), marshaled, 0o644); err != nil {
		cleanup()
		return "", nil, err
	}
	return stage, cleanup, nil
}

// 插件生命周期（零停机热插拔版）：
// install → 预检 → 落盘 → sync → 开库开号 → 发凭据 → 后台起容器（--no-recreate 不重建网关）
// → 动态热挂插件网络至 gateway/plugin-pg → 跑通契约测试 → Kong :8001/config 内存原子热切路由。
func runInstall(root, pluginTarget string) error {
	pluginDir := pluginTarget
	if isOCIImageRef(pluginTarget) {
		fmt.Printf("检测到 OCI 镜像引用 %s，正在提取自包含清单...\n", pluginTarget)
		staged, cleanup, err := stageFromOCIImage(pluginTarget)
		if err != nil {
			return err
		}
		defer cleanup()
		pluginDir = staged
	}

	m, err := loadPluginOrServiceManifest(pluginDir)
	if err != nil {
		return err
	}
	destDir := filepath.Join(root, "services", m.ID)
	if _, err := os.Stat(destDir); err == nil {
		return fmt.Errorf("%s 已存在（升级用 pctl upgrade）", destDir)
	}
	if m.IsThirdParty() {
		if err := preflightPlugin(m); err != nil {
			return fmt.Errorf("安装预检未通过: %w", err)
		}
	}
	if err := copyDir(pluginDir, destDir); err != nil {
		return err
	}
	if m.IsThirdParty() {
		if err := writePluginEnv(root, m.ID, nil); err != nil {
			return err
		}
	}
	if err := runSync(root); err != nil {
		_ = os.RemoveAll(destDir)
		return err
	}

	if m.IsThirdParty() {
		if m.Data.Database != "" || m.Data.Schema != "" {
			if err := provisionPluginDB(root, m); err != nil {
				return fmt.Errorf("插件库开号失败: %w", err)
			}
		}
	}
	if allManifests, lerr := loadManifests(root); lerr == nil {
		var enabled []Manifest
		for _, am := range allManifests {
			if am.IsEnabled() {
				enabled = append(enabled, am)
			}
		}
		if calls := m.EffectiveCalls(enabled); len(calls) > 0 {
			if err := registerPluginClient(root, m, calls); err != nil {
				return fmt.Errorf("插件凭据注册失败: %w", err)
			}
		}
	}

	// --no-recreate：只创建新增的插件容器/网络，不因 gateway networks 变更而销毁重建运行中的网关！
	upArgs := []string{"--no-recreate"}
	if !m.IsThirdParty() {
		upArgs = append(upArgs, "--build")
	}
	if err := composeUp(root, upArgs...); err != nil {
		return err
	}
	if m.IsThirdParty() {
		hotAttachComposeNetwork(m.NetworkName(), "gateway")
		if (m.Data.Database != "" || m.Data.Schema != "") && !usesExternalPluginDB(root) {
			hotAttachComposeNetwork(m.NetworkName(), "plugin-pg")
		}
	}

	// 先在容器内跑通契约测试闸门，通过后再热切网关流量（蓝绿零污染）
	if m.Test.Command != "" {
		fmt.Printf("运行契约测试：%s ...\n", m.ID)
		cmdArgs := append([]string{m.ID}, strings.Fields(m.Test.Command)...)
		if err := composeExec(root, cmdArgs...); err != nil {
			fmt.Println("❌ 契约测试失败，自动 disable 回滚")
			_ = runToggle(root, m.ID, false)
			return fmt.Errorf("契约测试未通过，插件已置为 disabled")
		}
	}

	if err := reloadGateway(root); err != nil {
		return err
	}
	fmt.Printf("✅ 插件 %s 热挂载完成（网络 %s，网关零停机生效）\n", m.ID, m.NetworkName())
	return nil
}

// hotAttachComposeNetwork 将新创建的插件隔离网络动态挂载到运行中的 gateway / plugin-pg 容器，无需重启容器。
func hotAttachComposeNetwork(netShortName, service string) {
	containers, err := listProjectContainers()
	if err != nil {
		return
	}
	c, ok := containers[service]
	if !ok || c.ID == "" {
		return
	}
	fullNet := composeProject() + "_" + netShortName
	_ = exec.Command(containerCLI(), "network", "connect", fullNet, c.ID).Run()
}

func loadPluginOrServiceManifest(dir string) (Manifest, error) {
	pPath := filepath.Join(dir, "plugin.yaml")
	if _, err := os.Stat(pPath); err == nil {
		return loadManifestFile(pPath)
	}
	sPath := filepath.Join(dir, "service.yaml")
	if _, err := os.Stat(sPath); err == nil {
		return loadManifestFile(sPath)
	}
	return loadManifestFile(pPath)
}

func usesExternalPluginDB(root string) bool {
	if strings.TrimSpace(envFromRoot(root, "PLUGIN_DATABASE_URL")) != "" {
		return true
	}
	return composeServicesOnly(root) && strings.TrimSpace(envFromRoot(root, "DATABASE_URL")) != ""
}

func appendSearchPathParam(dsn, schema string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" || schema == "" {
		return dsn
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn
	}
	q := u.Query()
	if q.Get("search_path") == "" {
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// provisionPluginDB 在 plugin-pg 单库（或 Path B 外部 PLUGIN_DATABASE_URL / DATABASE_URL）内创建隔离 Schema。
func provisionPluginDB(root string, m Manifest) error {
	role := m.SchemaName()
	if role == "" {
		role = m.Data.Database
	}
	if usesExternalPluginDB(root) {
		extDSN := strings.TrimSpace(envFromRoot(root, "PLUGIN_DATABASE_URL"))
		if extDSN == "" {
			extDSN = strings.TrimSpace(envFromRoot(root, "DATABASE_URL"))
		}
		return writePluginEnv(root, m.ID, map[string]string{
			"DATABASE_URL": appendSearchPathParam(extDSN, role),
			"PF_DB_SCHEMA": role,
		})
	}
	if err := composeUp(root, "--no-recreate", "--wait", "plugin-pg"); err != nil {
		return err
	}
	pass := randomHex(16)
	stmts := []string{
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC`,
		fmt.Sprintf(`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOCREATEDB NOCREATEROLE; ELSE ALTER ROLE %s WITH LOGIN PASSWORD '%s'; END IF; END $$`, role, role, pass, role, pass),
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s AUTHORIZATION %s`, role, role),
		fmt.Sprintf(`REVOKE ALL ON SCHEMA %s FROM PUBLIC`, role),
		fmt.Sprintf(`GRANT ALL ON SCHEMA %s TO %s`, role, role),
	}
	for _, stmt := range stmts {
		if err := composeExec(root, "plugin-pg", "psql", "-U", "postgres", "-d", "postgres", "-c", stmt); err != nil {
			return fmt.Errorf("执行 %q: %w", stmt, err)
		}
	}
	url := fmt.Sprintf("postgres://%s:%s@plugin-pg:5432/postgres?search_path=%s", role, pass, role)
	return writePluginEnv(root, m.ID, map[string]string{"DATABASE_URL": url})
}

// registerPluginClient 经 auth 的 register-client CLI 开出 client_credentials，写入插件/服务凭据文件。
func registerPluginClient(root string, m Manifest, calls []string) error {
	if len(calls) == 0 {
		return nil
	}
	if err := composeUp(root, "--no-recreate", "--wait", "auth"); err != nil {
		return err
	}
	out, err := composeExecCapture(root, "auth", "/auth",
		"-register-client", m.ID, "-scopes", strings.Join(calls, ","))
	if err != nil {
		return err
	}
	vars := map[string]string{"PF_CLIENT_ID": m.ID}
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "CLIENT_SECRET="); ok {
			vars["PF_CLIENT_SECRET"] = v
		}
	}
	if vars["PF_CLIENT_SECRET"] == "" {
		return fmt.Errorf("未能从 register-client 输出解析 secret")
	}
	if err := writePluginEnv(root, m.ID, vars); err != nil {
		return err
	}
	if !m.IsThirdParty() {
		// 第一方插件/服务经 compose 变量插值注入专属凭据，同步 upsert 至根 .env
		_ = upsertEnvFile(filepath.Join(root, ".env"), 0o600, map[string]string{
			scopedEnvName(m.ID, "PF_CLIENT_ID"):     m.ID,
			scopedEnvName(m.ID, "PF_CLIENT_SECRET"): vars["PF_CLIENT_SECRET"],
		})
	}
	return nil
}

// writePluginEnv 创建或按 key-value 幂等更新 .env.plugins/<id>.env（gitignore，仅注入该插件容器）。
func writePluginEnv(root, id string, vars map[string]string) error {
	dir := filepath.Join(root, ".env.plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, id+".env")
	return upsertEnvFile(path, 0o600, vars)
}

// upsertEnvFile 解析已有 env 文件，保留注释与未知键，原位替换已存在键并追加新键（绝不产生重复键行）。
func upsertEnvFile(path string, perm os.FileMode, vars map[string]string) error {
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	emitted := map[string]bool{}
	var outLines []string

	if len(existing) > 0 {
		normalized := strings.ReplaceAll(string(existing), "\r\n", "\n")
		lines := strings.Split(strings.TrimRight(normalized, "\n"), "\n")
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				outLines = append(outLines, line)
				continue
			}
			k, _, ok := strings.Cut(line, "=")
			if !ok {
				outLines = append(outLines, line)
				continue
			}
			key := strings.TrimSpace(k)
			if key == "" {
				outLines = append(outLines, line)
				continue
			}
			if emitted[key] {
				continue
			}
			emitted[key] = true
			if newVal, updating := vars[key]; updating {
				outLines = append(outLines, key+"="+newVal)
			} else {
				outLines = append(outLines, line)
			}
		}
	}

	if len(vars) > 0 {
		var remaining []string
		for k := range vars {
			if k != "" && !emitted[k] {
				remaining = append(remaining, k)
			}
		}
		sort.Strings(remaining)
		for _, k := range remaining {
			outLines = append(outLines, k+"="+vars[k])
		}
	}

	if len(outLines) == 0 {
		return os.WriteFile(path, nil, perm)
	}
	return os.WriteFile(path, []byte(strings.Join(outLines, "\n")+"\n"), perm)
}

func runToggle(root, id string, enable bool) error {
	marker := filepath.Join(root, "services", id, ".disabled")
	if enable {
		_ = os.Remove(marker)
	} else if err := os.WriteFile(marker, []byte("disabled by pctl\n"), 0o644); err != nil {
		return err
	}
	if err := runSync(root); err != nil {
		return err
	}
	// 先热切网关路由（停用时先摘流量再停容器，实现零 502 优雅下线）
	if !enable {
		_ = reloadGateway(root)
		_ = dockerRun(root, "compose", "stop", id)
	} else {
		if err := composeUp(root, "--no-recreate", id); err != nil {
			return err
		}
		if err := reloadGateway(root); err != nil {
			return err
		}
	}
	fmt.Printf("%s → enabled=%v（零停机热生效）\n", id, enable)
	return nil
}

func runUninstall(root, id string, purge bool) error {
	dir := filepath.Join(root, "services", id)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("服务 %s 不存在", id)
	}
	m, merr := loadPluginOrServiceManifest(dir)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := runSync(root); err != nil {
		return err
	}
	// 先从网关内存摘除路由，再停止移除插件容器
	_ = reloadGateway(root)
	_ = dockerRun(root, "compose", "rm", "-f", "-s", id)

	if purge && merr == nil && (m.Data.Database != "" || m.Data.Schema != "") && !usesExternalPluginDB(root) {
		schema := m.SchemaName()
		if schema != "" {
			if dump, derr := composeExecCapture(root, "plugin-pg", "pg_dump", "-U", "postgres", "-d", "postgres", "-n", schema); derr == nil {
				snapDir := filepath.Join(root, "backups")
				_ = os.MkdirAll(snapDir, 0o700)
				snap := filepath.Join(snapDir, fmt.Sprintf("%s-purge-%s.sql", id, time.Now().Format("20060102-150405")))
				if os.WriteFile(snap, []byte(dump), 0o600) == nil {
					fmt.Printf("已快照插件 Schema → %s\n", snap)
				}
			}
			for _, stmt := range []string{
				fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema),
				fmt.Sprintf(`DROP ROLE IF EXISTS %s`, schema),
			} {
				_ = composeExec(root, "plugin-pg", "psql", "-U", "postgres", "-d", "postgres", "-c", stmt)
			}
		}
		if m.Data.Database != "" {
			_ = composeExec(root, "plugin-pg", "psql", "-U", "postgres", "-c", fmt.Sprintf(`DROP DATABASE IF EXISTS %s`, m.Data.Database))
			_ = composeExec(root, "plugin-pg", "psql", "-U", "postgres", "-c", fmt.Sprintf(`DROP ROLE IF EXISTS %s`, m.Data.Database))
		}
		_ = os.Remove(filepath.Join(root, ".env.plugins", id+".env"))
	}
	fmt.Printf("已热卸载 %s（purge=%v）\n", id, purge)
	return nil
}

// ── 工具函数 ──────────────────────────────────────────────────

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
}

func composeUp(root string, extra ...string) error {
	args := append([]string{"compose", "up", "-d"}, extra...)
	return dockerRun(root, args...)
}

// reloadGateway 优先通过 Kong DB-less Admin API (:8001/config) 内存热更新路由（<50ms 零断连），
// 失败时退回 kong reload，最后降级为 compose restart gateway。
func reloadGateway(root string) error {
	if err := reloadGatewayViaEngine(); err == nil {
		return nil
	}
	if err := composeExec(root, "gateway", "sh", "-c",
		"curl -fsS -X POST http://127.0.0.1:8001/config -F config=@/kong/kong.yml >/dev/null 2>&1 || kong reload"); err == nil {
		return nil
	}
	return restartGateway(root)
}

func restartGateway(root string) error {
	return dockerRun(root, "compose", "restart", "gateway")
}

func dockerRun(root string, args ...string) error {
	cmd := exec.Command(containerCLI(), args...)
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func composeExecCapture(root string, cmdArgs ...string) (string, error) {
	args := append([]string{"compose", "exec", "-T"}, cmdArgs...)
	cmd := exec.Command(containerCLI(), args...)
	cmd.Dir = root
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return out.String(), err
}
