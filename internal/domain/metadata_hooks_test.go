package domain

import (
	"context"
	"testing"
)

type historyResourceCorrection struct{ last MediaCorrectionInput }

func (h *historyResourceCorrection) InvokeMediaCorrection(_ context.Context, in MediaCorrectionInput) MediaCorrectionResult {
	h.last = in
	if in.DownloadHistory == nil {
		return MediaCorrectionResult{}
	}
	hist := in.DownloadHistory
	episode := hist.TargetTorrentRange.Begin.Episode + hist.OriginalFileRange.Begin.Episode - hist.OriginalTorrentRange.Begin.Episode
	return MediaCorrectionResult{Updated: true, Season: hist.TargetTorrentRange.Begin.Season, SeasonEnd: hist.TargetTorrentRange.End.Season, Episode: episode, EpisodeEnd: episode}
}
func correctionParsedRange(s, e, end int) *ParsedMedia {
	return &ParsedMedia{BeginSeason: &s, BeginEpisode: &e, EndEpisode: &end}
}
func TestTrustedDownloadHistoryCorrectsActualFileAndRetainsOriginal(t *testing.T) {
	original, target, file := correctionParsedRange(1, 13, 24), correctionParsedRange(2, 1, 12), correctionParsedRange(1, 14, 14)
	history := NewCorrectionDownloadHistory(original, target, file)
	if history == nil {
		t.Fatal("valid download provenance rejected")
	}
	h := &historyResourceCorrection{}
	media := &MediaInfo{TMDBID: 42, Type: MediaTypeTV, Title: "Series", GenreIDs: []int{16}, OriginCountry: []string{"JP"}}
	if !ApplyMediaCorrection(context.Background(), h, file, media, "transfer", "Series E14", "subtitle", "2024-07-01", history) || *file.BeginSeason != 2 || *file.BeginEpisode != 2 {
		t.Fatalf("file plan not corrected: %+v", file)
	}
	if file.OriginalRange.Begin.Season != 1 || file.OriginalRange.Begin.Episode != 14 || h.last.MediaTitle != "Series" || !h.last.Anime {
		t.Fatalf("original/factual evidence lost: %+v %+v", file, h.last)
	}
	ApplyMediaCorrection(context.Background(), h, file, media, "transfer", "", "", "", history)
	if *file.BeginEpisode != 2 || h.last.OriginalEpisode != 14 || h.last.PublishDate != "2024-07-01" {
		t.Fatalf("repeat correction changed file or evidence: %+v %+v", file, h.last)
	}
	if NewCorrectionDownloadHistory(original, correctionParsedRange(2, 1, 13), correctionParsedRange(1, 14, 14)) != nil {
		t.Fatal("unequal torrent target range admitted")
	}
	if NewCorrectionDownloadHistory(original, target, correctionParsedRange(1, 25, 25)) != nil {
		t.Fatal("out-of-torrent file admitted")
	}
}
func TestAnimationEligibilityDoesNotRequireJapaneseOrigin(t *testing.T) {
	h := &historyResourceCorrection{}
	parsed := correctionParsedRange(1, 13, 13)
	media := &MediaInfo{TMDBID: 42, Type: MediaTypeTV, Title: "Western Animation", GenreIDs: []int{16}, OriginCountry: []string{"US"}}
	ApplyMediaCorrection(context.Background(), h, parsed, media, "search", "Western Animation E13", "", "2024-07-01", nil)
	if !h.last.Anime || h.last.Title != "Western Animation E13" || h.last.OriginalEpisode != 13 {
		t.Fatalf("western animation admission lost: %+v", h.last)
	}
	liveAction := &MediaInfo{TMDBID: 43, Type: MediaTypeTV, Title: "Drama", GenreIDs: []int{18}, OriginCountry: []string{"JP"}}
	ApplyMediaCorrection(context.Background(), h, correctionParsedRange(1, 2, 2), liveAction, "search", "Drama E2", "", "", nil)
	if h.last.Anime {
		t.Fatal("live action admitted as animation")
	}
}

func TestCrossSeasonRangeProjectionRequiresKnownInteriorCount(t *testing.T) {
	bs, es, be, ee := 1, 2, 11, 2
	p := &ParsedMedia{BeginSeason: &bs, EndSeason: &es, BeginEpisode: &be, EndEpisode: &ee}
	start, end, ok := MediaEpisodeRangeForSeason(p, 2, 12)
	if !ok || start != 1 || end != 2 {
		t.Fatalf("last season not projected: %d-%d %v", start, end, ok)
	}
	start, end, ok = MediaEpisodeRangeForSeason(p, 1, 12)
	if !ok || start != 11 || end != 12 {
		t.Fatalf("first season not projected: %d-%d %v", start, end, ok)
	}
	if _, _, ok = MediaEpisodeRangeForSeason(p, 1, 0); ok {
		t.Fatal("unknown season end manufactured")
	}
	if _, _, ok = MediaEpisodeRangeForSeason(p, 3, 12); ok {
		t.Fatal("out-of-range season accepted")
	}
}

func TestMissingSeasonIsNotAnExplicitSpecial(t *testing.T) {
	ep := 13
	p := &ParsedMedia{BeginEpisode: &ep, OriginalName: "Series E13"}
	SnapshotMediaCorrection(p)
	if p.OriginalRange.Begin.Season != 1 || p.OriginalExplicitSeason {
		t.Fatalf("missing season became special: %+v", p)
	}
	zero := 0
	sp := &ParsedMedia{BeginSeason: &zero, BeginEpisode: &ep, OriginalName: "Series S00E13"}
	SnapshotMediaCorrection(sp)
	if sp.OriginalRange.Begin.Season != 0 || !sp.OriginalExplicitSeason {
		t.Fatalf("explicit special was lost: %+v", sp)
	}
}

func TestCorrectionContractCarriesEpisodeGroupAndApplyWords(t *testing.T) {
	h := &historyResourceCorrection{}
	words := []string{`EP <> END >> EP+10`}
	parsed := correctionParsedRange(1, 13, 13)
	parsed.EpisodeGroup = "eg-parsed"
	parsed.ApplyWords = words
	media := &MediaInfo{TMDBID: 42, Type: MediaTypeTV, Title: "Series", EpisodeGroup: "eg-media"}
	ApplyMediaCorrection(context.Background(), h, parsed, media, "search", "Series E13", "", "", nil)
	if h.last.EpisodeGroup != "eg-parsed" || len(h.last.ApplyWords) != 1 || h.last.ApplyWords[0] != words[0] {
		t.Fatalf("parsed correction context lost: %+v", h.last)
	}
	words[0] = "mutated"
	if len(h.last.ApplyWords) == 0 || h.last.ApplyWords[0] == "mutated" {
		t.Fatal("correction input aliased caller apply words")
	}
	fallback := correctionParsedRange(1, 2, 2)
	ApplyMediaCorrection(context.Background(), h, fallback, media, "search", "Series E2", "", "", nil)
	if h.last.EpisodeGroup != "eg-media" {
		t.Fatalf("media episode group fallback lost: %+v", h.last)
	}
}
