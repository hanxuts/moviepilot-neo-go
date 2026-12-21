// Command mp-neo 是 MoviePilot-Neo-Go 的单静态二进制主入口，
// 负责引导配置收敛、数据库双池初始化与存量自动备份、NeoLog v2、全量 L1~L4 业务引擎总装配、
// 6 步确定性 SIGTERM 优雅停机与在线原地重启。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func main() {
	// 优先分发插件开发者 CLI 子命令（mp-neo plugin validate|pack|dev|keygen），零影响原有服务启动参数
	if len(os.Args) >= 2 && os.Args[1] == "plugin" {
		if err := runPluginCLI(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "[mp-neo plugin] 失败: %v\n", err)
			os.Exit(1)
		}
		return
	}

	var (
		configDir   = flag.String("config-dir", "", "配置与数据目录（覆盖 CONFIG_DIR 环境变量）")
		showVersion = flag.Bool("version", false, "打印版本信息后退出")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("moviepilot-neo-go %s (sha=%s channel=%s built=%s)\n",
			config.AppVersion, config.BuildSHA, config.BuildChannel, config.BuildTime)
		return
	}

	if err := run(*configDir); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[mp-neo] 启动失败: %v\n", err)
		os.Exit(1)
	}
}

func run(explicitConfigDir string) error {
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStartup()

	app, err := BuildApp(startupCtx, AppOptions{
		ConfigDir:  explicitConfigDir,
		EchoStderr: true,
	})
	if err != nil {
		return err
	}
	sysLog := app.Logs.Logger(domain.ScopeSystem)

	restartCh := make(chan struct{}, 1)
	app.APIServer.SetOnRestart(func() error {
		select {
		case restartCh <- struct{}{}:
		default:
		}
		return nil
	})

	addr := fmt.Sprintf("%s:%d", app.Bootstrap.Host, app.Bootstrap.Port)
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           app.APIServer.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		sysLog.Info("MoviePilot-Neo-Go 全量引擎服务已启动",
			"version", config.AppVersion,
			"addr", addr,
			"db_dialect", string(app.DB.Dialect),
			"config_dir", app.Bootstrap.ConfigDir,
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	shouldRestart := false
	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("HTTP 服务异常退出: %w", err)
		}
		return nil
	case sig := <-sigCh:
		sysLog.Info("收到系统退出信号，开始执行 6 步确定性优雅停机", "signal", sig.String())
	case <-restartCh:
		shouldRestart = true
		sysLog.Info("收到在线重启指令，开始执行 6 步确定性优雅停机并原地拉起新进程")
	}

	shutdownErrs := RunDeterministicShutdown(app.ShutdownStepsFor(httpServer))
	if shouldRestart {
		if len(shutdownErrs) > 0 {
			_, _ = fmt.Fprintf(os.Stderr, "[mp-neo] 在线重启前停机存在非致命告警: %v\n", errors.Join(shutdownErrs...))
		}
		signal.Stop(sigCh)
		exePath, execErr := resolveRestartExecutable(os.Executable, os.Args)
		if execErr != nil {
			return fmt.Errorf("在线重启解析可执行文件路径失败: %w", execErr)
		}
		// 通过 execve 原地替换进程映像，兼容 RestartPolicy=no 的 Docker/Unraid 容器与裸机部署。
		if err := syscall.Exec(exePath, os.Args, os.Environ()); err != nil {
			return fmt.Errorf("在线重启执行 exec(%s) 失败: %w", exePath, err)
		}
		return nil
	}
	if len(shutdownErrs) > 0 {
		return errors.Join(shutdownErrs...)
	}
	return nil
}

// resolveRestartExecutable 解析当前二进制的可执行绝对路径，兼容 Linux 热覆盖二进制后的 " (deleted)" 后缀。
func resolveRestartExecutable(osExecutable func() (string, error), args []string) (string, error) {
	var candidates []string
	if osExecutable != nil {
		if exe, err := osExecutable(); err == nil {
			exe = strings.TrimSpace(exe)
			if trimmed := strings.TrimSuffix(exe, " (deleted)"); trimmed != "" && trimmed != exe {
				candidates = append(candidates, trimmed)
			}
			if exe != "" {
				candidates = append(candidates, exe)
			}
		}
	}
	if len(args) > 0 {
		if arg0 := strings.TrimSpace(args[0]); arg0 != "" {
			if looked, err := exec.LookPath(arg0); err == nil {
				candidates = append(candidates, looked)
			}
			candidates = append(candidates, arg0)
		}
	}
	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() {
			return cand, nil
		}
	}
	return "", errors.New("未找到可用的可执行文件")
}
