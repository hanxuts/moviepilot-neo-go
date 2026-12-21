package pluginsdk

// TMDBMetadataHookRequest carries original TMDB API JSON. An empty Metadata
// permits a plugin to provide a virtual season/episode absent from upstream.
type TMDBMetadataHookRequest struct {
	TMDBID int `json:"tmdb_id"`
	Resource string `json:"resource"`
	Season int `json:"season"`
	Episode int `json:"episode"`
	Metadata map[string]any `json:"metadata"`
}

type TMDBMetadataHookResponse struct {
	Updated bool `json:"updated"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type CorrectionEpisodePoint struct {
	Season int `json:"season"`
	Episode int `json:"episode"`
}

type CorrectionEpisodeRange struct {
	Begin CorrectionEpisodePoint `json:"begin"`
	End CorrectionEpisodePoint `json:"end"`
}

type CorrectionDownloadHistory struct {
	OriginalTorrentRange CorrectionEpisodeRange `json:"original_torrent_range"`
	TargetTorrentRange CorrectionEpisodeRange `json:"target_torrent_range"`
	OriginalFileRange CorrectionEpisodeRange `json:"original_file_range"`
}

// MediaCorrectionRequest preserves the untouched resource coordinates across
// stages. Publication evidence is supplied from the host-owned torrent record.
// EpisodeGroup names the selected TMDB episode group (when any), and ApplyWords
// carries the recognition-word rules already applied to the source title.
type MediaCorrectionRequest struct {
	TMDBID int `json:"tmdb_id"`
	MediaType string `json:"media_type"`
	Anime bool `json:"anime"`
	MediaTitle string `json:"media_title,omitempty"`
	Title string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
	PublishDate string `json:"publish_date,omitempty"`
	Stage string `json:"stage,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
	ApplyWords []string `json:"apply_words,omitempty"`
	Season int `json:"season"`
	SeasonEnd int `json:"season_end"`
	Episode int `json:"episode"`
	EpisodeEnd int `json:"episode_end"`
	ExplicitSeason bool `json:"explicit_season"`
	OriginalSeason int `json:"original_season"`
	OriginalSeasonEnd int `json:"original_season_end"`
	OriginalEpisode int `json:"original_episode"`
	OriginalEpisodeEnd int `json:"original_episode_end"`
	DownloadHistory *CorrectionDownloadHistory `json:"download_history,omitempty"`
}

type MediaCorrectionResponse struct {
	Updated bool `json:"updated"`
	Season int `json:"season"`
	SeasonEnd int `json:"season_end"`
	Episode int `json:"episode"`
	EpisodeEnd int `json:"episode_end"`
	Reason string `json:"reason,omitempty"`
}

// SupportedHooks is the exact capability advertisement sent during Init.
func SupportedHooks() []string {
	return []string{HookAuthIntercept, HookSubscribeIntercept, HookMessageAction,
		HookTransferRename, HookTMDBMetadata, HookMediaCorrection}
}
