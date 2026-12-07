// backbone.go — 自营全球多云/跨境分布式节点高速内网骨干编译器（pctl backbone）。
//
// 面向自营云主机集群（如跨境电商：深圳/杭州节点 ↔ 香港/新加坡 CN2 中继跳板 ↔ 美西/法兰克福业务节点）：
//   1. 纯 Go 标准库生成标准 WireGuard Curve25519 (crypto/ecdh.X25519) 密钥对与对称预共享密钥（PSK 防量子增强）；
//   2. 支持「直连 Full-Mesh」与「跨境中继加速跳板（via: hk-relay）」混合拓扑，仅宣告骨干网 /32 精确路由（绝不劫持 0.0.0.0/0 公网默认出口）；
//   3. 自动调优跨境高带宽延迟积（BDP）参数：安全 MTU=1380（防跨云 VXLAN/封装分片黑洞）、BBR 拥塞控制与 UDP 保活；
//   4. 同时输出多协议抗 UDP QoS 传输配置（EasyTier QUIC/TCP/WSS 自动升降级片段）与 Kong *_UPSTREAMS 环境变量片段。
package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type BackboneTopology struct {
	NetworkName string         `yaml:"network_name" json:"network_name"`
	Subnet      string         `yaml:"subnet" json:"subnet"`               // e.g. "10.200.0.0/24"
	ListenPort  int            `yaml:"listen_port" json:"listen_port"`     // default 51820
	MTU         int            `yaml:"mtu" json:"mtu"`                     // default 1380 (cross-cloud safe)
	Transport   string         `yaml:"transport" json:"transport"`         // "wireguard" | "hybrid" (wireguard + easytier tcp/wss fallback)
	WSSRelayPort int           `yaml:"wss_relay_port,omitempty" json:"wss_relay_port,omitempty"` // default 11012 for hybrid tcp/wss relay
	Nodes       []BackboneNode `yaml:"nodes" json:"nodes"`
}

type BackboneNode struct {
	Name       string   `yaml:"name" json:"name"`                         // e.g. "cn-shenzhen", "hk-relay", "us-west"
	Region     string   `yaml:"region,omitempty" json:"region,omitempty"` // e.g. "cn-south", "hk-bgp", "us-west"
	VIP        string   `yaml:"vip" json:"vip"`                           // e.g. "10.200.0.1"
	Endpoint   string   `yaml:"endpoint,omitempty" json:"endpoint,omitempty"` // public IP:port or domain:port (optional for pure NAT spoke)
	Relay      bool     `yaml:"relay,omitempty" json:"relay,omitempty"`   // true = transit relay node (e.g. HK CN2 / SG BGP)
	Via        string   `yaml:"via,omitempty" json:"via,omitempty"`       // optional relay node name for cross-border transit
	Services   []string `yaml:"services,omitempty" json:"services,omitempty"` // hosted PlatFarm services e.g. ["svc-catalog", "svc-pay"]
	ListenPort int      `yaml:"listen_port,omitempty" json:"listen_port,omitempty"`
}

type backboneKeyStore struct {
	SharedSecret string                     `json:"shared_secret"`
	Nodes        map[string]backboneKeyPair `json:"nodes"`
}

type backboneKeyPair struct {
	PrivateKey string `json:"private_key"` // base64 32-byte X25519 private key (WireGuard native format)
	PublicKey  string `json:"public_key"`  // base64 32-byte X25519 public key
}

func runBackbone(root string, args []string) error {
	sub := "render"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "init":
		return runBackboneInit(root)
	case "render":
		topoPath := filepath.Join(root, "deploy", "backbone", "topology.yaml")
		outDir := filepath.Join(root, "deploy", "backbone", "out")
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--config", "-f":
				if i+1 < len(args) {
					topoPath = args[i+1]
					i++
				}
			case "--out", "-o":
				if i+1 < len(args) {
					outDir = args[i+1]
					i++
				}
			}
		}
		return runBackboneRender(root, topoPath, outDir)
	default:
		return fmt.Errorf("用法: pctl backbone <init | render [--config path] [--out dir]>")
	}
}

func runBackboneInit(root string) error {
	bbDir := filepath.Join(root, "deploy", "backbone")
	if err := os.MkdirAll(bbDir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(bbDir, "topology.yaml")
	if _, err := os.Stat(dst); err == nil {
		fmt.Printf("已存在 %s（跳过覆盖，可直接编辑后运行 pctl backbone render）\n", dst)
		return nil
	}
	examplePath := filepath.Join(bbDir, "topology.example.yaml")
	if raw, err := os.ReadFile(examplePath); err == nil {
		if err := os.WriteFile(dst, raw, 0o600); err != nil {
			return err
		}
	} else {
		if err := os.WriteFile(dst, []byte(defaultBackboneTopologyYAML()), 0o600); err != nil {
			return err
		}
	}
	fmt.Printf("已初始化自营全球骨干拓扑配置：%s\n下一步：修改节点公网 IP 后执行 `pctl backbone render`\n", dst)
	return nil
}

func defaultBackboneTopologyYAML() string {
	return `# PlatFarm 自营全球多云 / 跨境高速内网骨干拓扑 (pctl backbone)
network_name: pf-global-backbone
subnet: 10.200.0.0/24
listen_port: 51820
mtu: 1380
transport: hybrid # wireguard (纯内核线速 UDP) | hybrid (内核 WireGuard + EasyTier QUIC/TCP/WSS 抗跨境 UDP 限速自动回退)
wss_relay_port: 11012

nodes:
  - name: cn-shenzhen
    region: cn-south
    vip: 10.200.0.1
    endpoint: 203.0.113.10:51820
    via: hk-relay
    services: [auth, svc-catalog, svc-io]

  - name: hk-relay
    region: hk-cn2-bgp
    vip: 10.200.0.2
    endpoint: 198.51.100.20:51820
    relay: true
    services: [gateway]

  - name: us-west
    region: us-west
    vip: 10.200.0.3
    endpoint: 192.0.2.30:51820
    via: hk-relay
    services: [svc-pay, svc-ai, svc-dex]
`
}

func generateWGKeyPair() (backboneKeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return backboneKeyPair{}, err
	}
	return backboneKeyPair{
		PrivateKey: base64.StdEncoding.EncodeToString(priv.Bytes()),
		PublicKey:  base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()),
	}, nil
}

func generateRandomB64Key32() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func validateBackboneTopology(t *BackboneTopology) (netip.Prefix, map[string]BackboneNode, error) {
	if strings.TrimSpace(t.NetworkName) == "" {
		t.NetworkName = "pf-global-backbone"
	}
	if t.ListenPort <= 0 || t.ListenPort > 65535 {
		t.ListenPort = 51820
	}
	if t.MTU < 1280 || t.MTU > 1500 {
		t.MTU = 1380
	}
	if t.Transport == "" {
		t.Transport = "hybrid"
	}
	if t.Transport != "wireguard" && t.Transport != "hybrid" {
		return netip.Prefix{}, nil, fmt.Errorf("transport 仅支持 wireguard 或 hybrid，当前为 %q", t.Transport)
	}
	if t.WSSRelayPort <= 0 || t.WSSRelayPort > 65535 {
		t.WSSRelayPort = 11012
	}
	pfx, err := netip.ParsePrefix(strings.TrimSpace(t.Subnet))
	if err != nil || !pfx.Addr().Is4() {
		return netip.Prefix{}, nil, fmt.Errorf("非法骨干子网 CIDR %q（示例: 10.200.0.0/24）", t.Subnet)
	}
	if len(t.Nodes) < 2 {
		return netip.Prefix{}, nil, fmt.Errorf("至少需要声明 2 个骨干节点")
	}

	byName := make(map[string]BackboneNode, len(t.Nodes))
	seenVIP := make(map[netip.Addr]string, len(t.Nodes))
	for i := range t.Nodes {
		n := &t.Nodes[i]
		n.Name = strings.TrimSpace(n.Name)
		if !declNameRE.MatchString(n.Name) {
			return netip.Prefix{}, nil, fmt.Errorf("非法节点名 %q（仅允许小写字母、数字与连字符）", n.Name)
		}
		if _, dup := byName[n.Name]; dup {
			return netip.Prefix{}, nil, fmt.Errorf("重复节点名 %q", n.Name)
		}
		ip, ierr := netip.ParseAddr(strings.TrimSpace(n.VIP))
		if ierr != nil || !pfx.Contains(ip) {
			return netip.Prefix{}, nil, fmt.Errorf("节点 %s 的 VIP %q 不在子网 %s 内", n.Name, n.VIP, pfx.String())
		}
		if prev, dup := seenVIP[ip]; dup {
			return netip.Prefix{}, nil, fmt.Errorf("节点 %s 与 %s 的 VIP %s 冲突", n.Name, prev, ip.String())
		}
		seenVIP[ip] = n.Name
		if n.ListenPort <= 0 {
			n.ListenPort = t.ListenPort
		}
		byName[n.Name] = *n
	}

	for _, n := range t.Nodes {
		if n.Via == "" {
			continue
		}
		if n.Via == n.Name {
			return netip.Prefix{}, nil, fmt.Errorf("节点 %s 的 via 不能指向自身", n.Name)
		}
		relayNode, ok := byName[n.Via]
		if !ok {
			return netip.Prefix{}, nil, fmt.Errorf("节点 %s 引用了不存在的中继节点 via=%q", n.Name, n.Via)
		}
		if !relayNode.Relay {
			return netip.Prefix{}, nil, fmt.Errorf("节点 %s 的 via=%q 未标记 relay: true", n.Name, n.Via)
		}
		if strings.TrimSpace(relayNode.Endpoint) == "" {
			return netip.Prefix{}, nil, fmt.Errorf("中继节点 %s 必须配置可达公网 endpoint", relayNode.Name)
		}
	}
	return pfx, byName, nil
}

func loadOrCreateBackboneKeys(keyFile string, nodes []BackboneNode) (*backboneKeyStore, error) {
	ks := &backboneKeyStore{Nodes: map[string]backboneKeyPair{}}
	if raw, err := os.ReadFile(keyFile); err == nil {
		_ = json.Unmarshal(raw, ks)
		if ks.Nodes == nil {
			ks.Nodes = map[string]backboneKeyPair{}
		}
	}
	changed := false
	if ks.SharedSecret == "" {
		sec, err := generateRandomB64Key32()
		if err != nil {
			return nil, err
		}
		ks.SharedSecret = sec
		changed = true
	}
	for _, n := range nodes {
		if existing, ok := ks.Nodes[n.Name]; ok && existing.PrivateKey != "" && existing.PublicKey != "" {
			continue
		}
		kp, err := generateWGKeyPair()
		if err != nil {
			return nil, err
		}
		ks.Nodes[n.Name] = kp
		changed = true
	}
	if changed {
		if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
			return nil, err
		}
		encoded, err := json.MarshalIndent(ks, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(keyFile, encoded, 0o600); err != nil {
			return nil, err
		}
	}
	return ks, nil
}

func runBackboneRender(root, topoPath, outDir string) error {
	raw, err := os.ReadFile(topoPath)
	if err != nil {
		return fmt.Errorf("读取拓扑配置失败 (%s): %w（可先执行 pctl backbone init）", topoPath, err)
	}
	var topo BackboneTopology
	if err := yaml.Unmarshal(raw, &topo); err != nil {
		return fmt.Errorf("解析拓扑 YAML 失败: %w", err)
	}
	pfx, byName, err := validateBackboneTopology(&topo)
	if err != nil {
		return err
	}

	keyPath := filepath.Join(root, ".keys", "backbone", topo.NetworkName+".keys.json")
	ks, err := loadOrCreateBackboneKeys(keyPath, topo.Nodes)
	if err != nil {
		return fmt.Errorf("生成骨干密钥失败: %w", err)
	}

	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}

	// Render per-node WireGuard wg0.conf + optional hybrid EasyTier env
	for _, self := range topo.Nodes {
		nodeDir := filepath.Join(outDir, self.Name)
		if err := os.MkdirAll(nodeDir, 0o700); err != nil {
			return err
		}
		wgConf := renderNodeWireGuardConf(&topo, pfx, self, byName, ks)
		if err := os.WriteFile(filepath.Join(nodeDir, "wg0.conf"), []byte(wgConf), 0o600); err != nil {
			return err
		}
		nodeEnv := renderNodeBackboneEnv(&topo, pfx, self, ks)
		if err := os.WriteFile(filepath.Join(nodeDir, "backbone.env"), []byte(nodeEnv), 0o600); err != nil {
			return err
		}
	}

	upstreamsEnv := renderKongUpstreamsEnv(&topo)
	if err := os.WriteFile(filepath.Join(outDir, "upstreams.env"), []byte(upstreamsEnv), 0o600); err != nil {
		return err
	}

	fmt.Printf("骨干网渲染完成：%d 个节点（子网 %s，MTU %d，模式 %s）→ %s\n",
		len(topo.Nodes), pfx.String(), topo.MTU, topo.Transport, outDir)
	return nil
}

func renderNodeWireGuardConf(topo *BackboneTopology, pfx netip.Prefix, self BackboneNode, byName map[string]BackboneNode, ks *backboneKeyStore) string {
	var b strings.Builder
	selfKP := ks.Nodes[self.Name]
	bits := pfx.Bits()

	fmt.Fprintf(&b, "# Auto-generated by `pctl backbone render` for node: %s (%s)\n", self.Name, self.Region)
	fmt.Fprintf(&b, "# Security invariant: ONLY routes %s internal VIPs — NEVER hijacks 0.0.0.0/0 default route.\n", pfx.String())
	b.WriteString("[Interface]\n")
	fmt.Fprintf(&b, "Address = %s/%d\n", self.VIP, bits)
	fmt.Fprintf(&b, "ListenPort = %d\n", self.ListenPort)
	fmt.Fprintf(&b, "PrivateKey = %s\n", selfKP.PrivateKey)
	fmt.Fprintf(&b, "MTU = %d\n", topo.MTU)

	if self.Relay {
		// Transit relay node (e.g. HK CN2 / SG BGP): forward packets strictly inside the backbone CIDR!
		cidr := pfx.Masked().String()
		fmt.Fprintf(&b, "PostUp = sysctl -w net.ipv4.ip_forward=1; iptables -A FORWARD -i %%i -o %%i -s %s -d %s -j ACCEPT\n", cidr, cidr)
		fmt.Fprintf(&b, "PostDown = iptables -D FORWARD -i %%i -o %%i -s %s -d %s -j ACCEPT || true\n", cidr, cidr)
	}

	// Determine which peers connect directly vs via a transit relay
	routedViaRelay := map[string][]string{} // relayName -> []destVIP/32
	for _, peer := range topo.Nodes {
		if peer.Name == self.Name {
			continue
		}
		if !self.Relay && self.Via != "" && peer.Name != self.Via {
			// Self routes non-relay peers through self.Via!
			routedViaRelay[self.Via] = append(routedViaRelay[self.Via], peer.VIP+"/32")
			continue
		}
		if !self.Relay && self.Via == "" && peer.Via != "" && peer.Via != self.Name && strings.TrimSpace(peer.Endpoint) == "" {
			routedViaRelay[peer.Via] = append(routedViaRelay[peer.Via], peer.VIP+"/32")
			continue
		}
	}

	for _, peer := range topo.Nodes {
		if peer.Name == self.Name {
			continue
		}
		// Skip direct peer block if routed via transit relay
		if !self.Relay && self.Via != "" && peer.Name != self.Via {
			continue
		}

		allowed := []string{peer.VIP + "/32"}
		if extra := routedViaRelay[peer.Name]; len(extra) > 0 {
			sort.Strings(extra)
			allowed = append(allowed, extra...)
		}

		peerKP := ks.Nodes[peer.Name]
		b.WriteString("\n")
		fmt.Fprintf(&b, "# Peer: %s (%s)\n", peer.Name, peer.Region)
		b.WriteString("[Peer]\n")
		fmt.Fprintf(&b, "PublicKey = %s\n", peerKP.PublicKey)
		fmt.Fprintf(&b, "PresharedKey = %s\n", ks.SharedSecret)
		fmt.Fprintf(&b, "AllowedIPs = %s\n", strings.Join(allowed, ", "))
		if ep := strings.TrimSpace(peer.Endpoint); ep != "" {
			fmt.Fprintf(&b, "Endpoint = %s\n", ep)
		}
		b.WriteString("PersistentKeepalive = 25\n")
	}
	return b.String()
}

func renderNodeBackboneEnv(topo *BackboneTopology, pfx netip.Prefix, self BackboneNode, ks *backboneKeyStore) string {
	var peers []string
	for _, p := range topo.Nodes {
		if p.Name == self.Name || strings.TrimSpace(p.Endpoint) == "" {
			continue
		}
		if !self.Relay && self.Via != "" && p.Name != self.Via {
			continue
		}
		host := strings.Split(p.Endpoint, ":")[0]
		// Hybrid fallback: provide both TCP and WS relay URIs over WSSRelayPort when UDP is throttled by cross-border carrier QoS
		peers = append(peers, fmt.Sprintf("tcp://%s:%d", host, topo.WSSRelayPort))
		peers = append(peers, fmt.Sprintf("ws://%s:%d", host, topo.WSSRelayPort+1))
	}
	return fmt.Sprintf(`# Node: %s (%s) — copy to deploy/backbone/.env on this server
PF_BACKBONE_NODE=%s
PF_BACKBONE_NETWORK=%s
PF_BACKBONE_SECRET=%s
PF_BACKBONE_VIP=%s/%d
PF_BACKBONE_MTU=%d
PF_BACKBONE_WG_PORT=%d
PF_BACKBONE_RELAY_PORT=%d
PF_BACKBONE_PEERS=%s
`,
		self.Name, self.Region,
		self.Name,
		topo.NetworkName,
		ks.SharedSecret,
		self.VIP, pfx.Bits(),
		topo.MTU,
		self.ListenPort,
		topo.WSSRelayPort,
		strings.Join(peers, ","),
	)
}

func renderKongUpstreamsEnv(topo *BackboneTopology) string {
	svcUpstreams := map[string][]string{}
	for _, n := range topo.Nodes {
		for _, svc := range n.Services {
			svc = strings.TrimSpace(svc)
			if svc == "" || svc == "gateway" {
				continue
			}
			envKey := strings.ToUpper(strings.ReplaceAll(svc, "-", "_")) + "_UPSTREAMS"
			svcUpstreams[envKey] = append(svcUpstreams[envKey], n.VIP+":8080")
		}
	}
	keys := make([]string, 0, len(svcUpstreams))
	for k := range svcUpstreams {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString("# Paste into gateway root .env, then run: pctl sync && pctl reload\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, strings.Join(svcUpstreams[k], ","))
	}
	return b.String()
}
