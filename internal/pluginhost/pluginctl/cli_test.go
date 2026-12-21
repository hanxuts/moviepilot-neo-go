package pluginctl

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestVerifyOfficialSigningKeyRejectsUntrustedAndAcceptsTrusted(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(pub)
	privHex := hex.EncodeToString(priv)

	keyFile := filepath.Join(t.TempDir(), "test.key")
	if err := os.WriteFile(keyFile, []byte(privHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 随机生成的非官方私钥必须被 verify-key 拒绝
	var out, errBuf bytes.Buffer
	if err := Run([]string{"verify-key", "--sign-key", keyFile}, "v1.0.9", &out, &errBuf); err == nil {
		t.Fatalf("expected untrusted key to be rejected, stdout=%s", out.String())
	}

	// 2. 临时加入信任公钥集合后，verify-key 应通过
	origKeys := append([]string(nil), pluginhost.OfficialRegistryTrustedPublicKeys...)
	t.Cleanup(func() {
		pluginhost.OfficialRegistryTrustedPublicKeys = origKeys
	})
	pluginhost.OfficialRegistryTrustedPublicKeys = append(pluginhost.OfficialRegistryTrustedPublicKeys, pubHex)

	out.Reset()
	errBuf.Reset()
	if err := Run([]string{"verify-key", "--sign-key", keyFile}, "v1.0.9", &out, &errBuf); err != nil {
		t.Fatalf("expected trusted key to pass verify-key, got err=%v", err)
	}
	if !strings.Contains(out.String(), pubHex[:16]) {
		t.Fatalf("expected output to contain pub prefix %s, got %q", pubHex[:16], out.String())
	}

	// 3. 32 字节 seed 与损坏/过短私钥安全边界
	if _, err := VerifyOfficialSigningKey(nil); err == nil {
		t.Fatal("expected nil private key to return error instead of panicking")
	}
	if _, err := VerifyOfficialSigningKey(ed25519.PrivateKey([]byte("short"))); err == nil {
		t.Fatal("expected short private key to return error instead of panicking")
	}
	if gotPub, err := VerifyOfficialSigningKey(ed25519.PrivateKey(priv.Seed())); err != nil || gotPub != pubHex {
		t.Fatalf("expected 32-byte seed to derive matching pubkey, got pub=%q err=%v", gotPub, err)
	}
	corrupted := append([]byte(nil), priv...)
	corrupted[0] ^= 0xff // 篡改种子段使之与末尾公钥段不一致
	if _, err := VerifyOfficialSigningKey(ed25519.PrivateKey(corrupted)); err == nil {
		t.Fatal("expected corrupted 64-byte key with mismatched seed/pubkey to be rejected")
	}
}

func TestRunPluginPackFailsClosedOnCorruptedRegistryAndExtraArgs(t *testing.T) {
	tmpDir := t.TempDir()
	plugDir := filepath.Join(tmpDir, "plug")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `api_version: 1
runtime: binary
id: SamplePlug
name: Sample
version: 1.0.0
binary: sample
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	// 1. 多余位置参数应报错而不是静默忽略
	var out, errBuf bytes.Buffer
	if err := Run([]string{"pack", plugDir, "extra-arg"}, "v1.0.9", &out, &errBuf); err == nil {
		t.Fatal("expected extra positional argument to fail")
	}

	// 2. 既有损坏的 registry.json 不可被静默清空覆盖
	corruptedReg := filepath.Join(tmpDir, "registry.json")
	if err := os.WriteFile(corruptedReg, []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 写一个合法的本机架构假 ELF 或使用 --targets 绕不到这里之前就会在校验二进制前或后报错——
	// 这里给它编译一个最小 Go main 以完整走到 registry.json 解析分支
	if err := os.WriteFile(filepath.Join(plugDir, "go.mod"), []byte("module example.com/sample\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	err := Run([]string{"pack", "--out", filepath.Join(tmpDir, "dist"), "--targets", "linux/amd64", "--registry", corruptedReg, plugDir}, "v1.0.9", &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "registry.json") {
		t.Fatalf("expected fail-closed error on corrupted registry.json, got: %v", err)
	}
	after, _ := os.ReadFile(corruptedReg)
	if string(after) != "{not valid json" {
		t.Fatalf("corrupted registry.json must remain untouched on error, got %q", string(after))
	}
}
