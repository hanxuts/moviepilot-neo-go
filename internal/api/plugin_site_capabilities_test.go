package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestPluginSiteAdapter_SunnyPT_SummaryAndFetchProfile(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	saved, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "Sunny",
		Domain:   "sunnypt.top",
		URL:      "https://sunnypt.top/",
		APIKey:   "sunny-secret-key-xyz",
		Cookie:   "cookie-secret-abc",
		Token:    "token-secret-def",
		IsActive: true,
	})
	if err != nil || saved == nil || saved.ID <= 0 {
		t.Fatalf("UpsertSite failed: saved=%+v err=%v", saved, err)
	}
	siteID := saved.ID

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry failed: %v", err)
	}
	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB:           database,
		SiteRegistry: reg,
	})

	sites, err := caps.Sites.ListSites(ctx)
	if err != nil {
		t.Fatalf("ListSites failed: %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("期望 1 个站点，实际 %d", len(sites))
	}
	s := sites[0]
	if s.Schema != "SunnyPT" || !s.HasAPIKey || !s.HasCookie {
		t.Fatalf("SiteSummary 字段不符合预期: %+v", s)
	}
	rawJSON, _ := json.Marshal(s)
	for _, secret := range []string{"sunny-secret-key-xyz", "cookie-secret-abc", "token-secret-def"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("SiteSummary 严禁泄露任何凭据明文: %s", string(rawJSON))
		}
	}

	provider, ok := caps.Sites.(pluginhost.SiteProfileProvider)
	if !ok {
		t.Fatal("caps.Sites 未实现 pluginhost.SiteProfileProvider")
	}
	prof, err := provider.GetSiteFetchProfile(ctx, siteID)
	if err != nil || prof == nil {
		t.Fatalf("GetSiteFetchProfile failed: prof=%+v err=%v", prof, err)
	}
	if prof.Schema != "SunnyPT" || prof.APIURL != "https://api.sunnypt.top/api/v1/mp" || prof.APIKey != "sunny-secret-key-xyz" {
		t.Fatalf("SiteFetchProfile 字段不符合预期: %+v", prof)
	}
}
