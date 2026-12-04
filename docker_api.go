package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// 极简 Docker Engine API 客户端（unix socket / Windows npipe 直连，避免容器内 compose CLI 的路径映射问题）。

var dockerHTTP = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			network, addr := engineSocket()
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	},
}

func composeProject() string {
	if v := os.Getenv("PF_COMPOSE_PROJECT"); v != "" {
		return v
	}
	return "platfarm"
}

type containerInfo struct {
	ID      string            `json:"Id"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Labels  map[string]string `json:"Labels"`
	Service string            `json:"-"`
}

// listProjectContainers 返回本 compose 项目全部容器，按 compose service 名索引。
func listProjectContainers() (map[string]containerInfo, error) {
	filters := fmt.Sprintf(`{"label":["com.docker.compose.project=%s"]}`, composeProject())
	resp, err := dockerHTTP.Get("http://docker/v1.43/containers/json?all=true&filters=" + url.QueryEscape(filters))
	if err != nil {
		return nil, fmt.Errorf("docker api: %w", err)
	}
	defer resp.Body.Close()
	var list []containerInfo
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}
	out := map[string]containerInfo{}
	for _, c := range list {
		c.Service = c.Labels["com.docker.compose.service"]
		out[c.Service] = c
	}
	return out, nil
}

func containerAction(service, action string) error {
	containers, err := listProjectContainers()
	if err != nil {
		return err
	}
	c, ok := containers[service]
	if !ok {
		return fmt.Errorf("容器不存在（宿主机执行 docker compose up -d 后重试）")
	}
	resp, err := dockerHTTP.Post(
		fmt.Sprintf("http://docker/v1.43/containers/%s/%s?t=5", c.ID, action), "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != 304 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("docker %s: %s", action, strings.TrimSpace(string(raw)))
	}
	return nil
}

// containerExecViaEngine 通过 Docker Engine API 在指定运行容器内执行命令并返回退出码与输出。
func containerExecViaEngine(service string, cmd []string) (int, string, error) {
	containers, err := listProjectContainers()
	if err != nil {
		return -1, "", err
	}
	c, ok := containers[service]
	if !ok || c.State != "running" {
		return -1, "", fmt.Errorf("容器 %s 未运行", service)
	}

	createBody, _ := json.Marshal(map[string]any{
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          cmd,
	})
	resp, err := dockerHTTP.Post(
		fmt.Sprintf("http://docker/v1.43/containers/%s/exec", c.ID),
		"application/json",
		bytes.NewReader(createBody),
	)
	if err != nil {
		return -1, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return -1, "", fmt.Errorf("exec create: %s", strings.TrimSpace(string(raw)))
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil || created.ID == "" {
		return -1, "", fmt.Errorf("exec create: invalid response")
	}

	startBody, _ := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	sresp, err := dockerHTTP.Post(
		fmt.Sprintf("http://docker/v1.43/exec/%s/start", created.ID),
		"application/json",
		bytes.NewReader(startBody),
	)
	if err != nil {
		return -1, "", err
	}
	rawOut, _ := io.ReadAll(sresp.Body)
	sresp.Body.Close()

	iresp, err := dockerHTTP.Get(fmt.Sprintf("http://docker/v1.43/exec/%s/json", created.ID))
	if err != nil {
		return -1, demuxDockerStream(rawOut), err
	}
	defer iresp.Body.Close()
	var inspected struct {
		ExitCode int `json:"ExitCode"`
	}
	_ = json.NewDecoder(iresp.Body).Decode(&inspected)
	return inspected.ExitCode, demuxDockerStream(rawOut), nil
}

// reloadGatewayViaEngine 优先通过 Kong DB-less Admin API (:8001/config) 内存原子热切换配置（<50ms 零断连），
// 次选 kong reload 平滑重载，最后才降级为容器 restart。
func reloadGatewayViaEngine() error {
	// 1. 内存级原子热推：挂载的 /kong/kong.yml 已随宿主机文件更新，直接 POST 给本机 Admin API
	code, _, err := containerExecViaEngine("gateway", []string{
		"sh", "-c",
		"curl -fsS -X POST http://127.0.0.1:8001/config -F config=@/kong/kong.yml >/dev/null 2>&1 || kong reload",
	})
	if err == nil && code == 0 {
		return nil
	}
	return containerAction("gateway", "restart")
}

// containerLogs 取容器日志并解多路复用帧（非 TTY 流带 8 字节头）。
func containerLogs(service string, tail int) (string, error) {
	containers, err := listProjectContainers()
	if err != nil {
		return "", err
	}
	c, ok := containers[service]
	if !ok {
		return "", fmt.Errorf("容器不存在")
	}
	resp, err := dockerHTTP.Get(fmt.Sprintf(
		"http://docker/v1.43/containers/%s/logs?stdout=1&stderr=1&tail=%d", c.ID, tail))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return demuxDockerStream(raw), nil
}

func demuxDockerStream(raw []byte) string {
	var b strings.Builder
	orig := raw
	for len(raw) >= 8 {
		size := int(binary.BigEndian.Uint32(raw[4:8]))
		if len(raw) < 8+size {
			break
		}
		b.Write(raw[8 : 8+size])
		raw = raw[8+size:]
	}
	if b.Len() == 0 { // TTY 容器无帧头
		return string(orig)
	}
	return b.String()
}
