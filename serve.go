package main

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

//go:embed console.html
var consoleHTML []byte

// runServe：svc-console —— pctl 的 Web 外壳（附录 H.6 + 零停机热重载与可视化插件商店）。
// 真相源始终为清单文件；启停/网关重载通过 Docker Engine Socket 原子执行。
func runServe(root string) error {
	pub, err := loadPublicKey()
	if err != nil {
		return err
	}
	s := &console{root: root, pub: pub, authURL: envOr("AUTH_URL", "http://auth:8080")}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(consoleHTML)
	})
	mux.HandleFunc("POST /login", s.handleLogin)
	// specs/028：pf-ui 组件库静态分发（公开资产无鉴权）
	uiDir := filepath.Join(root, "platform", "ui")
	uiFS := http.StripPrefix("/platform/ui/", http.FileServer(http.Dir(uiDir)))
	mux.HandleFunc("GET /platform/ui/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		uiFS.ServeHTTP(w, r)
	})
	sdkJS := http.StripPrefix("/platform/ui/v1/", http.FileServer(http.Dir(filepath.Join(root, "sdk", "js"))))
	mux.HandleFunc("GET /platform/ui/v1/pf-crypto.js", sdkJS.ServeHTTP)
	mux.HandleFunc("GET /platform/ui/v1/pf-crypto-core.js", sdkJS.ServeHTTP)

	mux.HandleFunc("GET /api/services", s.admin(s.handleServices))
	mux.HandleFunc("GET /api/apps", s.admin(s.handleApps))
	mux.HandleFunc("POST /api/services/{id}/toggle", s.admin(s.handleToggle))
	mux.HandleFunc("POST /api/gateway/reload", s.admin(s.handleGatewayReload))
	mux.HandleFunc("GET /api/services/{id}/logs", s.admin(s.handleLogs))
	mux.HandleFunc("GET /api/audit", s.admin(s.handleAudit))
	mux.HandleFunc("GET /api/market", s.admin(s.handleMarketCatalog))
	mux.HandleFunc("GET /api/market/info", s.admin(s.handleMarketInfo))

	fmt.Println("pctl console listening on :8080")
	return http.ListenAndServe(":8080", mux)
}

type console struct {
	root    string
	pub     *rsa.PublicKey
	authURL string
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func loadPublicKey() (*rsa.PublicKey, error) {
	path := envOr("JWT_PUBLIC_KEY_FILE", "/pf/jwt.pub")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read public key %s: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("invalid public key PEM")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pk, ok := key.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("public key is not RSA")
	}
	return pk, nil
}

type consoleClaims struct {
	TokenType string `json:"tokenType"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	jwt.RegisteredClaims
}

// admin 中间件：RS256 验签 + access + role=admin（附录 H.6：console 全路由 admin-only）。
func (s *console) admin(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			jsonErr(w, 401, "missing bearer token")
			return
		}
		claims := &consoleClaims{}
		tok, err := jwt.ParseWithClaims(strings.TrimPrefix(h, "Bearer "), claims,
			func(t *jwt.Token) (any, error) {
				if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok {
					return nil, errors.New("unexpected signing method")
				}
				return s.pub, nil
			}, jwt.WithIssuer("pf-auth"))
		if err != nil || !tok.Valid || claims.TokenType != "access" {
			jsonErr(w, 401, "invalid token")
			return
		}
		if claims.Role != "admin" {
			jsonErr(w, 403, "admin role required")
			return
		}
		next(w, r, claims.Username)
	}
}

func (s *console) handleLogin(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	var m map[string]any
	if json.Unmarshal(body, &m) == nil && m != nil {
		if tc, ok := m["totpCode"].(string); ok && tc != "" {
			if _, hasTotp := m["totp"]; !hasTotp {
				if _, hasUpper := m["Totp"]; !hasUpper {
					m["totp"] = tc
					if patched, err := json.Marshal(m); err == nil {
						body = patched
					}
				}
			}
		}
	}
	resp, err := http.Post(s.authURL+"/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		jsonErr(w, 502, "auth unreachable")
		return
	}
	defer resp.Body.Close()
	for _, c := range resp.Header["Set-Cookie"] {
		w.Header().Add("Set-Cookie", c)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *console) handleServices(w http.ResponseWriter, _ *http.Request, _ string) {
	manifests, err := loadManifests(s.root)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	containers, cerr := listProjectContainers()
	type row struct {
		ID, Mount, Trust, Lang, State, Status string
		Enabled                               bool
		Rate                                  int
	}
	var out []row
	for _, m := range manifests {
		trust := m.Trust
		if trust == "" {
			trust = "first-party"
		}
		state, status := "unknown", "docker api unavailable"
		if cerr == nil {
			if c, ok := containers[m.ID]; ok {
				state, status = c.State, c.Status
			} else {
				state, status = "absent", "容器未创建"
			}
		}
		out = append(out, row{m.ID, m.Mount.Path, trust, m.Lang, state, status,
			m.IsEnabled(), m.Limits.RatePerMinute})
	}
	writeJSONResp(w, out)
}

// handleApps 列出声明了可嵌入 admin_ui 的应用，供壳做 iframe 切换（specs/006）。
func (s *console) handleApps(w http.ResponseWriter, _ *http.Request, _ string) {
	manifests, err := loadManifests(s.root)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	type app struct {
		ID, Title, URL, Icon string
		Embed                bool
	}
	out := []app{}
	for _, m := range manifests {
		if !m.IsEnabled() || m.AdminUI.Path == "" {
			continue
		}
		title := m.AdminUI.Title
		if title == "" {
			title = m.ID
		}
		out = append(out, app{m.ID, title, m.AdminURL(), m.AdminUI.Icon, m.AdminUI.Embed})
	}
	writeJSONResp(w, out)
}

func (s *console) handleToggle(w http.ResponseWriter, r *http.Request, user string) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !declNameRE.MatchString(id) {
		jsonErr(w, 400, "invalid plugin id")
		return
	}
	var in struct{ Enable bool }
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		jsonErr(w, 400, "body {enable: bool} required")
		return
	}
	marker := filepath.Join(s.root, "services", id, ".disabled")
	if _, err := os.Stat(filepath.Dir(marker)); err != nil {
		jsonErr(w, 404, "service not found")
		return
	}
	if in.Enable {
		_ = os.Remove(marker)
	} else if err := os.WriteFile(marker, []byte("disabled by console\n"), 0o644); err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	if err := runSync(s.root); err != nil {
		jsonErr(w, 500, "sync: "+err.Error())
		return
	}
	action := "stop"
	if in.Enable {
		action = "start"
		if err := containerAction(id, action); err != nil {
			jsonErr(w, 500, err.Error())
			return
		}
		if err := reloadGatewayViaEngine(); err != nil {
			jsonErr(w, 500, "gateway reload: "+err.Error())
			return
		}
	} else {
		// 停用时先从网关内存摘除路由，再停止容器，避免在途请求 502
		if err := reloadGatewayViaEngine(); err != nil {
			jsonErr(w, 500, "gateway reload: "+err.Error())
			return
		}
		if err := containerAction(id, action); err != nil {
			jsonErr(w, 500, err.Error())
			return
		}
	}
	s.audit(user, action, id)
	writeJSONResp(w, map[string]bool{"ok": true})
}

func (s *console) handleGatewayReload(w http.ResponseWriter, _ *http.Request, user string) {
	if err := runSync(s.root); err != nil {
		jsonErr(w, 500, "sync: "+err.Error())
		return
	}
	if err := reloadGatewayViaEngine(); err != nil {
		jsonErr(w, 500, "gateway reload: "+err.Error())
		return
	}
	s.audit(user, "reload-gateway", "gateway")
	writeJSONResp(w, map[string]bool{"ok": true})
}

func (s *console) handleMarketCatalog(w http.ResponseWriter, _ *http.Request, _ string) {
	manifests, _ := loadManifests(s.root)
	installedMap := map[string]Manifest{}
	for _, m := range manifests {
		installedMap[m.ID] = m
	}
	items, errs := listAllMarketCatalog()
	for i := range items {
		if local, ok := installedMap[items[i].ID]; ok {
			items[i].Installed = true
			items[i].Enabled = local.IsEnabled()
		}
	}
	writeJSONResp(w, map[string]any{
		"sources": marketIndexSources(),
		"items":   items,
		"warnings": errs,
	})
}

func (s *console) handleMarketInfo(w http.ResponseWriter, r *http.Request, _ string) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if !declNameRE.MatchString(id) {
		jsonErr(w, 400, "invalid plugin id")
		return
	}
	entry, err := loadMarketEntryAnySource(id)
	if err != nil {
		jsonErr(w, 404, err.Error())
		return
	}
	tier := "green"
	if latest, verr := pickVersion(entry, ""); verr == nil {
		tier = permissionTier(latest.Manifest)
	}
	writeJSONResp(w, map[string]any{
		"entry":          entry,
		"permissionTier": tier,
	})
}

func (s *console) handleLogs(w http.ResponseWriter, r *http.Request, _ string) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !declNameRE.MatchString(id) {
		jsonErr(w, 400, "invalid plugin id")
		return
	}
	logs, err := containerLogs(id, 100)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	writeJSONResp(w, map[string]string{"logs": logs})
}

func (s *console) handleAudit(w http.ResponseWriter, _ *http.Request, _ string) {
	raw, _ := os.ReadFile(filepath.Join(s.root, ".console-audit.jsonl"))
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > 100 {
		lines = lines[len(lines)-100:]
	}
	writeJSONResp(w, lines)
}

func (s *console) audit(user, action, target string) {
	entry, _ := json.Marshal(map[string]string{
		"ts": time.Now().Format(time.RFC3339), "user": user, "action": action, "target": target,
	})
	if f, err := os.OpenFile(filepath.Join(s.root, ".console-audit.jsonl"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.Write(append(entry, '\n'))
		_ = f.Close()
	}
	// 多机兼容：异步投递至统一合规审计底座 svc-audit（若已启用），不阻塞当前操作
	go func(actor, act, tgt string) {
		auditURL := envOr("AUDIT_INTERNAL_URL", "http://svc-audit:8080/internal/audit/events")
		payload, _ := json.Marshal(map[string]any{
			"service": "console",
			"actor":   actor,
			"action":  act,
			"target":  tgt,
		})
		client := &http.Client{Timeout: 1500 * time.Millisecond}
		resp, err := client.Post(auditURL, "application/json", bytes.NewReader(payload))
		if err == nil {
			resp.Body.Close()
		}
	}(user, action, target)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeJSONResp(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
