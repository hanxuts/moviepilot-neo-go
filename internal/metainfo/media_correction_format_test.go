package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestFormattedCrossSeasonRangeRoundTrips(t *testing.T) {
	bs, es, be, ee := 1, 2, 11, 2
	pm := &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &bs, EndSeason: &es, BeginEpisode: &be, EndEpisode: &ee}
	rendered := "Series - " + FormatSeasonEpisode(pm) + ".mkv"
	parsed := ParseTitle(rendered, "")
	if parsed == nil || parsed.BeginSeason == nil || parsed.EndSeason == nil || parsed.BeginEpisode == nil || parsed.EndEpisode == nil ||
		*parsed.BeginSeason != 1 || *parsed.EndSeason != 2 || *parsed.BeginEpisode != 11 || *parsed.EndEpisode != 2 {
		t.Fatalf("formatted cross-season range did not round-trip: %q => %+v", rendered, parsed)
	}
}

func TestFormatSeasonEpisodePreservesCrossSeasonEndpoints(t *testing.T) {
	bs, es, be, ee := 1, 2, 11, 2
	pm := &domain.ParsedMedia{BeginSeason: &bs, EndSeason: &es, BeginEpisode: &be, EndEpisode: &ee}
	if got := FormatSeasonEpisode(pm); got != "S01E11-S02E02" {
		t.Fatalf("cross-season range rendered as %q", got)
	}
	if got := FormatSeasonString(pm); got != "S01-S02" {
		t.Fatalf("cross-season season string rendered as %q", got)
	}
	if got := FormatEpisodeString(pm); got != "E11-E02" {
		t.Fatalf("cross-season episode string rendered as %q", got)
	}
	be, ee = 1, 2
	es = 1
	if got := FormatSeasonEpisode(pm); got != "S01E01-E02" {
		t.Fatalf("same-season range rendered as %q", got)
	}
	es = 2
	bs, be = 0, 1
	if got := FormatSeasonEpisode(pm); got != "S00E01-S02E02" {
		t.Fatalf("special cross-season range rendered as %q", got)
	}
}
