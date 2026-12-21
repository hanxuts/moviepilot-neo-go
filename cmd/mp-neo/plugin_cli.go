package main

import (
	"io"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost/pluginctl"
)

// runPluginCLI 分发 `mp-neo plugin <validate|pack|dev|keygen|verify-key>` 开发者工具链子命令。
func runPluginCLI(args []string, stdout, stderr io.Writer) error {
	return pluginctl.Run(args, config.AppVersion, stdout, stderr)
}

func parsePackTargets(raw string) ([]pluginctl.PackTarget, error) {
	return pluginctl.ParsePackTargets(raw)
}
