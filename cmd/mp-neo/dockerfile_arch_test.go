package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDockerfileTargetArchAndELFGuards 静态守护仓库 Dockerfile 多架构构建契约：
// 1. ARG TARGETOS / TARGETARCH / TARGETVARIANT 严禁携带 "=" 默认值（防 BuildKit 注入被遮蔽导致 arm64 误编为 amd64）；
// 2. Stage 2 构建期必须包含 ELF magic (7f454c46) 与各架构 e_machine (3e00/b700/2800) 硬断言；
// 3. Stage 3 最终镜像层必须校验 /app/mp-neo 与 /sbin/su-exec 的 ELF 架构一致。
func TestDockerfileTargetArchAndELFGuards(t *testing.T) {
	dockerfilePath := filepath.Join("..", "..", "Dockerfile")
	raw, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("读取 Dockerfile 失败: %v", err)
	}
	content := string(raw)

	requiredBareArgs := map[string]bool{
		"TARGETOS":      false,
		"TARGETARCH":    false,
		"TARGETVARIANT": false,
	}

	for lineNo, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "ARG") {
			continue
		}
		argExpr := fields[1]
		for name := range requiredBareArgs {
			if argExpr == name {
				requiredBareArgs[name] = true
			} else if strings.HasPrefix(argExpr, name+"=") {
				t.Fatalf("Dockerfile 第 %d 行 %q 严禁给 BuildKit 预定义平台变量赋默认值，否则多架构构建可能误编为默认架构", lineNo+1, line)
			}
		}
	}

	for name, found := range requiredBareArgs {
		if !found {
			t.Fatalf("Dockerfile 缺少无默认值的平台变量声明: ARG %s", name)
		}
	}

	// Stage 2 构建期 ELF 魔数与多架构 e_machine 校验片段
	stage2Checks := []string{
		`GO_OS="${TARGETOS:-linux}"`,
		`GO_ARCH="${TARGETARCH:-amd64}"`,
		`GOARM="${GO_ARM}"`,
		`7f454c46`,
		`3e00`,
		`b700`,
		`2800`,
	}
	for _, needle := range stage2Checks {
		if !strings.Contains(content, needle) {
			t.Fatalf("Dockerfile 缺少 Stage 2 构建期多架构/ELF 硬断言关键片段: %q", needle)
		}
	}

	// Stage 3 最终运行层 /app/mp-neo 与 /sbin/su-exec 跨层同构校验
	stage3Checks := []string{
		`/app/mp-neo`,
		`/sbin/su-exec`,
		`SYS_MACH`,
		`BIN_MACH`,
	}
	for _, needle := range stage3Checks {
		if !strings.Contains(content, needle) {
			t.Fatalf("Dockerfile 缺少 Stage 3 跨层 ELF 架构一致断言关键片段: %q", needle)
		}
	}
}
