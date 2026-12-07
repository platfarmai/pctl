// pctl rotate-keys：RS256 签名密钥重叠轮换。
// 新密钥立即成为签发密钥；旧公钥保留在 JWKS（.keys/jwks-extra/）一个 access TTL，
// pctl sync / reload 会将现用公钥与 jwks-extra/*.pub 一并同步至 Kong jwt_secrets（按 kid 验签），确保在途 token 零中断。
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
)

// pubKeyID 与 auth 的 keyIDOf 同一算法：公钥模数 SHA-256 前 8 字节 hex。
func pubKeyID(pubPEM []byte) string {
	block, _ := pem.Decode(pubPEM)
	if block == nil {
		return "unknown"
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return "unknown"
	}
	pub, ok := key.(*rsa.PublicKey)
	if !ok {
		return "unknown"
	}
	sum := sha256.Sum256(pub.N.Bytes())
	return hex.EncodeToString(sum[:8])
}

func runRotateKeys(root string) error {
	keyDir := filepath.Join(root, ".keys")
	privPath := filepath.Join(keyDir, "pf-auth.pem")
	pubPath := privPath + ".pub"
	oldPriv, err := os.ReadFile(privPath)
	if err != nil {
		return fmt.Errorf("读取现用私钥失败（先 pctl sync 生成）: %w", err)
	}
	oldPub, err := os.ReadFile(pubPath)
	if err != nil {
		return fmt.Errorf("读取现用公钥失败: %w", err)
	}

	extra := filepath.Join(keyDir, "jwks-extra")
	if err := os.MkdirAll(extra, 0o700); err != nil {
		return err
	}
	// 文件名 = 旧公钥的 kid（与 auth 的 keyIDOf 同一算法），服务按 token kid 命中它。
	kid := pubKeyID(oldPub)
	if err := os.WriteFile(filepath.Join(extra, kid+".pub"), oldPub, 0o644); err != nil {
		return err
	}
	stamp := kid
	retired := filepath.Join(keyDir, "retired")
	_ = os.MkdirAll(retired, 0o700)
	if err := os.WriteFile(filepath.Join(retired, stamp+".pem"), oldPriv, 0o600); err != nil {
		return err
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return err
	}
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	if err := os.WriteFile(privPath, privPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(pubPath, pubPEM, 0o644); err != nil {
		return err
	}

	fmt.Printf("已轮换签名密钥。旧公钥保留至 .keys/jwks-extra/%s.pub（在途 token 仍可验）。\n", stamp)
	fmt.Println("下一步：pctl reload && docker compose up -d auth，然后按需滚动重启各服务加载新公钥。")
	fmt.Println("确认无在途旧 token 后删除 .keys/jwks-extra 与 .keys/retired。")
	return nil
}
