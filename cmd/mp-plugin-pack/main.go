package main

import (
	"fmt"
	"os"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost/pluginctl"
)

// mp-plugin-pack 是面向独立插件仓与社区插件开发者的轻量独立打包/验收 CLI：
// 零前端 embed 依赖、零数据库驱动依赖，可直接 `go build ./cmd/mp-plugin-pack` 秒级编译。
func main() {
	if err := pluginctl.Run(os.Args[1:], config.AppVersion, os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}
