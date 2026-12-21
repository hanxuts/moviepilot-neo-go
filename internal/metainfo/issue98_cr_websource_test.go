package metainfo

import (
	"context"
	"testing"
)

func TestIssue98CRWebSourceMatrix(t *testing.T) {
	p := NewEngine(ParseOptions{})
	ctx := context.Background()

	cases := []struct {
		name        string
		title       string
		dirChain    []string
		isFile      bool
		wantWeb     string
		wantResType string
	}{
		{
			name:        "uppercase CR before WEB-DL",
			title:       "Foo.Bar.S01E11.2026.1080p.CR.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "lowercase cr before WEB-DL",
			title:       "Foo.Bar.S01E11.2026.1080p.cr.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "mixed-case Cr before WEB-DL",
			title:       "Foo.Bar.S01E11.2026.1080p.Cr.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "uppercase CR before WEBRip",
			title:       "Foo.Bar.S01E11.2026.1080p.CR.WEBRip.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WebRip",
		},
		{
			name:        "uppercase CR before DDP5.1",
			title:       "Foo.Bar.S01E11.2026.1080p.CR.DDP5.1.H264-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "",
		},
		{
			name:        "standalone 1080p.CR",
			title:       "Foo.Bar.S01E11.2026.1080p.CR.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "",
		},
		{
			name:        "standalone 1080p.cr",
			title:       "Foo.Bar.S01E11.2026.1080p.cr.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "",
		},
		{
			name:        "uppercase CR after WEB-DL",
			title:       "Foo.Bar.S01E11.2026.1080p.WEB-DL.CR.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "lowercase cr after WEB-DL",
			title:       "Foo.Bar.S01E11.2026.1080p.WEB-DL.cr.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "bracketed [CR]",
			title:       "Foo.Bar.S01E11.2026.[CR].1080p.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "bracketed [Cr]",
			title:       "Foo.Bar.S01E11.2026.[Cr].1080p.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "anime dialect leading [CR]",
			title:       "[CR] Foo.Bar.S01E11.1080p.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "archive dialect with lowercase cr",
			title:       "Foo.Bar.S01E11.1080p.cr.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "Foo Bar (2026)", "Season 01"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "control Baha",
			title:       "Foo.Bar.S01E11.2026.1080p.Baha.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "Baha",
			wantResType: "WEB-DL",
		},
		{
			name:        "control NF",
			title:       "Foo.Bar.S01E11.2026.1080p.NF.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "NF",
			wantResType: "WEB-DL",
		},
		{
			name:        "control AMZN",
			title:       "Foo.Bar.S01E11.2026.1080p.AMZN.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "AMZN",
			wantResType: "WEB-DL",
		},
		{
			name:        "control ABEMA",
			title:       "Foo.Bar.S01E11.2026.1080p.ABEMA.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "Abema",
			wantResType: "WEB-DL",
		},
		{
			name:        "control ADN",
			title:       "Foo.Bar.S01E11.2026.1080p.ADN.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "ADN",
			wantResType: "WEB-DL",
		},
		{
			name:        "control HIDIVE",
			title:       "Foo.Bar.S01E11.2026.1080p.HIDIVE.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "HIDIVE",
			wantResType: "WEB-DL",
		},
		{
			name:        "control AT-X",
			title:       "Foo.Bar.S01E11.2026.1080p.AT-X.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "AT-X",
			wantResType: "WEB-DL",
		},
		{
			name:        "control B-Global",
			title:       "Foo.Bar.S01E11.2026.1080p.B-Global.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "B-Global",
			wantResType: "WEB-DL",
		},
		{
			name:        "control LINETV",
			title:       "Foo.Bar.S01E11.2026.1080p.LINETV.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "LINETV",
			wantResType: "WEB-DL",
		},
		{
			name:        "control Crunchyroll",
			title:       "Foo.Bar.S01E11.2026.1080p.Crunchyroll.WEB-DL.x264.AAC-TestGroup.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "Crunchyroll",
			wantResType: "WEB-DL",
		},
		{
			name:        "uppercaseOnly BG",
			title:       "Foo.Bar.S01E11.2026.1080p.BG.WEB-DL.H264.AAC-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "B-Global",
			wantResType: "WEB-DL",
		},
		{
			name:        "anime title cr does not shadow bracketed [cr]",
			title:       "[TestSub] Foo cr Bar - 11 [1080p][cr][WEB-DL].mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "non-tech cr before Special does not shadow 1080p.cr.WEB-DL",
			title:       "Foo.S01E11.cr.Special.1080p.cr.WEB-DL.H264-TestWeb.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "WEB-DL",
		},
		{
			name:        "dotted audio channel DDP5.1.cr",
			title:       "Foo.Bar.S01E11.2026.DDP5.1.cr.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "",
		},
		{
			name:        "dotted audio channel AAC2.0.cr",
			title:       "Foo.Bar.S01E11.2026.AAC2.0.cr.mkv",
			dirChain:    []string{"downloads", "anime"},
			isFile:      true,
			wantWeb:     "CR",
			wantResType: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := p.Parse(ctx, tc.title, "", tc.dirChain, tc.isFile)
			if err != nil {
				t.Fatalf("Parse(%q) err: %v", tc.title, err)
			}
			if pm.WebSource != tc.wantWeb {
				t.Fatalf("WebSource mismatch for %q: got=%q want=%q", tc.title, pm.WebSource, tc.wantWeb)
			}
			if pm.ResourceType != tc.wantResType {
				t.Fatalf("ResourceType mismatch for %q: got=%q want=%q", tc.title, pm.ResourceType, tc.wantResType)
			}
		})
	}
}

func TestIssue98CRWebSourceAntiFalsePositive(t *testing.T) {
	p := NewEngine(ParseOptions{})
	ctx := context.Background()

	negatives := []struct {
		name  string
		title string
	}{
		{"Crash title", "Crash.2024.1080p.WEB-DL.H264-TestWeb.mkv"},
		{"Cross title", "Cross.S01E01.1080p.WEB-DL.H264-TestWeb.mkv"},
		{"Secret title", "Secret.S01E01.1080p.WEB-DL.H264-TestWeb.mkv"},
		{"CRC32 token", "Foo.Bar.S01E01.CRC32.1080p.WEB-DL.H264-TestWeb.mkv"},
		{"non-tech Cr without tech markers", "Foo.Bar.S01E01.Cr.2026.mkv"},
		{"lowercase now in tech zone", "Foo.Bar.S01E01.now.1080p.WEB-DL.H264-TestWeb.mkv"},
	}

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := p.Parse(ctx, tc.title, "", []string{"downloads", "anime"}, true)
			if err != nil {
				t.Fatalf("Parse(%q) err: %v", tc.title, err)
			}
			if pm.WebSource != "" {
				t.Fatalf("expected empty WebSource for %q, got %q", tc.title, pm.WebSource)
			}
		})
	}
}
