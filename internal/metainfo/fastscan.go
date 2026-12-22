package metainfo

import (
	"strconv"
	"strings"
)

// techTokenKind 定义单遍 DFA 技术规格扫描器（fastTechAC）的词元分类。
type techTokenKind uint8

const (
	tkResolution techTokenKind = iota + 1
	tkSource
	tkVideoCodec
	tkDynamic
	tkSubtitleTag
	tkAudioTag
	tkAudioCodec
	tkBitHint
	tkBitExact
	tkFPSHint
	tkFlag
	tkPlatform
	tkMultiAudioHint
)

type techDictEntry struct {
	raw        string
	kind       techTokenKind
	normalized string
	needASCIIB bool
	upperOnly  bool // 仅全大写生效（如 CR/MA/STAN）
	exactCase  string
}

var (
	fastTechEntries []techDictEntry
	fastTechAC      *acAutomaton
)

func init() {
	entries := []techDictEntry{
		// 分辨率（保留 1080i/720i 等 i 后缀，与 rePixFull 语义一致）
		{"4320p", tkResolution, "4320p", true, false, ""},
		{"4320i", tkResolution, "4320i", true, false, ""},
		{"2160p", tkResolution, "2160p", true, false, ""},
		{"2160i", tkResolution, "2160i", true, false, ""},
		{"1440p", tkResolution, "1440p", true, false, ""},
		{"1440i", tkResolution, "1440i", true, false, ""},
		{"1080p", tkResolution, "1080p", true, false, ""},
		{"1080i", tkResolution, "1080i", true, false, ""},
		{"720p", tkResolution, "720p", true, false, ""},
		{"720i", tkResolution, "720i", true, false, ""},
		{"576p", tkResolution, "576p", true, false, ""},
		{"576i", tkResolution, "576i", true, false, ""},
		{"540p", tkResolution, "540p", true, false, ""},
		{"540i", tkResolution, "540i", true, false, ""},
		{"480p", tkResolution, "480p", true, false, ""},
		{"480i", tkResolution, "480i", true, false, ""},
		{"360p", tkResolution, "360p", true, false, ""},
		{"360i", tkResolution, "360i", true, false, ""},
		{"bd2160p", tkResolution, "2160p", true, false, ""},
		{"bd1080p", tkResolution, "1080p", true, false, ""},
		{"bd720p", tkResolution, "720p", true, false, ""},
		{"bdrip2160p", tkResolution, "2160p", true, false, ""},
		{"bdrip1080p", tkResolution, "1080p", true, false, ""},
		{"bdrip720p", tkResolution, "720p", true, false, ""},
		{"bd-rip2160p", tkResolution, "2160p", true, false, ""},
		{"bd-rip1080p", tkResolution, "1080p", true, false, ""},
		{"bd-rip720p", tkResolution, "720p", true, false, ""},
		{"brrip2160p", tkResolution, "2160p", true, false, ""},
		{"brrip1080p", tkResolution, "1080p", true, false, ""},
		{"brrip720p", tkResolution, "720p", true, false, ""},
		{"bluray2160p", tkResolution, "2160p", true, false, ""},
		{"bluray1080p", tkResolution, "1080p", true, false, ""},
		{"bluray720p", tkResolution, "720p", true, false, ""},
		{"blu-ray2160p", tkResolution, "2160p", true, false, ""},
		{"blu-ray1080p", tkResolution, "1080p", true, false, ""},
		{"blu-ray720p", tkResolution, "720p", true, false, ""},
		{"webrip2160p", tkResolution, "2160p", true, false, ""},
		{"webrip1080p", tkResolution, "1080p", true, false, ""},
		{"webrip720p", tkResolution, "720p", true, false, ""},
		{"web-rip2160p", tkResolution, "2160p", true, false, ""},
		{"web-rip1080p", tkResolution, "1080p", true, false, ""},
		{"web-rip720p", tkResolution, "720p", true, false, ""},
		{"webdl2160p", tkResolution, "2160p", true, false, ""},
		{"webdl1080p", tkResolution, "1080p", true, false, ""},
		{"webdl720p", tkResolution, "720p", true, false, ""},
		{"web-dl2160p", tkResolution, "2160p", true, false, ""},
		{"web-dl1080p", tkResolution, "1080p", true, false, ""},
		{"web-dl720p", tkResolution, "720p", true, false, ""},
		{"3840x2160", tkResolution, "2160p", true, false, ""},
		{"2560x1440", tkResolution, "1440p", true, false, ""},
		{"1920x1080", tkResolution, "1080p", true, false, ""},
		{"1280x720", tkResolution, "720p", true, false, ""},
		{"8k", tkResolution, "4320p", true, false, ""},
		{"4k", tkResolution, "2160p", true, false, ""},
		{"2k", tkResolution, "1080p", true, false, ""},
		{"８k", tkResolution, "4320p", true, false, ""},
		{"８ｋ", tkResolution, "4320p", true, false, ""},
		{"８Ｋ", tkResolution, "4320p", true, false, ""},
		{"8ｋ", tkResolution, "4320p", true, false, ""},
		{"8Ｋ", tkResolution, "4320p", true, false, ""},
		{"４k", tkResolution, "2160p", true, false, ""},
		{"４ｋ", tkResolution, "2160p", true, false, ""},
		{"４Ｋ", tkResolution, "2160p", true, false, ""},
		{"4ｋ", tkResolution, "2160p", true, false, ""},
		{"4Ｋ", tkResolution, "2160p", true, false, ""},
		{"２k", tkResolution, "1080p", true, false, ""},
		{"２ｋ", tkResolution, "1080p", true, false, ""},
		{"２Ｋ", tkResolution, "1080p", true, false, ""},
		{"2ｋ", tkResolution, "1080p", true, false, ""},
		{"2Ｋ", tkResolution, "1080p", true, false, ""},

		// 片源
		{"uhd bluray", tkSource, "UHD BluRay", true, false, ""},
		{"uhd blu-ray", tkSource, "UHD BluRay", true, false, ""},
		{"blu-ray", tkSource, "BluRay", true, false, ""},
		{"bluray", tkSource, "BluRay", true, false, ""},
		{"bdremux", tkSource, "REMUX", true, false, ""},
		{"remux", tkSource, "REMUX", true, false, ""},
		{"web-dl", tkSource, "WEB-DL", true, false, ""},
		{"web_dl", tkSource, "WEB-DL", true, false, ""},
		{"web.dl", tkSource, "WEB-DL", true, false, ""},
		{"webdl", tkSource, "WEB-DL", true, false, ""},
		{"web-rip", tkSource, "WebRip", true, false, ""},
		{"web_rip", tkSource, "WebRip", true, false, ""},
		{"web.rip", tkSource, "WebRip", true, false, ""},
		{"webrip", tkSource, "WebRip", true, false, ""},
		{"bd-rip", tkSource, "BDRIP", true, false, ""},
		{"bd_rip", tkSource, "BDRIP", true, false, ""},
		{"uhdbdrip", tkSource, "BDRIP", true, false, ""},
		{"uhdbrrip", tkSource, "BDRIP", true, false, ""},
		{"bdrip", tkSource, "BDRIP", true, false, ""},
		{"br-rip", tkSource, "BDRIP", true, false, ""},
		{"br_rip", tkSource, "BDRIP", true, false, ""},
		{"brrip", tkSource, "BDRIP", true, false, ""},
		{"minibd", tkSource, "BDRIP", true, false, ""},
		{"mini-bd", tkSource, "BDRIP", true, false, ""},
		{"mini_bd", tkSource, "BDRIP", true, false, ""},
		{"uhdtv", tkSource, "UHDTV", true, false, ""},
		{"hdtvraw", tkSource, "HDTV", true, false, ""},
		{"hdtv", tkSource, "HDTV", true, false, ""},
		{"hdtvrip", tkSource, "TVRip", true, false, ""},
		{"hdtv-rip", tkSource, "TVRip", true, false, ""},
		{"hdtv_rip", tkSource, "TVRip", true, false, ""},
		{"tv-rip", tkSource, "TVRip", true, false, ""},
		{"tv_rip", tkSource, "TVRip", true, false, ""},
		{"tvrip", tkSource, "TVRip", true, false, ""},
		{"pdtv", tkSource, "TVRip", true, false, ""},
		{"dsr", tkSource, "TVRip", true, false, ""},
		{"satrip", tkSource, "TVRip", true, false, ""},
		{"dvbrip", tkSource, "TVRip", true, false, ""},
		{"dvd-rip", tkSource, "DVDRip", true, false, ""},
		{"dvd_rip", tkSource, "DVDRip", true, false, ""},
		{"dvdrip", tkSource, "DVDRip", true, false, ""},
		{"svcd", tkSource, "DVDRip", true, false, ""},
		{"vcd", tkSource, "DVDRip", true, false, ""},
		{"hd-rip", tkSource, "HDRip", true, false, ""},
		{"hd_rip", tkSource, "HDRip", true, false, ""},
		{"hdrip", tkSource, "HDRip", true, false, ""},
		{"hd-dvd", tkSource, "HDDVD", true, false, ""},
		{"hd_dvd", tkSource, "HDDVD", true, false, ""},
		{"hddvd", tkSource, "HDDVD", true, false, ""},
		{"video_ts", tkSource, "DVD", true, false, ""},
		{"dvd5", tkSource, "DVD", true, false, ""},
		{"dvd9", tkSource, "DVD", true, false, ""},
		{"dvd", tkSource, "DVD", true, false, ""},
		{"bdmv", tkSource, "BluRay", true, false, ""},
		{"hdcam", tkSource, "HDCAM", true, false, ""},
		{"hd-cam", tkSource, "HDCAM", true, false, ""},
		{"hd_cam", tkSource, "HDCAM", true, false, ""},
		{"hdts", tkSource, "HDTS", true, false, ""},
		{"hd-ts", tkSource, "HDTS", true, false, ""},
		{"hd_ts", tkSource, "HDTS", true, false, ""},
		{"hdtc", tkSource, "HDTC", true, false, ""},
		{"hd-tc", tkSource, "HDTC", true, false, ""},
		{"hd_tc", tkSource, "HDTC", true, false, ""},
		{"camrip", tkSource, "CAMRip", true, false, ""},
		{"cam-rip", tkSource, "CAMRip", true, false, ""},
		{"cam_rip", tkSource, "CAMRip", true, false, ""},
		{"tsrip", tkSource, "TSRip", true, false, ""},
		{"ts-rip", tkSource, "TSRip", true, false, ""},
		{"ts_rip", tkSource, "TSRip", true, false, ""},
		{"tcrip", tkSource, "TCRip", true, false, ""},
		{"tc-rip", tkSource, "TCRip", true, false, ""},
		{"tc_rip", tkSource, "TCRip", true, false, ""},
		{"telesync", tkSource, "Telesync", true, false, ""},
		{"telecine", tkSource, "Telecine", true, false, ""},
		{"dvdscr", tkSource, "DVDSCR", true, false, ""},
		{"dvd-scr", tkSource, "DVDSCR", true, false, ""},
		{"dvd_scr", tkSource, "DVDSCR", true, false, ""},
		{"bdscr", tkSource, "BDScr", true, false, ""},
		{"bd-scr", tkSource, "BDScr", true, false, ""},
		{"bd_scr", tkSource, "BDScr", true, false, ""},
		{"webscr", tkSource, "WEBScr", true, false, ""},
		{"web-scr", tkSource, "WEBScr", true, false, ""},
		{"web_scr", tkSource, "WEBScr", true, false, ""},
		{"predvd", tkSource, "PreDVD", true, false, ""},
		{"pdvd", tkSource, "PDVD", true, false, ""},
		{"screener", tkSource, "Screener", true, false, ""},
		{"workprint", tkSource, "Workprint", true, false, ""},
		{"cam", tkSource, "CAM", true, false, ""},
		{"ts", tkSource, "TS", true, false, ""},
		{"tc", tkSource, "TC", true, false, ""},
		{"scr", tkSource, "SCR", true, false, ""},

		// 视频编码
		{"h.265", tkVideoCodec, "H265", true, false, ""},
		{"h265", tkVideoCodec, "H265", true, false, ""},
		{"h 265", tkVideoCodec, "H265", true, false, ""},
		{"h.264", tkVideoCodec, "H264", true, false, ""},
		{"h264", tkVideoCodec, "H264", true, false, ""},
		{"h 264", tkVideoCodec, "H264", true, false, ""},
		{"x.265", tkVideoCodec, "x265", true, false, ""},
		{"x265", tkVideoCodec, "x265", true, false, ""},
		{"x.264", tkVideoCodec, "x264", true, false, ""},
		{"x264", tkVideoCodec, "x264", true, false, ""},
		{"x266", tkVideoCodec, "x266", true, false, ""},
		{"hevc", tkVideoCodec, "HEVC", true, false, ""},
		{"avc", tkVideoCodec, "AVC", true, false, ""},
		{"av1", tkVideoCodec, "AV1", true, false, ""},
		{"vp9", tkVideoCodec, "VP9", true, false, ""},
		{"vvc", tkVideoCodec, "VVC", true, false, ""},
		{"mvc", tkVideoCodec, "MVC", true, false, ""},
		{"vc-1", tkVideoCodec, "VC-1", true, false, ""},
		{"vc1", tkVideoCodec, "VC-1", true, false, ""},
		{"mpeg-2", tkVideoCodec, "MPEG-2", true, false, ""},
		{"mpeg2", tkVideoCodec, "MPEG-2", true, false, ""},
		{"xvid", tkVideoCodec, "Xvid", true, false, ""},
		{"divx", tkVideoCodec, "DivX", true, false, ""},
		{"avs+", tkVideoCodec, "AVS+", true, false, ""},
		{"avs2", tkVideoCodec, "AVS2", true, false, ""},
		{"avs3", tkVideoCodec, "AVS3", true, false, ""},

		// 动态范围与特效
		{"dolby vision", tkDynamic, "DV", true, false, ""},
		{"dolby.vision", tkDynamic, "DV", true, false, ""},
		{"dolby-vision", tkDynamic, "DV", true, false, ""},
		{"dolby_vision", tkDynamic, "DV", true, false, ""},
		{"dovi", tkDynamic, "DV", true, false, ""},
		{"dv", tkDynamic, "DV", true, false, ""},
		{"hdr10+", tkDynamic, "HDR10+", true, false, ""},
		{"hdr10plus", tkDynamic, "HDR10+", true, false, ""},
		{"hdr10p", tkDynamic, "HDR10+", true, false, ""},
		{"hdrvivid", tkDynamic, "HDRVivid", true, false, ""},
		{"hdr vivid", tkDynamic, "HDRVivid", true, false, ""},
		{"hdr-vivid", tkDynamic, "HDRVivid", true, false, ""},
		{"hdr.vivid", tkDynamic, "HDRVivid", true, false, ""},
		{"菁彩hdr", tkDynamic, "HDRVivid", false, false, ""},
		{"hdr10", tkDynamic, "HDR10", true, false, ""},
		{"hdr", tkDynamic, "HDR", true, false, ""},
		{"hlg", tkDynamic, "HLG", true, false, ""},
		{"sdr", tkDynamic, "SDR", true, false, ""},
		{"edr", tkDynamic, "EDR", true, false, ""},
		{"3d", tkDynamic, "3D", true, false, ""},
		{"hq", tkDynamic, "HQ", true, false, ""},
		{"杜比视界", tkDynamic, "DV", false, false, ""},
		{"杜比視界", tkDynamic, "DV", false, false, ""},

		// 字幕/音轨中文标签
		{"特效字幕", tkSubtitleTag, "特效字幕", false, false, ""},
		{"特效", tkSubtitleTag, "特效字幕", false, false, ""},
		{"简繁内封", tkSubtitleTag, "中字", false, false, ""},
		{"简繁字幕", tkSubtitleTag, "中字", false, false, ""},
		{"简繁", tkSubtitleTag, "中字", false, false, ""},
		{"簡繁", tkSubtitleTag, "中字", false, false, ""},
		{"简/繁", tkSubtitleTag, "中字", false, false, ""},
		{"簡/繁", tkSubtitleTag, "中字", false, false, ""},
		{"繁/简", tkSubtitleTag, "中字", false, false, ""},
		{"繁/簡", tkSubtitleTag, "中字", false, false, ""},
		{"简/英", tkSubtitleTag, "中字", false, false, ""},
		{"繁/英", tkSubtitleTag, "中字", false, false, ""},
		{"中/英", tkSubtitleTag, "中字", false, false, ""},
		{"中/日", tkSubtitleTag, "中字", false, false, ""},
		{"繁简", tkSubtitleTag, "中字", false, false, ""},
		{"繁簡", tkSubtitleTag, "中字", false, false, ""},
		{"简日", tkSubtitleTag, "中字", false, false, ""},
		{"簡日", tkSubtitleTag, "中字", false, false, ""},
		{"繁日", tkSubtitleTag, "中字", false, false, ""},
		{"简英", tkSubtitleTag, "中字", false, false, ""},
		{"簡英", tkSubtitleTag, "中字", false, false, ""},
		{"繁英", tkSubtitleTag, "中字", false, false, ""},
		{"中英", tkSubtitleTag, "中字", false, false, ""},
		{"中日", tkSubtitleTag, "中字", false, false, ""},
		{"简中", tkSubtitleTag, "中字", false, false, ""},
		{"簡中", tkSubtitleTag, "中字", false, false, ""},
		{"繁中", tkSubtitleTag, "中字", false, false, ""},
		{"简体", tkSubtitleTag, "中字", false, false, ""},
		{"簡體", tkSubtitleTag, "中字", false, false, ""},
		{"繁体", tkSubtitleTag, "中字", false, false, ""},
		{"繁體", tkSubtitleTag, "中字", false, false, ""},
		{"中字", tkSubtitleTag, "中字", false, false, ""},
		{"中文", tkSubtitleTag, "中字", false, false, ""},
		{"双语", tkSubtitleTag, "中字", false, false, ""},
		{"雙語", tkSubtitleTag, "中字", false, false, ""},
		{"官译", tkSubtitleTag, "中字", false, false, ""},
		{"官譯", tkSubtitleTag, "中字", false, false, ""},
		{"chs", tkSubtitleTag, "中字", true, false, ""},
		{"cht", tkSubtitleTag, "中字", true, false, ""},
		{"jpsc", tkSubtitleTag, "中字", true, false, ""},
		{"jptc", tkSubtitleTag, "中字", true, false, ""},
		{"jpchs", tkSubtitleTag, "中字", true, false, ""},
		{"jpcht", tkSubtitleTag, "中字", true, false, ""},
		{"jpgb", tkSubtitleTag, "中字", true, false, ""},
		{"jpbig5", tkSubtitleTag, "中字", true, false, ""},
		{"jpn_sc", tkSubtitleTag, "中字", true, false, ""},
		{"jp_sc", tkSubtitleTag, "中字", true, false, ""},
		{"jap_sc", tkSubtitleTag, "中字", true, false, ""},
		{"jpn&sc", tkSubtitleTag, "中字", true, false, ""},
		{"jp&sc", tkSubtitleTag, "中字", true, false, ""},
		{"jpn sc", tkSubtitleTag, "中字", true, false, ""},
		{"jp sc", tkSubtitleTag, "中字", true, false, ""},
		{"jpn_tc", tkSubtitleTag, "中字", true, false, ""},
		{"jp_tc", tkSubtitleTag, "中字", true, false, ""},
		{"jap_tc", tkSubtitleTag, "中字", true, false, ""},
		{"jpn&tc", tkSubtitleTag, "中字", true, false, ""},
		{"jp&tc", tkSubtitleTag, "中字", true, false, ""},
		{"jpn tc", tkSubtitleTag, "中字", true, false, ""},
		{"jp tc", tkSubtitleTag, "中字", true, false, ""},
		{"sc_jpn", tkSubtitleTag, "中字", true, false, ""},
		{"sc_jp", tkSubtitleTag, "中字", true, false, ""},
		{"sc_jap", tkSubtitleTag, "中字", true, false, ""},
		{"sc&jpn", tkSubtitleTag, "中字", true, false, ""},
		{"sc&jp", tkSubtitleTag, "中字", true, false, ""},
		{"tc_jpn", tkSubtitleTag, "中字", true, false, ""},
		{"tc_jp", tkSubtitleTag, "中字", true, false, ""},
		{"tc_jap", tkSubtitleTag, "中字", true, false, ""},
		{"tc&jpn", tkSubtitleTag, "中字", true, false, ""},
		{"tc&jp", tkSubtitleTag, "中字", true, false, ""},
		{"sc_tc", tkSubtitleTag, "中字", true, false, ""},
		{"sc&tc", tkSubtitleTag, "中字", true, false, ""},
		{"sc＆tc", tkSubtitleTag, "中字", true, false, ""},
		{"tc_sc", tkSubtitleTag, "中字", true, false, ""},
		{"tc&sc", tkSubtitleTag, "中字", true, false, ""},
		{"sc_cht", tkSubtitleTag, "中字", true, false, ""},
		{"chs_tc", tkSubtitleTag, "中字", true, false, ""},
		{"big5", tkSubtitleTag, "中字", true, false, ""},
		{"gb", tkSubtitleTag, "中字", true, false, ""},
		{"国语", tkAudioTag, "国语", false, false, ""},
		{"國語", tkAudioTag, "国语", false, false, ""},
		{"国配", tkAudioTag, "国语", false, false, ""},
		{"國配", tkAudioTag, "国语", false, false, ""},
		{"粤语", tkAudioTag, "粤语", false, false, ""},
		{"粵語", tkAudioTag, "粤语", false, false, ""},
		{"粤配", tkAudioTag, "粤语", false, false, ""},
		{"粵配", tkAudioTag, "粤语", false, false, ""},
		{"杜比全景声", tkAudioTag, "Atmos", false, false, ""},

		// 音频编码触发词
		{"truehd", tkAudioCodec, "TrueHD", false, false, ""},
		{"dtshdma", tkAudioCodec, "DTS-HD MA", false, false, ""},
		{"dts-hdma", tkAudioCodec, "DTS-HD MA", false, false, ""},
		{"dtshdhr", tkAudioCodec, "DTS-HD HR", false, false, ""},
		{"dts-hdhr", tkAudioCodec, "DTS-HD HR", false, false, ""},
		{"dtsxma", tkAudioCodec, "DTS:X MA", false, false, ""},
		{"dtsx", tkAudioCodec, "DTS:X", false, false, ""},
		{"dts", tkAudioCodec, "DTS", false, false, ""},
		{"ddpa", tkAudioCodec, "DDPA", false, false, ""},
		{"ddp", tkAudioCodec, "DDP", false, false, ""},
		{"dd+", tkAudioCodec, "DD+", false, false, ""},
		{"dd", tkAudioCodec, "DD", false, false, ""},
		{"eac3", tkAudioCodec, "EAC3", false, false, ""},
		{"e-ac-3", tkAudioCodec, "EAC3", false, false, ""},
		{"eac-3", tkAudioCodec, "EAC3", false, false, ""},
		{"e-ac3", tkAudioCodec, "EAC3", false, false, ""},
		{"ac3", tkAudioCodec, "AC3", false, false, ""},
		{"ac-3", tkAudioCodec, "AC3", false, false, ""},
		{"aac", tkAudioCodec, "AAC", false, false, ""},
		{"flac", tkAudioCodec, "FLAC", false, false, ""},
		{"alac", tkAudioCodec, "ALAC", false, false, ""},
		{"lpcm", tkAudioCodec, "LPCM", false, false, ""},
		{"pcm", tkAudioCodec, "PCM", false, false, ""},
		{"opus", tkAudioCodec, "OPUS", false, false, ""},
		{"mp2", tkAudioCodec, "MP2", false, false, ""},
		{"av3a", tkAudioCodec, "AV3A", false, false, ""},
		{"avsa", tkAudioCodec, "AVSA", false, false, ""},
		{"audio", tkMultiAudioHint, "audio", false, false, ""},

		// 位深提示
		{"bit", tkBitHint, "bit", false, false, ""},
		{"ma10p", tkBitExact, "10bit", true, false, ""},
		{"ma10", tkBitExact, "10bit", true, false, ""},
		{"hi10p", tkBitExact, "10bit", true, false, ""},
		{"hi10", tkBitExact, "10bit", true, false, ""},
		{"ma8p", tkBitExact, "8bit", true, false, ""},
		{"ma8", tkBitExact, "8bit", true, false, ""},
		{"hi8p", tkBitExact, "8bit", true, false, ""},
		{"hi8", tkBitExact, "8bit", true, false, ""},
		{"ma12p", tkBitExact, "12bit", true, false, ""},
		{"ma12", tkBitExact, "12bit", true, false, ""},
		{"hi12p", tkBitExact, "12bit", true, false, ""},
		{"hi12", tkBitExact, "12bit", true, false, ""},

		// 帧率提示
		{"fps", tkFPSHint, "fps", false, false, ""},
		{"帧", tkFPSHint, "帧", false, false, ""},

		// 版本与片源标志
		{"uhd", tkFlag, "UHD", true, false, ""},
		{"diy", tkFlag, "DIY", true, false, ""},
		{"hybrid", tkFlag, "HYBRID", true, false, ""},
		{"repack", tkFlag, "REPACK", true, false, ""},
		{"proper", tkFlag, "PROPER", true, false, ""},
		{"web", tkFlag, "WEB", true, false, ""},
		{"bd", tkFlag, "BD", true, true, ""},
	}

	// 将全部流媒体平台表并入同一个 DFA，免去 extractWebSource 的 FieldsFunc 切片分配
	for k, canon := range streamingPlatformMap {
		if strings.Contains(k, " ") {
			continue // 多词平台（如 "apple tv+"）保留给词元匹配或一并加入
		}
		up := strings.ToUpper(k)
		_, upperOnly := uppercaseOnlyPlatformTokens[up]
		exactCase := ""
		if k == "it" {
			exactCase = "iT"
		}
		entries = append(entries, techDictEntry{
			raw:        k,
			kind:       tkPlatform,
			normalized: canon,
			needASCIIB: true,
			upperOnly:  upperOnly,
			exactCase:  exactCase,
		})
	}

	fastTechEntries = entries
	pats := make([]acPattern, len(entries))
	for i, e := range entries {
		pats[i] = acPattern{Pattern: e.raw, ID: i, Tag: e.normalized}
	}
	fastTechAC = newACAutomaton(pats, true)
}

// extractTechSpecsFast 通过单次零分配 Aho-Corasick DFA 遍历完成全部技术规格提取
// （分辨率 / 帧率 / 位深 / 片源 / 视频编码 / 动态范围 / 音轨 / 平台），消除 8+ 次高开销正则扫描。
func extractTechSpecsFast(scope string, ev *dialectEvidence) {
	if scope == "" {
		return
	}
	var (
		hasUHD, hasBluRay, hasRemux, hasDIY, hasHybrid, hasRepack, hasProper, hasWEB, hasBD bool
		has10BitToken                                                                bool
		hasAudioHint, hasMultiAudioHint                                              bool
		strictCamVal, ambCamVal                                                      string
		firstAudioPos                                                                = -1
		firstPixPos                                                                  = -1
		firstPixVal                                                                  string
		firstPlatformPos                                                             = -1
		firstPlatformVal                                                             string
		firstNonUpperCRPos                                                           = -1
		effects                                                                      [6]string
		effectCount                                                                  int
		tcBrackets                                                                   *tcBracketCache
		tcBrkState                                                                   uint8
	)

	addEffect := func(e string) {
		for i := 0; i < effectCount; i++ {
			if effects[i] == e {
				return
			}
		}
		if effectCount < len(effects) {
			effects[effectCount] = e
			effectCount++
		}
	}

	if ev.ResourceEffect != "" {
		for _, p := range strings.Fields(ev.ResourceEffect) {
			addEffect(p)
		}
	}

	fastTechAC.Walk(scope, func(start, end, id int) bool {
		e := fastTechEntries[id]
		switch e.kind {
		case tkResolution:
			if hasASCIIWordBoundary(scope, start, end) {
				// 跳过 `4K.REMASTERED` / `4K Remastered`（含全角４Ｋ）修复版宣传标记，不误当成实际视频分辨率
				if isKResolutionToken(e.raw) && isFollowedByRemastered(scope, end) {
					return true
				}
				if firstPixPos < 0 || start < firstPixPos {
					firstPixPos = start
					firstPixVal = e.normalized
				}
				switch e.raw {
				case "bd2160p", "bd1080p", "bd720p":
					hasBD = true
				case "bdrip2160p", "bdrip1080p", "bdrip720p", "bd-rip2160p", "bd-rip1080p", "bd-rip720p", "brrip2160p", "brrip1080p", "brrip720p":
					if ev.ResourceType == "" {
						ev.ResourceType = "BDRIP"
					}
				case "bluray2160p", "bluray1080p", "bluray720p", "blu-ray2160p", "blu-ray1080p", "blu-ray720p":
					hasBluRay = true
				case "webrip2160p", "webrip1080p", "webrip720p", "web-rip2160p", "web-rip1080p", "web-rip720p":
					if ev.ResourceType == "" {
						ev.ResourceType = "WebRip"
					}
				case "webdl2160p", "webdl1080p", "webdl720p", "web-dl2160p", "web-dl1080p", "web-dl720p":
					if ev.ResourceType == "" {
						ev.ResourceType = "WEB-DL"
					}
				}
			}

		case tkSource:
			if !hasASCIIWordBoundary(scope, start, end) {
				return true
			}
			// 避免复合词中的子词元重叠抢占（如 HD-DVD 中的 dvd、DVD-Rip 中的 dvd、VIDEO_TS 中的 ts、HD-TS 中的 ts）
			if e.raw == "dvd" && isSubPartOfCompoundDVD(scope, start, end) {
				return true
			}
			if (e.raw == "cam" || e.raw == "ts" || e.raw == "tc" || e.raw == "scr") && isSubPartOfCompoundCam(scope, start, end) {
				return true
			}
			// 排除 MPEG2-TS / MPEG-TS / M2-TS 封装流、VIDEO_TS 目录与小写视频扩展名 .ts
			if e.raw == "ts" && (isMPEGTSContext(scope, start) || isVideoTSPrefix(scope, start) || isTSFileExtensionFast(scope, start, end)) {
				return true
			}
			// 排除 [TC] / CHS&TC / 简繁/TC 等繁体字幕标签误判为 Telecine 枪版
			if e.raw == "tc" && isTraditionalCNSubTCFastCached(scope, start, end, &tcBrackets, &tcBrkState) {
				return true
			}
			switch e.normalized {
			case "UHD BluRay":
				hasUHD = true
				hasBluRay = true
			case "BluRay":
				hasBluRay = true
			case "REMUX":
				hasRemux = true
			case "HDCAM", "HDTS", "HDTC", "CAMRip", "TSRip", "TCRip", "Telesync", "Telecine", "DVDSCR", "BDScr", "WEBScr", "PreDVD", "PDVD":
				if strictCamVal == "" {
					strictCamVal = e.normalized
				}
			case "CAM", "TS", "TC", "SCR", "Screener", "Workprint":
				// 模糊片名/枪版词不抢占高画质来源，且标题靠前非全大写的词元（如 Body.Cam.2020）不作为枪版来源
				if ambCamVal == "" && !looksLikeTitleWordCamFast(scope, start, end) {
					ambCamVal = e.normalized
				}
			default:
				if ev.ResourceType == "" {
					ev.ResourceType = e.normalized
				}
			}

		case tkVideoCodec:
			if !hasASCIIWordBoundary(scope, start, end) {
				return true
			}
			if ev.VideoEncode == "" {
				ev.VideoEncode = e.normalized
			}

		case tkDynamic:
			if e.needASCIIB && !hasASCIIWordBoundary(scope, start, end) {
				// 特例：紧贴写法 DVHDR10+
				if !(e.raw == "dv" && (start == 0 || !isASCIIAlphaNum(scope[start-1])) &&
					end+3 <= len(scope) && asciiEqualFold3(scope[end:end+3], 'h', 'd', 'r')) {
					return true
				}
			}
			addEffect(e.normalized)

		case tkSubtitleTag:
			if e.needASCIIB && !hasASCIIWordBoundary(scope, start, end) {
				return true
			}
			// 防止把 "20.68 GB" / "11.63GB" 体积单位误判为 GB 简中字幕
			if e.raw == "gb" && isGBFileSizeContext(scope, start) {
				return true
			}
			// 防止把剧情/描述里的 "视觉特效" / "特效大片" 误判为特效字幕
			if e.raw == "特效" && isNonSubtitleEffectContext(scope, start, end) {
				return true
			}
			ev.SubtitleTags = appendUnique(ev.SubtitleTags, e.normalized)

		case tkAudioTag:
			ev.AudioTags = appendUnique(ev.AudioTags, e.normalized)

		case tkAudioCodec:
			// 左边界不可紧邻字母数字，右边界可紧邻数字声道（如 AAC2.0 / TrueHD7.1 / FLAC1.0）或乘号音轨数（AACx2 / FLACx3）
			if start > 0 && isASCIIAlphaNum(scope[start-1]) {
				return true
			}
			if end < len(scope) && isASCIILetter(scope[end]) {
				// 允许紧跟 `x\d` 多音轨后缀（如 AACx2 / FLACx3 / AC3x2）
				if !((scope[end] == 'x' || scope[end] == 'X') && end+1 < len(scope) && scope[end+1] >= '1' && scope[end+1] <= '9' && (end+2 == len(scope) || !isASCIIAlphaNum(scope[end+2]))) {
					return true
				}
			}
			hasAudioHint = true
			if firstAudioPos < 0 || start < firstAudioPos {
				firstAudioPos = start
			}

		case tkMultiAudioHint:
			hasMultiAudioHint = true

		case tkBitHint:
			// 匹配 8bit/10bit/12bit/16bit（含 10-bit / 10 bit / 10bits）
			endCheck := end
			if endCheck < len(scope) && (scope[endCheck] == 's' || scope[endCheck] == 'S') {
				endCheck++
			}
			if endCheck < len(scope) && isASCIIAlphaNum(scope[endCheck]) {
				return true
			}
			// 向左跳过可选分隔符读取数字
			j := start - 1
			for j >= 0 && (scope[j] == ' ' || scope[j] == '.' || scope[j] == '_' || scope[j] == '-') {
				j--
			}
			numEnd := j + 1
			for j >= 0 && scope[j] >= '0' && scope[j] <= '9' {
				j--
			}
			numStart := j + 1
			if numStart < numEnd && (numStart == 0 || !isASCIIAlphaNum(scope[numStart-1])) {
				num := scope[numStart:numEnd]
				if num == "8" || num == "10" || num == "12" || num == "16" {
					if ev.VideoBit == "" {
						ev.VideoBit = num + "bit"
					}
					if num == "10" && start == numEnd {
						has10BitToken = true
					}
				}
			}

		case tkBitExact:
			if hasASCIIWordBoundary(scope, start, end) && ev.VideoBit == "" {
				ev.VideoBit = e.normalized
			}

		case tkFPSHint:
			if ev.FPS != nil {
				return true
			}
			if e.raw == "fps" && end < len(scope) && isASCIIAlphaNum(scope[end]) {
				return true
			}
			j := start - 1
			for j >= 0 && (scope[j] == ' ' || scope[j] == '.' || scope[j] == '_' || scope[j] == '-') {
				j--
			}
			numEnd := j + 1
			for j >= 0 && scope[j] >= '0' && scope[j] <= '9' {
				j--
			}
			numStart := j + 1
			if numEnd-numStart >= 2 && numEnd-numStart <= 3 && (numStart == 0 || !isASCIIAlphaNum(scope[numStart-1])) {
				if v, ok := parseSmallPositiveInt(scope[numStart:numEnd]); ok && v >= 23 && v <= 240 {
					ev.FPS = &v
				}
			}

		case tkFlag:
			if !hasASCIIWordBoundary(scope, start, end) {
				return true
			}
			switch e.normalized {
			case "UHD":
				hasUHD = true
			case "DIY":
				// 排除否定前缀 非DIY / 无DIY
				if !hasNegDIYPrefix(scope, start) {
					hasDIY = true
				}
			case "HYBRID":
				hasHybrid = true
			case "REPACK":
				hasRepack = true
			case "PROPER":
				hasProper = true
			case "WEB":
				hasWEB = true
			case "BD":
				// 独立全大写 BD 仅作为蓝光提示（排除小写普通词与片名内孤立词，要求后续伴随编码或分辨率）
				if isAllASCIIUpper(scope[start:end]) {
					hasBD = true
				}
			}

		case tkPlatform:
			if !hasPlatformBoundary(scope, start, end) {
				return true
			}
			rawTok := scope[start:end]
			if e.exactCase != "" && rawTok != e.exactCase {
				return true
			}
			if e.upperOnly && !isAllASCIIUpper(rawTok) {
				if e.raw == "cr" && firstNonUpperCRPos < 0 && isCRInTechContext(scope, start, end) {
					firstNonUpperCRPos = start
				}
				return true
			}
			// 跳过 DTS-HD MA 中的 MA
			if e.normalized == "MA" && isPrecededByHDToken(scope, start) {
				return true
			}
			if firstPlatformPos < 0 || start < firstPlatformPos {
				firstPlatformPos = start
				firstPlatformVal = e.normalized
			}
		}
		return true
	})

	// 1. 分辨率落位（未命中标准词时仅当含 x/X 才扫描 WxH）
	if firstPixVal != "" {
		ev.ResourcePix = firstPixVal
	} else if ev.ResourcePix == "" && (strings.IndexByte(scope, 'x') >= 0 || strings.IndexByte(scope, 'X') >= 0) {
		if pix := scanWxHResolutionFast(scope); pix != "" {
			ev.ResourcePix = pix
		}
	}

	// 2. 组合规范 ResourceType
	switch {
	case strictCamVal != "":
		ev.ResourceType = strictCamVal
	case hasRemux:
		if hasUHD && hasBluRay {
			ev.ResourceType = "UHD BluRay REMUX"
		} else if hasBluRay {
			ev.ResourceType = "BluRay REMUX"
		} else if hasUHD {
			ev.ResourceType = "UHD REMUX"
		} else {
			ev.ResourceType = "REMUX"
		}
	case ev.ResourceType == "" && hasBluRay:
		if hasDIY && hasUHD {
			ev.ResourceType = "UHD BluRay DIY"
		} else if hasDIY {
			ev.ResourceType = "BluRay DIY"
		} else if hasUHD {
			ev.ResourceType = "UHD BluRay"
		} else {
			ev.ResourceType = "BluRay"
		}
	case ev.ResourceType == "" && hasWEB:
		if ev.VideoEncode != "" || hasAudioHint {
			if isX264OrX265Encode(ev.VideoEncode) {
				ev.ResourceType = "WebRip"
			} else {
				ev.ResourceType = "WEB-DL"
			}
		}
	case ev.ResourceType == "" && hasBD:
		if ev.ResourcePix != "" || ev.VideoEncode != "" || hasAudioHint {
			ev.ResourceType = "BD"
		}
	case ev.ResourceType == "" && ambCamVal != "":
		ev.ResourceType = ambCamVal
	}

	// 3. 组合 VideoEncode（与 bt_pt_10k 对齐：任意已识别编码 + 紧贴 `10bit` token -> `<codec> 10bit`，保留 ev.VideoBit 独立语义）
	if ev.VideoEncode != "" && ev.VideoBit == "10bit" && has10BitToken && !containsFoldASCII(ev.VideoEncode, "10bit") {
		ev.VideoEncode += " 10bit"
	}

	// 4. 规范化特效排序（HDR/HLG/SDR < DV < 3D < HQ）并填充 DynamicRange
	if effectCount > 0 {
		normEffs := normalizeEffects(effects[:effectCount])
		ev.ResourceEffect = strings.Join(normEffs, " ")
		ev.DynamicRange = deriveDynamicRange(normEffs)
	}

	// 5. 组合 Edition
	if hasHybrid || hasRepack || hasProper || (hasUHD && hasBluRay) || hasDIY {
		var edBuf [5]string
		edN := 0
		if hasHybrid {
			edBuf[edN] = "HYBRID"
			edN++
		}
		if hasRepack {
			edBuf[edN] = "REPACK"
			edN++
		}
		if hasProper {
			edBuf[edN] = "PROPER"
			edN++
		}
		if hasUHD && hasBluRay {
			edBuf[edN] = "UHD"
			edN++
		}
		if hasDIY {
			edBuf[edN] = "DIY"
			edN++
		}
		ev.Edition = strings.Join(edBuf[:edN], " ")
	}

	// 6. 音频编码与声道（仅在 DFA 确实命中音轨词时才提取，零误扫！）
	if hasAudioHint && firstAudioPos >= 0 {
		winStart := firstAudioPos - 8
		if winStart < 0 {
			winStart = 0
		}
		// 若前面紧邻 Atmos，将其包含进窗口
		if !parseSimpleAudioFast(scope[firstAudioPos:], ev) {
			if m := reAudioFull.FindStringSubmatch(scope[winStart:]); m != nil {
				rawAudio := strings.TrimSpace(m[1])
				ev.AudioEncode = normalizeAudioString(rawAudio)
				if ch := extractChannelFast(rawAudio); ch != "" {
					ev.AudioChannels = ch
				}
				if containsAtmosASCII(rawAudio) {
					ev.AudioTags = appendUnique(ev.AudioTags, "Atmos")
				}
			}
		}
	} else if hasMultiAudioHint {
		if m := reAudioMultiTrack.FindStringSubmatch(scope); m != nil {
			ev.AudioEncode = m[1]
		}
	}

	// 7. 流媒体平台
	if firstPlatformVal != "" {
		ev.WebSource = firstPlatformVal
	} else if firstNonUpperCRPos >= 0 {
		ev.WebSource = "CR"
	}
}

func isKResolutionToken(raw string) bool {
	switch raw {
	case "4k", "2k", "8k", "４k", "４ｋ", "４Ｋ", "4ｋ", "4Ｋ", "２k", "２ｋ", "２Ｋ", "2ｋ", "2Ｋ", "８k", "８ｋ", "８Ｋ", "8ｋ", "8Ｋ":
		return true
	}
	return false
}

func isFollowedByRemastered(scope string, end int) bool {
	p := end
	for p < len(scope) && (scope[p] == ' ' || scope[p] == '.' || scope[p] == '_' || scope[p] == '-') {
		p++
	}
	if p >= len(scope) {
		return false
	}
	win := scope[p:min(p+12, len(scope))]
	if containsFoldASCII(win, "remast") || containsFoldASCII(win, "restor") {
		return true
	}
	return strings.HasPrefix(win, "修复") || strings.HasPrefix(win, "修復") ||
		strings.HasPrefix(win, "重制") || strings.HasPrefix(win, "重製")
}

func isX264OrX265Encode(vc string) bool {
	return strings.HasPrefix(vc, "x264") || strings.HasPrefix(vc, "x265")
}

func isSubPartOfCompoundDVD(scope string, start, end int) bool {
	if start >= 3 && (scope[start-1] == '-' || scope[start-1] == '_') &&
		asciiLowerByte(scope[start-3]) == 'h' && asciiLowerByte(scope[start-2]) == 'd' {
		return true
	}
	if end+4 <= len(scope) && (scope[end] == '-' || scope[end] == '_') {
		suf := scope[end+1 : end+4]
		if (asciiEqualFold3(suf, 'r', 'i', 'p') || asciiEqualFold3(suf, 's', 'c', 'r')) &&
			(end+4 == len(scope) || !isASCIIAlphaNum(scope[end+4])) {
			return true
		}
	}
	return false
}

func isSubPartOfCompoundCam(scope string, start, end int) bool {
	if start >= 3 && (scope[start-1] == '-' || scope[start-1] == '_') {
		p2 := scope[start-3 : start-1]
		if asciiLowerByte(p2[0]) == 'h' && asciiLowerByte(p2[1]) == 'd' {
			return true
		}
		if asciiLowerByte(p2[0]) == 'b' && asciiLowerByte(p2[1]) == 'd' {
			return true
		}
	}
	if start >= 4 && (scope[start-1] == '-' || scope[start-1] == '_') {
		p3 := scope[start-4 : start-1]
		if asciiEqualFold3(p3, 'w', 'e', 'b') || asciiEqualFold3(p3, 'd', 'v', 'd') {
			return true
		}
	}
	if end+4 <= len(scope) && (scope[end] == '-' || scope[end] == '_') {
		suf := scope[end+1 : end+4]
		if asciiEqualFold3(suf, 'r', 'i', 'p') && (end+4 == len(scope) || !isASCIIAlphaNum(scope[end+4])) {
			return true
		}
	}
	return false
}

func isVideoTSPrefix(scope string, start int) bool {
	if start >= 6 && (scope[start-1] == '_' || scope[start-1] == '-' || scope[start-1] == '.') {
		w := scope[start-6 : start-1]
		if asciiLowerByte(w[0]) == 'v' && asciiLowerByte(w[1]) == 'i' && asciiLowerByte(w[2]) == 'd' &&
			asciiLowerByte(w[3]) == 'e' && asciiLowerByte(w[4]) == 'o' &&
			(start-6 == 0 || !isASCIIAlphaNum(scope[start-7])) {
			return true
		}
	}
	return false
}

func isTSFileExtensionFast(scope string, start, end int) bool {
	if start == 0 || scope[start-1] != '.' || scope[start:end] != "ts" {
		return false
	}
	if end < len(scope) && scope[end] != ' ' && scope[end] != '\t' && scope[end] != ']' && scope[end] != ')' && scope[end] != '|' {
		return false
	}
	// 排除紧跟在 4 位年份后的 `.ts`（如 2024.ts）
	if start >= 5 && scope[start-2] >= '0' && scope[start-2] <= '9' &&
		scope[start-3] >= '0' && scope[start-3] <= '9' &&
		scope[start-4] >= '0' && scope[start-4] <= '9' &&
		scope[start-5] >= '0' && scope[start-5] <= '9' &&
		(start == 5 || !isASCIIAlphaNum(scope[start-6])) {
		return false
	}
	return true
}

type tcBracketKind uint8

const (
	tcBrkOpenSq tcBracketKind = iota + 1
	tcBrkCloseSq
	tcBrkOpenHex
	tcBrkCloseHex
	tcBrkOpenParen
	tcBrkCloseParen
	tcBrkOpenWideParen
	tcBrkCloseWideParen
)

type tcBracketEvent struct {
	pos        int32
	matchClose int32
	kind       tcBracketKind
}

// tcBracketCache 惰性单遍匹配 scope 内 []/【】/()/（）括号区间，将连续 TC 扫描的括号查找从 O(N^2) 降至均摊 O(1)。
type tcBracketCache struct {
	built        bool
	hasSubPair   bool
	hasParenPair bool
	subEvents    []tcBracketEvent
	parenEvents  []tcBracketEvent
	subCursor    int
	parenCursor  int
}

func (bc *tcBracketCache) ensureBuilt(s string) {
	if bc.built {
		return
	}
	bc.built = true
	openSqIdx, openHexIdx := -1, -1
	openParenIdx, openWideParenIdx := -1, -1
	n := len(s)
	for i := 0; i < n; {
		switch s[i] {
		case '[':
			openSqIdx = len(bc.subEvents)
			bc.subEvents = append(bc.subEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkOpenSq})
			i++
		case ']':
			if openSqIdx >= 0 {
				bc.subEvents[openSqIdx].matchClose = int32(i)
				bc.hasSubPair = true
				openSqIdx = -1
			}
			bc.subEvents = append(bc.subEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkCloseSq})
			i++
		case '(':
			openParenIdx = len(bc.parenEvents)
			bc.parenEvents = append(bc.parenEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkOpenParen})
			i++
		case ')':
			if openParenIdx >= 0 {
				bc.parenEvents[openParenIdx].matchClose = int32(i)
				bc.hasParenPair = true
				openParenIdx = -1
			}
			bc.parenEvents = append(bc.parenEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkCloseParen})
			i++
		case 0xE3:
			if i+2 < n && s[i+1] == 0x80 {
				if s[i+2] == 0x90 {
					openHexIdx = len(bc.subEvents)
					bc.subEvents = append(bc.subEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkOpenHex})
					i += 3
					continue
				}
				if s[i+2] == 0x91 {
					if openHexIdx >= 0 {
						bc.subEvents[openHexIdx].matchClose = int32(i)
						bc.hasSubPair = true
						openHexIdx = -1
					}
					bc.subEvents = append(bc.subEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkCloseHex})
					i += 3
					continue
				}
			}
			i++
		case 0xEF:
			if i+2 < n && s[i+1] == 0xBC {
				if s[i+2] == 0x88 {
					openWideParenIdx = len(bc.parenEvents)
					bc.parenEvents = append(bc.parenEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkOpenWideParen})
					i += 3
					continue
				}
				if s[i+2] == 0x89 {
					if openWideParenIdx >= 0 {
						bc.parenEvents[openWideParenIdx].matchClose = int32(i)
						bc.hasParenPair = true
						openWideParenIdx = -1
					}
					bc.parenEvents = append(bc.parenEvents, tcBracketEvent{pos: int32(i), matchClose: -1, kind: tcBrkCloseWideParen})
					i += 3
					continue
				}
			}
			i++
		default:
			i++
		}
	}
}

func queryTCBracketEvents(events []tcBracketEvent, cursor *int, start, end int) bool {
	n := len(events)
	if n == 0 || start <= 0 {
		return false
	}
	s32 := int32(start)
	c := *cursor
	if c >= n {
		c = n - 1
	}
	if c > 0 && events[c].pos >= s32 {
		lo, hi := 0, c
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if events[mid].pos < s32 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		c = lo - 1
		if c < 0 {
			*cursor = 0
			return false
		}
	} else {
		for c+1 < n && events[c+1].pos < s32 {
			c++
		}
	}
	*cursor = c
	ev := events[c]
	if ev.pos >= s32 {
		return false
	}
	return ev.matchClose >= int32(end)
}

func (bc *tcBracketCache) insideAnyBrackets(s string, start, end int) bool {
	bc.ensureBuilt(s)
	if bc.hasSubPair && queryTCBracketEvents(bc.subEvents, &bc.subCursor, start, end) {
		return true
	}
	if !bc.hasParenPair {
		return false
	}
	return queryTCBracketEvents(bc.parenEvents, &bc.parenCursor, start, end)
}

func hasAnyClosingTCBracket(s string) bool {
	return strings.IndexByte(s, ']') >= 0 || strings.IndexByte(s, ')') >= 0 ||
		strings.Contains(s, "】") || strings.Contains(s, "）")
}

func isTraditionalCNSubTCFast(scope string, start, end int) bool {
	return isTraditionalCNSubTCFastCached(scope, start, end, nil, nil)
}

func isTraditionalCNSubTCFastCached(scope string, start, end int, bc **tcBracketCache, brkState *uint8) bool {
	if isSubPartOfCompoundCam(scope, start, end) {
		return false
	}
	// 检查括号上下文 [TC] / 【TC】 / (TC) / （TC）
	if start > 0 && end < len(scope) {
		if (scope[start-1] == '[' && scope[end] == ']') || (scope[start-1] == '(' && scope[end] == ')') {
			return true
		}
		if start >= 3 && end+3 <= len(scope) &&
			((scope[start-3:start] == "【" && scope[end:end+3] == "】") ||
				(scope[start-3:start] == "（" && scope[end:end+3] == "）")) {
			return true
		}
	}
	// 检查是否位于方括号、六角括号或圆括号内部且未夹带枪版词
	if bc != nil {
		if brkState != nil {
			switch *brkState {
			case 1:
				goto checkAdjacent
			case 2:
			default:
				if !hasAnyClosingTCBracket(scope) {
					*brkState = 1
					goto checkAdjacent
				}
				*brkState = 2
			}
		}
		if *bc == nil {
			*bc = &tcBracketCache{}
		}
		if (*bc).insideAnyBrackets(scope, start, end) {
			return true
		}
	} else if hasAnyClosingTCBracket(scope) {
		var localBC tcBracketCache
		if localBC.insideAnyBrackets(scope, start, end) {
			return true
		}
	}
checkAdjacent:
	// 检查常见字幕邻接（CHS&TC, SC/TC, 简繁/TC, TC/SC, TC字幕）
	if start > 0 && (scope[start-1] == '&' || scope[start-1] == '/' || scope[start-1] == '+' || scope[start-1] == '-' || scope[start-1] == '_' || scope[start-1] == ' ') {
		if start >= 4 && containsFoldASCII(scope[max(0, start-5):start-1], "chs") {
			return true
		}
		if start >= 3 && (containsFoldASCII(scope[max(0, start-4):start-1], "cht") || containsFoldASCII(scope[max(0, start-4):start-1], "sc") || containsFoldASCII(scope[max(0, start-4):start-1], "jp")) {
			return true
		}
		if start >= 3 && scope[start-1] != ' ' && scope[start-2] >= 0x80 {
			return true
		}
	}
	if end < len(scope) && (scope[end] == '&' || scope[end] == '/' || scope[end] == '+' || scope[end] == '-' || scope[end] == '_') {
		if containsFoldASCII(scope[end+1:min(len(scope), end+5)], "sc") || containsFoldASCII(scope[end+1:min(len(scope), end+5)], "chs") ||
			containsFoldASCII(scope[end+1:min(len(scope), end+5)], "cht") || containsFoldASCII(scope[end+1:min(len(scope), end+5)], "jp") {
			return true
		}
	}
	return false
}

func looksLikeTitleWordCamFast(scope string, start, end int) bool {
	// 首字母大写非全大写的单词（如 Body.Cam.2020）且前方存在片名单词、后方紧跟年份时属片名而非来源词
	tok := scope[start:end]
	if isAllASCIIUpper(tok) {
		return false
	}
	if start > 0 {
		// 跳过分隔符后紧跟 4 位年份（19xx/20xx）
		p := start
		for p < len(scope) && (scope[p] == '.' || scope[p] == ' ' || scope[p] == '_' || scope[p] == '-') {
			p++
		}
		_ = p
		q := end
		for q < len(scope) && (scope[q] == '.' || scope[q] == ' ' || scope[q] == '_' || scope[q] == '-' || scope[q] == '(') {
			q++
		}
		if q+4 <= len(scope) && isValidArchiveYear4(scope[q:q+4]) && (q+4 == len(scope) || !isASCIIAlphaNum(scope[q+4])) {
			return true
		}
		if q+2 <= len(scope) && (scope[q] == 's' || scope[q] == 'S') && scope[q+1] >= '0' && scope[q+1] <= '9' {
			return true
		}
	}
	return false
}

// isGBFileSizeContext 零分配检测 GB 前方（跳过空格）是否紧邻数字，避免将 "20.68 GB" 误标为 GB 简体字幕。
func isGBFileSizeContext(s string, start int) bool {
	j := start - 1
	for j >= 0 && (s[j] == ' ' || s[j] == '\t') {
		j--
	}
	if j >= 0 && s[j] >= '0' && s[j] <= '9' {
		return true
	}
	// 排除英国国别缩写 `GB` 紧跟在年份与片源之间（如 `2020 GB BluRay`，常见于欧美 0day，但方括号 `[GB]` 或字幕组后的 `GB` 属于中字）
	return false
}

// isNonSubtitleEffectContext 排除剧情或制作说明里的“视觉特效/特效大片/特效镜头/特效制作”，保留“特效字幕/原盘特效/简繁特效”。
func isNonSubtitleEffectContext(s string, start, end int) bool {
	if start >= 6 {
		prev := s[start-6 : start]
		switch prev {
		case "视觉", "視覺", "电脑", "電腦", "特技", "顶级", "頂級", "影视", "影視", "动作", "動作", "光影", "数字", "數字", "后期", "後期":
			return true
		}
	}
	if end+6 <= len(s) {
		next := s[end : end+6]
		switch next {
		case "大片", "镜头", "鏡頭", "制作", "製作", "团队", "團隊", "场景", "場景", "画面", "畫面", "爆棚", "炸裂", "拉满", "震撼":
			return true
		}
	}
	if end+3 <= len(s) {
		next3 := s[end : end+3]
		if next3 == "师" || next3 == "師" || next3 == "奖" || next3 == "獎" {
			return true
		}
	}
	return false
}

func asciiEqualFold3(s string, a, b, c byte) bool {
	return asciiLowerByte(s[0]) == a && asciiLowerByte(s[1]) == b && asciiLowerByte(s[2]) == c
}

func hasNegDIYPrefix(scope string, start int) bool {
	if start >= 3 {
		prev := scope[start-3 : start]
		if prev == "非" || prev == "无" || prev == "無" {
			return true
		}
	}
	return false
}

func isCRInTechContext(scope string, start, end int) bool {
	if start > 0 && end < len(scope) {
		if (scope[start-1] == '[' && scope[end] == ']') ||
			(start >= 3 && end+3 <= len(scope) && scope[start-3:start] == "【" && scope[end:end+3] == "】") {
			return true
		}
	}
	isTechSep := func(b byte) bool {
		return b == '.' || b == '_' || b == '-' || b == ' ' || b == '[' || b == ']' || b == '(' || b == ')'
	}
	hasStrongTechInSlice := func(sub string) bool {
		matched := false
		fastTechAC.Walk(sub, func(s, e, id int) bool {
			ent := fastTechEntries[id]
			switch ent.kind {
			case tkResolution, tkSource, tkVideoCodec, tkBitExact, tkDynamic:
				if hasASCIIWordBoundary(sub, s, e) {
					matched = true
					return false
				}
			case tkAudioCodec:
				if (s == 0 || !isASCIIAlphaNum(sub[s-1])) && (e == len(sub) || !isASCIILetter(sub[e])) {
					matched = true
					return false
				}
			}
			return true
		})
		return matched
	}
	// 向前跳过分隔符，截取紧邻的前一个技术词（支持连字符组合如 WEB-DL）
	j := start - 1
	for j >= 0 && isTechSep(scope[j]) {
		j--
	}
	if j >= 0 {
		tokEnd := j + 1
		for j >= 0 && !isTechSep(scope[j]) {
			j--
		}
		tokStart := j + 1
		k := tokStart - 1
		for k >= 0 && scope[k] == '-' {
			k--
			for k >= 0 && !isTechSep(scope[k]) {
				k--
			}
			tokStart = k + 1
			k = tokStart - 1
		}
		if tokEnd > tokStart && hasStrongTechInSlice(scope[tokStart:tokEnd]) {
			return true
		}
		// 兼容带点号声道小数尾段（如 DDP5.1.cr / AAC2.0.cr / AC3.5.1.cr）：
		// 若紧邻前词为单数字声道小数且其前为 '.'，继续跨越 '.' 向前检查强音频技术词。
		if tokEnd-tokStart == 1 && scope[tokStart] >= '0' && scope[tokStart] <= '9' && tokStart > 0 && scope[tokStart-1] == '.' {
			m := tokStart - 2
			for m >= 0 && !isTechSep(scope[m]) {
				m--
			}
			prevStart := m + 1
			if tokStart-1 > prevStart && hasStrongTechInSlice(scope[prevStart:tokStart-1]) {
				return true
			}
			if (tokStart-1)-prevStart == 1 && scope[prevStart] >= '0' && scope[prevStart] <= '9' && prevStart > 0 && scope[prevStart-1] == '.' {
				n := prevStart - 2
				for n >= 0 && !isTechSep(scope[n]) {
					n--
				}
				prev2Start := n + 1
				if prevStart-1 > prev2Start && hasStrongTechInSlice(scope[prev2Start:prevStart-1]) {
					return true
				}
			}
		}
	}
	// 向后跳过分隔符，截取紧邻的后一个技术词（支持连字符组合如 WEB-DL）
	p := end
	for p < len(scope) && isTechSep(scope[p]) {
		p++
	}
	if p < len(scope) {
		tokStart := p
		for p < len(scope) && (scope[p] == '-' || !isTechSep(scope[p])) {
			p++
		}
		for p > tokStart && scope[p-1] == '-' {
			p--
		}
		if p > tokStart && hasStrongTechInSlice(scope[tokStart:p]) {
			return true
		}
	}
	return false
}

func isAllASCIIUpper(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			return false
		}
	}
	return true
}

func hasPlatformBoundary(s string, start, end int) bool {
	// 与 extractWebSource 的分隔符一致（非 - 边界需保留 B-Global/AT-X/U-NEXT 里的连字符）
	if start > 0 {
		c := s[start-1]
		if isASCIIAlphaNum(c) || c == '-' || c == '+' {
			return false
		}
	}
	if end < len(s) {
		c := s[end]
		if isASCIIAlphaNum(c) || c == '-' || c == '+' {
			return false
		}
	}
	return true
}

func isPrecededByHDToken(scope string, start int) bool {
	j := start - 1
	for j >= 0 && (scope[j] == ' ' || scope[j] == '.' || scope[j] == '_' || scope[j] == '-') {
		j--
	}
	if j < 1 {
		return false
	}
	// 检查是否以 HD 或 DTS 结尾
	c1 := asciiLowerByte(scope[j-1])
	c2 := asciiLowerByte(scope[j])
	if c1 == 'h' && c2 == 'd' {
		return true
	}
	if j >= 2 && asciiLowerByte(scope[j-2]) == 'd' && c1 == 't' && c2 == 's' {
		return true
	}
	return false
}

// parseSimpleAudioFast 对最常见的 AAC/DDP/DDPA/DD+/DD/AC3/EAC3/FLAC/ALAC/LPCM/PCM/OPUS/MP2/AV3A/AVSA
// （+ 可选单/多声道 1.0/2.0/5.1/7.1 或空格声道 5 1 / 2 0 / 7 1 或多轨 x2/x3 + 可选 Atmos）
// 执行零正则纯字节提取；若遇到复杂的 TrueHD / DTS-HD 则返回 false 交由窗口正则兜底。
func parseSimpleAudioFast(tail string, ev *dialectEvidence) bool {
	if len(tail) < 2 {
		return false
	}
	c0 := asciiLowerByte(tail[0])
	// TrueHD / DTS 含多变体（Atmos TrueHD7.1 / DTS-HD MA / DTS:X / DTSHDMA），交给局部小窗口正则保证 100% 精准
	if c0 == 't' || (c0 == 'd' && len(tail) >= 3 && asciiLowerByte(tail[1]) == 't') {
		return false
	}
	var codec string
	var pos int
	var implicitAtmos bool
	switch {
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'f' && asciiLowerByte(tail[1]) == 'l' && asciiLowerByte(tail[2]) == 'a' && asciiLowerByte(tail[3]) == 'c':
		codec, pos = "FLAC", 4
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'a' && asciiLowerByte(tail[1]) == 'l' && asciiLowerByte(tail[2]) == 'a' && asciiLowerByte(tail[3]) == 'c':
		codec, pos = "ALAC", 4
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'l' && asciiLowerByte(tail[1]) == 'p' && asciiLowerByte(tail[2]) == 'c' && asciiLowerByte(tail[3]) == 'm':
		codec, pos = "LPCM", 4
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'o' && asciiLowerByte(tail[1]) == 'p' && asciiLowerByte(tail[2]) == 'u' && asciiLowerByte(tail[3]) == 's':
		codec, pos = "OPUS", 4
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'e' && asciiLowerByte(tail[1]) == 'a' && asciiLowerByte(tail[2]) == 'c' && tail[3] == '3':
		codec, pos = "EAC3", 4
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'd' && asciiLowerByte(tail[1]) == 'd' && asciiLowerByte(tail[2]) == 'p' && asciiLowerByte(tail[3]) == 'a':
		codec, pos, implicitAtmos = "DDP", 4, true
	case len(tail) >= 4 && asciiLowerByte(tail[0]) == 'a' && asciiLowerByte(tail[1]) == 'v' && (tail[2] == '3' || asciiLowerByte(tail[2]) == 's') && asciiLowerByte(tail[3]) == 'a':
		if tail[2] == '3' {
			codec = "AV3A"
		} else {
			codec = "AVSA"
		}
		pos = 4
	case len(tail) >= 3 && asciiLowerByte(tail[0]) == 'a' && asciiLowerByte(tail[1]) == 'a' && asciiLowerByte(tail[2]) == 'c':
		codec, pos = "AAC", 3
	case len(tail) >= 3 && asciiLowerByte(tail[0]) == 'a' && asciiLowerByte(tail[1]) == 'c' && tail[2] == '3':
		codec, pos = "AC3", 3
	case len(tail) >= 3 && asciiLowerByte(tail[0]) == 'd' && asciiLowerByte(tail[1]) == 'd' && asciiLowerByte(tail[2]) == 'p':
		codec, pos = "DDP", 3
	case len(tail) >= 3 && asciiLowerByte(tail[0]) == 'd' && asciiLowerByte(tail[1]) == 'd' && tail[2] == '+':
		codec, pos = "DD+", 3
	case len(tail) >= 3 && asciiLowerByte(tail[0]) == 'p' && asciiLowerByte(tail[1]) == 'c' && asciiLowerByte(tail[2]) == 'm':
		codec, pos = "PCM", 3
	case len(tail) >= 3 && asciiLowerByte(tail[0]) == 'm' && asciiLowerByte(tail[1]) == 'p' && tail[2] == '2':
		codec, pos = "MP2", 3
	case len(tail) >= 2 && asciiLowerByte(tail[0]) == 'd' && asciiLowerByte(tail[1]) == 'd':
		codec, pos = "DD", 2
	default:
		return false
	}

	// 支持紧贴多轨乘号（如 AACx2 / FLACx3 / AC3x2）
	if pos+1 < len(tail) && (tail[pos] == 'x' || tail[pos] == 'X') && tail[pos+1] >= '1' && tail[pos+1] <= '9' &&
		(pos+2 == len(tail) || !isASCIIAlphaNum(tail[pos+2])) {
		ev.AudioEncode = codec + "x" + tail[pos+1:pos+2]
		return true
	}
	if pos < len(tail) && isASCIILetter(tail[pos]) {
		return false
	}

	// 读取可选前置 Atmos（如 DDP.Atmos.5.1）
	hasAtmos := implicitAtmos
	p := pos
	for p < len(tail) && (tail[p] == ' ' || tail[p] == '.' || tail[p] == '_' || tail[p] == '-') {
		p++
	}
	if p > pos && p+5 <= len(tail) &&
		asciiLowerByte(tail[p]) == 'a' && asciiLowerByte(tail[p+1]) == 't' &&
		asciiLowerByte(tail[p+2]) == 'm' && asciiLowerByte(tail[p+3]) == 'o' &&
		asciiLowerByte(tail[p+4]) == 's' &&
		(p+5 == len(tail) || !isASCIIAlphaNum(tail[p+5])) {
		hasAtmos = true
		p += 5
		for p < len(tail) && (tail[p] == ' ' || tail[p] == '.' || tail[p] == '_' || tail[p] == '-') {
			p++
		}
	}

	// 读取可选声道 [12567].[01] 或空格分隔 [12567] [01]（如 DDP5 1 / DDP2 0 / PCM 2 0 / FLAC1.0）
	ch := ""
	if p+2 < len(tail) && (tail[p] == '1' || tail[p] == '2' || tail[p] == '5' || tail[p] == '6' || tail[p] == '7') &&
		(tail[p+1] == '.' || tail[p+1] == ' ') && (tail[p+2] == '0' || tail[p+2] == '1') &&
		(p+3 == len(tail) || !isASCIIAlphaNum(tail[p+3])) {
		if tail[p+1] == '.' {
			ch = tail[p : p+3]
		} else {
			ch = string([]byte{tail[p], '.', tail[p+2]})
		}
		p += 3
	} else {
		// 若后面没有有效声道，回退 p 到 pos 并要求 pos 处是词边界
		if !hasAtmos && pos < len(tail) && isASCIIAlphaNum(tail[pos]) {
			return false
		}
		if !hasAtmos {
			p = pos
		}
	}

	// 读取可选后缀 Atmos（含 DDP5.1 Atmos / DDP5.1-Atmos / DD+5.1.Atmos）
	if !hasAtmos {
		q := p
		for q < len(tail) && (tail[q] == ' ' || tail[q] == '.' || tail[q] == '_' || tail[q] == '-') {
			q++
		}
		if q > p && q+5 <= len(tail) &&
			asciiLowerByte(tail[q]) == 'a' && asciiLowerByte(tail[q+1]) == 't' &&
			asciiLowerByte(tail[q+2]) == 'm' && asciiLowerByte(tail[q+3]) == 'o' &&
			asciiLowerByte(tail[q+4]) == 's' &&
			(q+5 == len(tail) || !isASCIIAlphaNum(tail[q+5])) {
			hasAtmos = true
		}
	}

	// 组装标准音频串
	switch {
	case ch != "" && hasAtmos:
		ev.AudioEncode = codec + " " + ch + " Atmos"
	case ch != "":
		ev.AudioEncode = codec + " " + ch
	case hasAtmos:
		ev.AudioEncode = codec + " Atmos"
	default:
		ev.AudioEncode = codec
	}
	if ch != "" {
		ev.AudioChannels = ch
	}
	if hasAtmos {
		ev.AudioTags = appendUnique(ev.AudioTags, "Atmos")
	}
	return true
}

func extractChannelFast(s string) string {
	for i := 0; i+2 < len(s); i++ {
		if (s[i] == '1' || s[i] == '2' || s[i] == '5' || s[i] == '6' || s[i] == '7') &&
			(s[i+1] == '.' || s[i+1] == ' ') && (s[i+2] == '0' || s[i+2] == '1') &&
			(i+3 == len(s) || !isASCIIAlphaNum(s[i+3])) {
			if s[i+1] == '.' {
				return s[i : i+3]
			}
			return string([]byte{s[i], '.', s[i+2]})
		}
	}
	return ""
}

// isMPEGTSContext 排除 MPEG2-TS / MPEG-TS / M2-TS 流封装标记，防止误判为 Telesync (TS) 枪版。
func isMPEGTSContext(s string, start int) bool {
	j := start - 1
	for j >= 0 && (s[j] == '-' || s[j] == '_' || s[j] == '.' || s[j] == ' ') {
		j--
	}
	if j < 1 {
		return false
	}
	// 检查前方是否以 mpeg2 / mpeg / m2 结尾
	winStart := j - 5
	if winStart < 0 {
		winStart = 0
	}
	prefix := s[winStart : j+1]
	return containsFoldASCII(prefix, "mpeg") || (len(prefix) >= 2 && asciiLowerByte(prefix[len(prefix)-2]) == 'm' && prefix[len(prefix)-1] == '2')
}

func containsAtmosASCII(s string) bool {
	for i := 0; i+4 < len(s); i++ {
		if asciiLowerByte(s[i]) == 'a' && asciiLowerByte(s[i+1]) == 't' &&
			asciiLowerByte(s[i+2]) == 'm' && asciiLowerByte(s[i+3]) == 'o' &&
			asciiLowerByte(s[i+4]) == 's' {
			return true
		}
	}
	return false
}

func scanWxHResolutionFast(s string) string {
	for i := 3; i+3 < len(s); i++ {
		if s[i] != 'x' && s[i] != 'X' {
			continue
		}
		// 向前读 3~4 位宽
		l := i - 1
		for l >= 0 && s[l] >= '0' && s[l] <= '9' {
			l--
		}
		wStart := l + 1
		wLen := i - wStart
		if wLen < 3 || wLen > 4 || (wStart > 0 && s[wStart-1] >= '0' && s[wStart-1] <= '9') {
			continue
		}
		// 向后读 3~4 位高
		r := i + 1
		for r < len(s) && s[r] >= '0' && s[r] <= '9' {
			r++
		}
		hLen := r - (i + 1)
		if hLen < 3 || hLen > 4 {
			continue
		}
		if h, ok := parseSmallPositiveInt(s[i+1 : r]); ok {
			switch {
			case h >= 2100:
				return "2160p"
			case h >= 1000:
				return "1080p"
			case h >= 700:
				return "720p"
			case h >= 480:
				return "480p"
			}
		}
	}
	return ""
}

// =========================================================================
// 零正则纯字节快路径扫描器（归档目录 / 季目录 / SxxExx / CRC / 文件大小 / 剧场版 / 显式 TMDB ID）
// =========================================================================

func parseSmallPositiveInt(s string) (int, bool) {
	if len(s) == 0 || len(s) > 9 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// parseArchiveDirFast 零正则匹配标准归档目录 `Title (YYYY)`（年份范围 1890..2039）。
func parseArchiveDirFast(s string) (title, year string, ok bool) {
	s = strings.TrimSpace(s)
	n := len(s)
	if n < 7 || s[n-1] != ')' || s[n-6] != '(' {
		return "", "", false
	}
	y := s[n-5 : n-1]
	if !isValidArchiveYear4(y) {
		return "", "", false
	}
	t := strings.TrimSpace(s[:n-6])
	if t == "" {
		return "", "", false
	}
	return t, y, true
}

func isValidArchiveYear4(y string) bool {
	if len(y) != 4 {
		return false
	}
	if y[2] < '0' || y[2] > '9' || y[3] < '0' || y[3] > '9' {
		return false
	}
	switch y[0] {
	case '1':
		return y[1] == '9' || (y[1] == '8' && y[2] == '9')
	case '2':
		return y[1] == '0' && y[2] <= '3'
	default:
		return false
	}
}

// parseSeasonDirFast 零正则匹配 `Season 01` / `Season_1` / `Season 5 (2026)` / `S01` / `S05 (2026)` / `Specials` / `SPs`。
func parseSeasonDirFast(s string) (season int, ok bool) {
	s = strings.TrimSpace(s)
	n := len(s)
	if n < 2 || n > 28 {
		return 0, false
	}
	// 零正则剥离尾部年份括号后缀，例如 `Season 5 (2026)` / `Season 05（2026）` / `S05 [2026]`
	if stripped, trimmed := stripTrailingSeasonDirYear(s); trimmed {
		s = stripped
		n = len(s)
	}
	if n < 2 || n > 14 {
		return 0, false
	}
	if strings.EqualFold(s, "Specials") || strings.EqualFold(s, "SPs") {
		return 0, true
	}
	if s[0] != 'S' && s[0] != 's' {
		return 0, false
	}
	// S01 / S12
	if n <= 5 && s[1] >= '0' && s[1] <= '9' {
		if v, valid := parseSmallPositiveInt(s[1:]); valid {
			return v, true
		}
		return 0, false
	}
	// Season[\s._\-]*(\d{1,4})
	if n >= 7 &&
		asciiLowerByte(s[1]) == 'e' && asciiLowerByte(s[2]) == 'a' &&
		asciiLowerByte(s[3]) == 's' && asciiLowerByte(s[4]) == 'o' &&
		asciiLowerByte(s[5]) == 'n' {
		p := 6
		for p < n && (s[p] == ' ' || s[p] == '.' || s[p] == '_' || s[p] == '-') {
			p++
		}
		if p < n && n-p <= 4 {
			if v, valid := parseSmallPositiveInt(s[p:]); valid {
				return v, true
			}
		}
	}
	return 0, false
}

// stripTrailingSeasonDirYear 零正则剥离季目录尾部的 `(2026)` / `[2026]` / `（2026）` 年份括注。
func stripTrailingSeasonDirYear(s string) (string, bool) {
	n := len(s)
	var openIdx int
	switch {
	case n >= 7 && s[n-1] == ')' && s[n-6] == '(' && isValidArchiveYear4(s[n-5:n-1]):
		openIdx = n - 6
	case n >= 7 && s[n-1] == ']' && s[n-6] == '[' && isValidArchiveYear4(s[n-5:n-1]):
		openIdx = n - 6
	case n >= 11 && strings.HasSuffix(s, "）") && strings.HasPrefix(s[n-10:n-3], "（") && isValidArchiveYear4(s[n-7:n-3]):
		openIdx = n - 10
	default:
		return s, false
	}
	cut := openIdx
	for cut > 0 && (s[cut-1] == ' ' || s[cut-1] == '.' || s[cut-1] == '_' || s[cut-1] == '-') {
		cut--
	}
	if cut == 0 {
		return s, false
	}
	return s[:cut], true
}

// isHex8Fast 零正则校验 8 位 CRC32 十六进制且非纯数字。
func isHex8Fast(s string) bool {
	if len(s) != 8 {
		return false
	}
	hasAlpha := false
	for i := 0; i < 8; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasAlpha = true
		default:
			return false
		}
	}
	return hasAlpha
}

// isFileSizeFast 零正则校验 `[967.44 MB]` / `[1.2GB]` / `[500MiB]`。
func isFileSizeFast(s string) bool {
	n := len(s)
	if n < 3 || n > 16 {
		return false
	}
	if s[n-1] != 'B' && s[n-1] != 'b' {
		return false
	}
	if s[0] < '0' || s[0] > '9' {
		return false
	}
	uIdx := n - 2
	if uIdx >= 1 && (s[uIdx] == 'i' || s[uIdx] == 'I') {
		uIdx--
	}
	if uIdx < 1 {
		return false
	}
	switch asciiLowerByte(s[uIdx]) {
	case 'k', 'm', 'g', 't':
	default:
		return false
	}
	numEnd := uIdx
	for numEnd > 0 && s[numEnd-1] == ' ' {
		numEnd--
	}
	if numEnd == 0 {
		return false
	}
	dots := 0
	for i := 0; i < numEnd; i++ {
		if s[i] == '.' || s[i] == ',' {
			dots++
			if dots > 1 || i == 0 || i == numEnd-1 {
				return false
			}
		} else if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPixNumericFast(s string) bool {
	switch s {
	case "4320", "2160", "1440", "1080", "720", "576", "480":
		return true
	default:
		return false
	}
}

func isBDMVStreamFileFast(s string) bool {
	if len(s) != 5 {
		return false
	}
	for i := 0; i < 5; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isAnimeMovieTagFast 零正则校验 `MOVIE` / `MOVIE Fin` / `剧场版` / `劇場版`（严格边界对齐 reAnimeMovieTag）。
func isAnimeMovieTagFast(s string) bool {
	if strings.Contains(s, "剧场版") || strings.Contains(s, "劇場版") {
		return reAnimeMovieTag.MatchString(s)
	}
	// 快速纯字节扫描 movie（不区分大小写）
	n := len(s)
	for i := 0; i+4 < n; i++ {
		if asciiLowerByte(s[i]) == 'm' && asciiLowerByte(s[i+1]) == 'o' &&
			asciiLowerByte(s[i+2]) == 'v' && asciiLowerByte(s[i+3]) == 'i' &&
			asciiLowerByte(s[i+4]) == 'e' {
			if isMovieTagLeftBoundary(s, i) {
				after := i + 5
				if isMovieTagRightBoundary(s, after) {
					return true
				}
				// 检查 "MOVIE Fin"
				p := after
				for p < n && s[p] == ' ' {
					p++
				}
				if p > after && p+3 <= n &&
					asciiLowerByte(s[p]) == 'f' && asciiLowerByte(s[p+1]) == 'i' && asciiLowerByte(s[p+2]) == 'n' &&
					isMovieTagRightBoundary(s, p+3) {
					return true
				}
			}
		}
	}
	return false
}

func isMovieTagLeftBoundary(s string, pos int) bool {
	if pos == 0 {
		return true
	}
	b := s[pos-1]
	if b == ' ' || b == '\t' || b == '[' || b == '(' {
		return true
	}
	if pos >= 3 {
		prev := s[pos-3 : pos]
		if prev == "【" || prev == "（" {
			return true
		}
	}
	return false
}

func isMovieTagRightBoundary(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	b := s[pos]
	if b == ' ' || b == '\t' || b == ']' || b == ')' {
		return true
	}
	if pos+3 <= len(s) {
		nxt := s[pos : pos+3]
		if nxt == "】" || nxt == "）" {
			return true
		}
	}
	return false
}

// sxxExxFastMatch 记录纯字节扫描命中的 SxxEyy / SxxEyy-Ezz 结果。
type sxxExxFastMatch struct {
	Start     int // S 字母本身在原串的字节起始位置
	End       int // 匹配结束的字节位置（不含）
	SVal      int
	E1Val     int
	E2Val     int
	HasE2     bool
	S2Val     int
	HasS2     bool
	IsDecimal bool
}

// findSxxExxFast 零正则线性扫描首个 `S\d{1,4}[\s._\-]?EP?\d{1,4}`（及可选 `-EP?\d{1,4}` 区间），
// 严格对齐 reSxxExxRange 语义（含 S01S01E02 去重及小数集判断）。
func findSxxExxFast(s string) (sxxExxFastMatch, bool) {
	n := len(s)
	for i := 0; i+3 < n; i++ {
		if s[i] != 'S' && s[i] != 's' {
			continue
		}
		if i > 0 && isASCIIAlphaNum(s[i-1]) {
			continue
		}
		// 解析 S(\d{1,4})
		p := i + 1
		sStart := p
		for p < n && p-sStart < 4 && s[p] >= '0' && s[p] <= '9' {
			p++
		}
		if p == sStart {
			continue
		}
		// 兼容重复前缀 S01S01E02
		if p < n && (s[p] == 'S' || s[p] == 's') {
			p2 := p + 1
			s2Start := p2
			for p2 < n && p2-s2Start < 4 && s[p2] >= '0' && s[p2] <= '9' {
				p2++
			}
			if p2 > s2Start {
				sStart = s2Start
				p = p2
			}
		}
		sEnd := p
		// 可选分隔符（支持 `S01E01` / `S01.E01` / `S01 . E01` / `S01 - E01`）
		sepStart := p
		for p < n && p-sepStart < 4 && (s[p] == ' ' || s[p] == '.' || s[p] == '_' || s[p] == '-') {
			p++
		}
		// 必须是 E 或 EP
		if p >= n || (s[p] != 'E' && s[p] != 'e') {
			continue
		}
		p++
		if p < n && (s[p] == 'P' || s[p] == 'p') {
			p++
		}
		e1Start := p
		for p < n && p-e1Start < 4 && s[p] >= '0' && s[p] <= '9' {
			p++
		}
		if p == e1Start {
			continue
		}
		// E1 后面不能紧跟数字（否则超 4 位）
		if p < n && s[p] >= '0' && s[p] <= '9' {
			continue
		}
		e1End := p
		sVal, _ := parseSmallPositiveInt(s[sStart:sEnd])
		e1Val, _ := parseSmallPositiveInt(s[e1Start:e1End])

		res := sxxExxFastMatch{
			Start: i,
			End:   e1End,
			SVal:  sVal,
			E1Val: e1Val,
		}
		// 检查小数集（E01.5）
		if isDecimalEpisodeTail(s[e1End:]) {
			res.IsDecimal = true
			return res, true
		}

		// 检查可选区间 -E02 / ~EP12 / -S01E12
		q := e1End
		for q < n && s[q] == ' ' {
			q++
		}
		sepFound := false
		if q < n && (s[q] == '-' || s[q] == '~' || s[q] == '+') {
			q++
			sepFound = true
		} else if q+3 <= n {
			tri := s[q : q+3]
			if tri == "～" || tri == "–" || tri == "—" {
				q += 3
				sepFound = true
			}
		}
		if sepFound {
			for q < n && s[q] == ' ' {
				q++
			}
			// 可选 S\d{1,4}[\s._\-]?（跨季区间终点，如 S01E11-S02E02）
			hasS2R, s2R := false, 0
			if q < n && (s[q] == 'S' || s[q] == 's') {
				qs := q + 1
				for qs < n && qs-(q+1) < 4 && s[qs] >= '0' && s[qs] <= '9' {
					qs++
				}
				if qs > q+1 {
					if v, ok := parseSmallPositiveInt(s[q+1 : qs]); ok {
						hasS2R, s2R = true, v
					}
					q = qs
					if q < n && (s[q] == ' ' || s[q] == '.' || s[q] == '_' || s[q] == '-') {
						q++
					}
				}
			}
			explicitE := false
			if q < n && (s[q] == 'E' || s[q] == 'e') {
				explicitE = true
				q++
				if q < n && (s[q] == 'P' || s[q] == 'p') {
					q++
				}
			}
			if explicitE || (q < n && s[q] >= '0' && s[q] <= '9') {
				e2Start := q
				for q < n && q-e2Start < 4 && s[q] >= '0' && s[q] <= '9' {
					q++
				}
				if q > e2Start && (q == n || s[q] < '0' || s[q] > '9') {
					// 若省略了 E 前缀（如 S01E01-12），严格拦截小数/分辨率/年份/技术后缀（如 S01E01-1080p / S01E01-2026 / S01E01-10bit）
					bareValid := true
					if !explicitE {
						if q < n {
							nxt := s[q]
							// 仅拦截小数集（如 .5 / .12 后非数字/非分辨率），允许点分隔符如 S01E01-12.1080p / S01E01-12.2024
							if nxt == '.' && q+1 < n && s[q+1] >= '1' && s[q+1] <= '9' {
								if q+2 == n || s[q+2] < '0' || s[q+2] > '9' {
									bareValid = false
								}
							}
							if (nxt >= 'A' && nxt <= 'Z') || (nxt >= 'a' && nxt <= 'z') {
								bareValid = false
							}
						}
					}
					if bareValid {
						rawE2 := s[e2Start:q]
						if e2Val, ok := parseSmallPositiveInt(rawE2); ok {
							if explicitE || (e2Val >= res.E1Val && e2Val <= 999 && !(e2Val >= 1900 && e2Val <= 2099) && !isPixNumericFast(rawE2)) {
								res.E2Val = e2Val
								res.HasE2 = true
								if hasS2R && s2R > res.SVal {
									res.S2Val, res.HasS2 = s2R, true
								}
								res.End = q
							}
						}
					}
				}
			}
		}
		return res, true
	}
	return sxxExxFastMatch{}, false
}

// extractSimpleTMDBAnchorFast 零正则极速剥离标准归档目录里的 `{tmdb-12345}` / `[tmdbid=12345]`，
// 仅当文本含其他复杂锚点（`{[` / `douban` / `bangumi` / `anilist`）时才回退完整正则路径。
func extractSimpleTMDBAnchorFast(text string) (cleaned string, anchor ExplicitAnchor, handled bool) {
	if !explicitAnchorHintAC.ContainsAny(text) {
		return text, anchor, true
	}
	// 如果含复杂锚点语法，交回完整 ExtractExplicitAnchor
	if strings.Contains(text, "{[") ||
		containsFoldASCII(text, "douban") ||
		containsFoldASCII(text, "bangumi") ||
		containsFoldASCII(text, "anilist") {
		return "", anchor, false
	}
	// 扫 `{tmdb-123}` / `{tmdbid=123}` / `[tmdbid=123]` / `[tmdb-123]` / `(tmdb-123)`
	idx := indexFoldASCII(text, "tmdb")
	if idx <= 0 {
		return "", anchor, false
	}
	openB := text[idx-1]
	var closeB byte
	switch openB {
	case '{':
		closeB = '}'
	case '[':
		closeB = ']'
	case '(':
		closeB = ')'
	default:
		return "", anchor, false
	}
	p := idx + 4
	if p+2 <= len(text) && asciiLowerByte(text[p]) == 'i' && asciiLowerByte(text[p+1]) == 'd' {
		p += 2
	}
	if p >= len(text) || (text[p] != '-' && text[p] != '=') {
		return "", anchor, false
	}
	p++
	for p < len(text) && text[p] == ' ' {
		p++
	}
	numStart := p
	for p < len(text) && text[p] >= '0' && text[p] <= '9' {
		p++
	}
	numEnd := p
	for p < len(text) && text[p] == ' ' {
		p++
	}
	if numStart == numEnd || p >= len(text) || text[p] != closeB {
		return "", anchor, false
	}
	// 确认剩余串中没有第二个 tmdb 标记
	rest := text[p+1:]
	if containsFoldASCII(rest, "tmdb") {
		return "", anchor, false
	}
	id, ok := parsePositiveID(text[numStart:numEnd])
	if !ok {
		return "", anchor, false
	}
	v := id
	anchor.TMDBID = &v
	anchor.MediaSource = "themoviedb"
	anchor.MediaID = strconv.Itoa(id)
	left := strings.TrimSpace(text[:idx-1])
	right := strings.TrimSpace(rest)
	switch {
	case left != "" && right != "":
		cleaned = left + " " + right
	case left != "":
		cleaned = left
	default:
		cleaned = right
	}
	return cleaned, anchor, true
}

func indexFoldASCII(s, needleLower string) int {
	nLen := len(needleLower)
	if nLen == 0 || len(s) < nLen {
		return -1
	}
	first := needleLower[0]
	for i := 0; i <= len(s)-nLen; i++ {
		if asciiLowerByte(s[i]) != first {
			continue
		}
		match := true
		for j := 1; j < nLen; j++ {
			if asciiLowerByte(s[i+j]) != needleLower[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func containsFoldASCII(s, needleLower string) bool {
	return indexFoldASCII(s, needleLower) >= 0
}

// hasSpecialTagHint 极速判断字符串是否可能包含 SP/OVA/OAD/OAV/NCOP/NCED。
var specialTagHintAC = newACAutomaton(buildHintPatterns([]string{
	"sp", "ova", "oad", "oav", "ncop", "nced",
}), true)

// isValidBracketSeasonTotalEpisode 校验方括号「季集_总集」（如 `[12_60]` / `[01_25]`）双数字合法性，
// 严格排除 0 集、倒序对（`[60_12]`/`[1080_60]`/`[1920_1080]`）、年份对（`[2024_2025]`）与像素分辨率值。
func isValidBracketSeasonTotalEpisode(rawE1, rawE2 string) (int, bool) {
	e1, ok1 := parseSmallPositiveInt(rawE1)
	e2, ok2 := parseSmallPositiveInt(rawE2)
	if !ok1 || !ok2 {
		return 0, false
	}
	if e1 <= 0 || e1 >= 1900 || e2 <= e1 || e2 >= 1900 {
		return 0, false
	}
	if isPixNumericFast(rawE1) || isPixNumericFast(rawE2) {
		return 0, false
	}
	if e1 == 1280 || e2 == 1280 {
		return 0, false
	}
	return e1, true
}

// isValidBracketFractionEpisode 校验括号内分数集号（如 `(12/60)`、`[12/60]`、`[01/24]`、`[12/12]`）双数字合法性，
// 严格排除 0 集、倒序对（`60/12`、`16/9`、`1080/60`、`1920/1080`）、年份（>=1900）、分辨率与 `1/1`。
func isValidBracketFractionEpisode(rawE1, rawE2 string) (int, bool) {
	e1, ok1 := parseSmallPositiveInt(rawE1)
	e2, ok2 := parseSmallPositiveInt(rawE2)
	if !ok1 || !ok2 {
		return 0, false
	}
	if e1 <= 0 || e1 >= 1900 || e2 < 2 || e2 >= 1900 || e1 > e2 {
		return 0, false
	}
	if isPixNumericFast(rawE1) || isPixNumericFast(rawE2) {
		return 0, false
	}
	if e1 == 1280 || e2 == 1280 {
		return 0, false
	}
	return e1, true
}

// parseBracketFractionEpisodeInner 零分配解析括号内 `12/60`、`01/24`、`12/60v2`、`12/60 Fin`、`12 / 60` 等分数集号，
// 返回当前集号 `e1`。
func parseBracketFractionEpisodeInner(inner string) (int, bool) {
	inner = strings.TrimSpace(inner)
	n := len(inner)
	if n < 3 || n > 28 || inner[0] < '0' || inner[0] > '9' {
		return 0, false
	}
	p := 0
	for p < n && inner[p] >= '0' && inner[p] <= '9' {
		p++
	}
	if p == 0 || p > 4 || p >= n {
		return 0, false
	}
	rawE1 := inner[:p]
	for p < n && (inner[p] == ' ' || inner[p] == '\t') {
		p++
	}
	if p >= n || inner[p] != '/' {
		return 0, false
	}
	p++
	for p < n && (inner[p] == ' ' || inner[p] == '\t') {
		p++
	}
	e2Start := p
	for p < n && inner[p] >= '0' && inner[p] <= '9' {
		p++
	}
	if p == e2Start || p-e2Start > 4 {
		return 0, false
	}
	rawE2 := inner[e2Start:p]
	rest := inner[p:]
	if len(rest) >= 2 && (rest[0] == 'v' || rest[0] == 'V') && rest[1] >= '0' && rest[1] <= '9' {
		vEnd := 2
		for vEnd < len(rest) && vEnd <= 3 && rest[vEnd] >= '0' && rest[vEnd] <= '9' {
			vEnd++
		}
		rest = rest[vEnd:]
	}
	tail := strings.TrimSpace(strings.TrimLeft(rest, " \t._-"))
	if tail != "" && !strings.EqualFold(tail, "fin") && !strings.EqualFold(tail, "end") && tail != "完结" && tail != "完結" {
		return 0, false
	}
	return isValidBracketFractionEpisode(rawE1, rawE2)
}

// findBracketFractionEpisodeFast 零堆分配在串中定位首个合法括号分数集号（如 `(12/60)`、`[12/60]`、`（12/60）`、`【12/60】`）。
func findBracketFractionEpisodeFast(s string) (start, end, ep int, ok bool) {
	if strings.IndexByte(s, '/') < 0 {
		return 0, 0, 0, false
	}
	n := len(s)
	for pos := 0; pos < n; {
		rel := strings.IndexByte(s[pos:], '/')
		if rel < 0 {
			break
		}
		slashIdx := pos + rel
		pos = slashIdx + 1

		// 向左跳过空格与数字，定位紧邻开括号 `(`/`[`/`（`/`【`
		l := slashIdx - 1
		for l >= 0 && (s[l] == ' ' || s[l] == '\t') {
			l--
		}
		dEnd := l + 1
		for l >= 0 && s[l] >= '0' && s[l] <= '9' {
			l--
		}
		if dEnd-(l+1) == 0 || dEnd-(l+1) > 4 {
			continue
		}
		for l >= 0 && (s[l] == ' ' || s[l] == '\t') {
			l--
		}
		if l < 0 {
			continue
		}
		var openRune rune
		var openStart, innerStart int
		switch s[l] {
		case '(', '[':
			openRune = rune(s[l])
			openStart = l
			innerStart = l + 1
		default:
			if l >= 2 && s[l-2:l+1] == "（" {
				openRune = '（'
				openStart = l - 2
				innerStart = l + 1
			} else if l >= 2 && s[l-2:l+1] == "【" {
				openRune = '【'
				openStart = l - 2
				innerStart = l + 1
			} else {
				continue
			}
		}
		wantClose, hasClose := matchingCloseBracket(openRune)
		if !hasClose {
			continue
		}
		altClose, hasAlt := altMatchingCloseBracket(openRune)

		// 向右在有限窗口（<=28 字节）内查找匹配闭括号
		limit := innerStart + 32
		if limit > n {
			limit = n
		}
		closeStart, closeEnd := -1, -1
		for r := slashIdx + 1; r < limit; {
			if s[r] < 0x80 {
				ch := rune(s[r])
				if ch == wantClose || (hasAlt && ch == altClose) {
					closeStart = r
					closeEnd = r + 1
					break
				}
				r++
				continue
			}
			// 全角闭括号固定 3 字节 `）` / `】`
			if r+3 <= limit {
				seg := s[r : r+3]
				if (wantClose == '）' && seg == "）") || (wantClose == '】' && seg == "】") ||
					(hasAlt && ((altClose == '）' && seg == "）") || (altClose == '】' && seg == "】"))) {
					closeStart = r
					closeEnd = r + 3
					break
				}
			}
			r++
		}
		if closeStart <= innerStart {
			continue
		}
		if e1, valid := parseBracketFractionEpisodeInner(s[innerStart:closeStart]); valid {
			return openStart, closeEnd, e1, true
		}
	}
	return 0, 0, 0, false
}

// parseAnimeBracketEpisodeFast 零正则极速解析最常见的 `[01]` / `[01v2]` / `[12_60]` / `[12_60v2]` / `[01-12]` / `[01-12Fin]` / `[EP05]` / `[TV 08]`，
// 覆盖 90%+ Anime 括号集号节点；复杂格式交由原正则回退。
func parseAnimeBracketEpisodeFast(inner string, ev *dialectEvidence) (matched bool, handled bool) {
	inner = strings.TrimSpace(inner)
	n := len(inner)
	if n == 0 || n > 28 {
		return false, false
	}
	// 快速排除常见非集号技术/字幕括号（纯字母开头且非 E/T/S/总/總/第）
	c0 := inner[0]
	if c0 < '0' || c0 > '9' {
		// 支持 `[E01 合集]` / `[EP01 合集]` / `[E01-E12]`
		if c0 == 'E' || c0 == 'e' {
			q := 1
			if q < n && (inner[q] == 'P' || inner[q] == 'p') {
				q++
			}
			dStart := q
			for q < n && q-dStart < 4 && inner[q] >= '0' && inner[q] <= '9' {
				q++
			}
			if q > dStart && (q == n || inner[q] < '0' || inner[q] > '9') {
				tail := strings.TrimSpace(inner[q:])
				if tail == "合集" || tail == "全集" || tail == "" {
					if e1, ok := parseSmallPositiveInt(inner[dStart:q]); ok && e1 >= 0 && e1 < 1900 && !isPixNumericFast(inner[dStart:q]) {
						if ev.BeginEpisode == nil {
							ev.BeginEpisode = &e1
							ev.TotalEpisode = 1
						}
						return true, true
					}
				}
			}
		}
		if c0 != 'E' && c0 != 'e' && c0 != 'T' && c0 != 't' && c0 < 0x80 {
			return false, true
		}
		return false, false
	}
	// 纯数字开头：可能是 `01` / `01v2` / `08.5` / `01-12` / `01-12Fin` / `1080p` / `10bit` / `60fps`
	p := 0
	for p < n && inner[p] >= '0' && inner[p] <= '9' {
		p++
	}
	// 若纯 1~4 位数字（如 `01` / `1551`）
	if p == n {
		if p <= 4 {
			e1, _ := parseSmallPositiveInt(inner)
			if e1 >= 0 && e1 < 1900 && !isPixNumericFast(inner) {
				if ev.BeginEpisode == nil {
					ev.BeginEpisode = &e1
					ev.TotalEpisode = 1
				}
				return true, true
			}
		}
		return false, true
	}
	// 排除 `1080p` / `10bit` / `60fps` / `2024年...`
	nxt := inner[p]
	if nxt == 'p' || nxt == 'P' || nxt == 'i' || nxt == 'I' || nxt == 'b' || nxt == 'B' || nxt == 'f' || nxt == 'F' || nxt == 'k' || nxt == 'K' || nxt == 'x' || nxt == 'X' {
		return false, true
	}
	// `01v2`
	if (nxt == 'v' || nxt == 'V') && p <= 4 && p+1 < n && n-(p+1) <= 2 && isAllASCIIDigits(inner[p+1:]) {
		e1, _ := parseSmallPositiveInt(inner[:p])
		if e1 >= 0 && e1 < 1900 && !isPixNumericFast(inner[:p]) {
			if ev.BeginEpisode == nil {
				ev.BeginEpisode = &e1
				ev.TotalEpisode = 1
			}
			return true, true
		}
		return false, true
	}
	// `08.5` 小数集
	if nxt == '.' && p <= 4 && p+1 < n && n-(p+1) <= 2 && inner[p+1] >= '1' && inner[p+1] <= '9' && isAllASCIIDigits(inner[p+1:]) {
		ev.HasDecimalEpisode = true
		return true, true
	}
	// `01_Fin` / `01-Fin` / `01_END` / `01 Fin` 单集完结标记
	if (nxt == '_' || nxt == ' ' || nxt == '-') && p <= 4 {
		tail := strings.TrimSpace(strings.TrimLeft(inner[p:], " \t._-"))
		if strings.EqualFold(tail, "fin") || strings.EqualFold(tail, "end") || tail == "完结" || tail == "完結" {
			e1, _ := parseSmallPositiveInt(inner[:p])
			if e1 >= 0 && e1 < 1900 && !isPixNumericFast(inner[:p]) {
				if ev.BeginEpisode == nil {
					ev.BeginEpisode = &e1
					ev.TotalEpisode = 1
				}
				return true, true
			}
		}
	}
	// `12_60` / `12_60v2` / `12_60_Fin`：方括号「季集_总集」格式，取前者为单集集号
	if nxt == '_' && p <= 4 {
		q := p + 1
		e2Start := q
		for q < n && inner[q] >= '0' && inner[q] <= '9' {
			q++
		}
		if q > e2Start && q-e2Start <= 4 {
			rest := inner[q:]
			if len(rest) >= 2 && (rest[0] == 'v' || rest[0] == 'V') && rest[1] >= '0' && rest[1] <= '9' {
				vEnd := 2
				for vEnd < len(rest) && vEnd <= 2 && rest[vEnd] >= '0' && rest[vEnd] <= '9' {
					vEnd++
				}
				rest = rest[vEnd:]
			}
			tail := strings.TrimSpace(strings.TrimLeft(rest, " \t._-"))
			if tail == "" || strings.EqualFold(tail, "fin") || strings.EqualFold(tail, "end") || tail == "完结" || tail == "完結" {
				if e1, ok := isValidBracketSeasonTotalEpisode(inner[:p], inner[e2Start:q]); ok {
					if ev.BeginEpisode == nil {
						ev.BeginEpisode = &e1
						ev.TotalEpisode = 1
					}
					return true, true
				}
				return false, true
			}
		}
	}
	// `12/60` / `12/60v2` / `12/60 Fin` / `12 / 60`：括号「当前集/总集」格式，取前者为单集集号
	if (nxt == '/' || nxt == ' ' || nxt == '\t') && p <= 4 && strings.IndexByte(inner[p:], '/') >= 0 {
		if e1, ok := parseBracketFractionEpisodeInner(inner); ok {
			if ev.BeginEpisode == nil {
				ev.BeginEpisode = &e1
				ev.TotalEpisode = 1
			}
			return true, true
		}
		return false, true
	}
	// `01-12` 或 `01-12Fin` / `01-12_Fin` / `01-12End`
	if (nxt == '-' || nxt == '~') && p <= 4 {
		q := p + 1
		e2Start := q
		for q < n && inner[q] >= '0' && inner[q] <= '9' {
			q++
		}
		if q > e2Start && q-e2Start <= 4 {
			tail := strings.TrimSpace(strings.TrimLeft(inner[q:], " \t._-"))
			if tail == "" || strings.EqualFold(tail, "fin") || strings.EqualFold(tail, "end") || tail == "完结" || tail == "完結" || tail == "合集" || tail == "全集" {
				e1, _ := parseSmallPositiveInt(inner[:p])
				e2, _ := parseSmallPositiveInt(inner[e2Start:q])
				if e1 < e2 && !(e1 >= 1900 && e2 <= 2155) {
					if ev.BeginEpisode == nil {
						ev.BeginEpisode = &e1
						ev.EndEpisode = &e2
						ev.TotalEpisode = e2 - e1 + 1
					}
					return true, true
				}
			}
		}
	}
	return false, false
}
