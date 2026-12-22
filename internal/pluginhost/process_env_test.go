package pluginhost

import (
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestPluginSoftGoMemLimitMB(t *testing.T) {
	cases := []struct {
		maxMB int
		want  int
	}{
		{0, 64},    // 默认 512MB -> 64MiB
		{512, 64},  // 512 / 8 = 64MiB
		{256, 32},  // 256 / 8 = 32MiB
		{128, 32},  // 下限 32MiB (<= 128*3/4=96)
		{32, 24},   // 极小配额不超 75%
		{16, 16},   // 硬下限 16MiB
		{2048, 128}, // 上限 128MiB
	}
	for _, tc := range cases {
		if got := pluginSoftGoMemLimitMB(tc.maxMB); got != tc.want {
			t.Errorf("pluginSoftGoMemLimitMB(%d) = %d, want %d", tc.maxMB, got, tc.want)
		}
	}
}

func TestBuildPluginChildEnv_InjectsMemoryBounds(t *testing.T) {
	m := pluginsdk.Manifest{
		ID: "AutoSignIn",
		Resources: pluginsdk.ResourcesSpec{
			MaxMemoryMB: 512,
		},
	}
	env := buildPluginChildEnv(m, "/tmp/p.sock", "/tmp/h.sock", "tok", "/dir", "/data", "/tmp", "v1.0.10", nil)
	if !slices.Contains(env, "GOMEMLIMIT=64MiB") {
		t.Fatalf("子进程环境变量缺少 GOMEMLIMIT=64MiB: %v", env)
	}
	if !slices.Contains(env, "GOGC=50") {
		t.Fatalf("子进程环境变量缺少 GOGC=50: %v", env)
	}
}
