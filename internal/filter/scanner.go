package filter

import (
	"regexp"
	"strings"
)

// 单遍 ASCII 词元与 UTF-8 标志位图（用于合并扫描 L1/L2/L3 与 DV 判别的全部高频词元，
// 替代 40+ 次重复 hasBoundedTokenFold / containsFold 与绝大多数常规正则状态机）。
const (
	ft4K uint64 = 1 << iota
	ft1080P
	ft720P
	ft480P
	ftBluRay
	ftRemux
	ftPureWebDL
	ftWebRip
	ftWebWord
	ftBDRipAll
	ftHDTV
	ftDVD
	ftBDEncode
	ftBDDisc
	ftBDGuard
	ftCAMStrict
	ftTS
	ftHighSrc
	ftH265
	ftHEVCOnly
	ftH264
	ftAV1
	ftDV
	ftDolbyWord
	ftHybrid
	ftHDR10Plus
	ftHDR10
	ftHDR
	ftHDRPlus
	ftHDRVivid
	ftVivid
	ftHLG
	ftEDR
	ftSDR
	ftUHD
	ftCompFull
	ftDIY
	ft3D
	ftAtmos
	ftDDPA
	ftTrueHD
	ftFLAC
	ftDTSPrefix
	ftGB
	ftCNSubASCII
	ftP8Hint
	ftP7Hint
	ftP5Hint
	ftHQ
	ftHighAudioHint
	ftCompleteHint
	ft60FPS
	ftMa10pHint
	ftHasNegZH
	ftHasNonASCII
	ftHasCNSubZH
	ftHasCNSubExactZH
	ftHasDolbyZH
	ftSingleLayerZH
	ftDualLayerZH
	ftHasFX
	ftHasMandarin
	ftHasCantonese
	ftHasNoRepost
)

// 扩展词元位图（配合主 64 位图单遍同步提取，用于 ISO / 音轨 / 剧集季号 / 原盘完整标识精准判定）。
const (
	ftExtISO uint64 = 1 << iota
	ftExtDiscAudio        // 原盘无损/原生音轨：TrueHD / DTS-HD / DTS:X / LPCM / PCM / Atmos
	ftExtStrictLossyAudio // BD-ROM 不支持的重编码有损音轨：AAC / OPUS（无原盘无损音轨时任意分辨率一律排除原盘）
	ftExtCompatLossyAudio // 商业 1080p 原盘允许但 4K UHD 重编码常见的有损音轨：DDP / DD+ / EAC3 / E-AC-3 / DDPA
	ftExtAC3Audio         // AC3 / AC-3 / DD5.1 / DD2.0
	ftExtVC1MPEG2         // VC-1 / VC1 / MPEG-2 / MPEG2 / MVC（3D 蓝光原盘）
	ftExtSeasonTag        // 剧集季号（S01 / S02 / S01E01 / Season）
	ftExtCompleteDisc     // 明确邻接蓝光的完整原盘词组（COMPLETE.BLURAY / COMPLETE.UHD / FULL.BLURAY 等）
	ftExtCAMAmb           // 模糊抢先/片名/多义词（CAM / TC 非字幕上下文 / SCR / Screener / Workprint）
	ftExtDVDDisc          // DVD 原盘（DVD / DVD5 / DVD9 / VIDEO_TS）
	ftExtDVDRip           // DVD 压制（DVDRip / DVD-Rip / DVD_Rip / VCD / SVCD）
	ftExtHDDVD            // HDDVD / HD-DVD / HD_DVD
	ftExtTVRip            // TVRip / TV-Rip / TV_Rip / HDTVRip / PDTV / DSR / SATRip / DVBRip
	ftExtHDRip            // HDRip / HD-Rip / HD_Rip
	ftExtVP9              // VP9
	ftExt1440P            // 1440p / 1440i / 2560x1440
	ftExt540P             // 540p / 540i
	ftExt360P             // 360p / 360i
	ftExtOtherCodec       // Xvid / DivX / AVS2 / AVS3 / x266 / VVC
	ftExtFinOrFull        // 词元 FIN / FULL（须配合剧集且非单集/非原盘上下文才触发全集合集）
	ftExtEpisodeTag       // 剧集单集标记（S01E01）
	ftExtEpRangeTag       // 剧集多集范围后缀（S01E01-E12 / S01E01-12）
)

// isExplicitBDDisc 判断位图是否包含明确蓝光原盘介质标识（BDMV/BD25/BD50/BD66/BD100 或 BluRay+ISO）。
// 严格排除孤立 ISO（如 DVD.ISO 缺少 ftBluRay 时绝不误判为蓝光原盘）与 MiniBD 重编码。
func isExplicitBDDisc(bits, ext uint64) bool {
	return (bits&ftBDDisc) != 0 || ((bits&ftBluRay) != 0 && (ext&ftExtISO) != 0)
}

func scanCodecPairBits(tok, tok2 string) uint64 {
	if len(tok) != 1 {
		return 0
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'h':
		if equalsLowerASCII(tok2, "265") {
			return ftH265 | ftHEVCOnly
		}
		if equalsLowerASCII(tok2, "264") {
			return ftH264
		}
	case 'x':
		if equalsLowerASCII(tok2, "265") {
			return ftH265 | ftBDEncode
		}
		if equalsLowerASCII(tok2, "264") {
			return ftH264 | ftBDEncode
		}
	}
	return 0
}

func scanDVCodecVerBits(tok, tok2 string) uint64 {
	if len(tok) == 4 && toLowerASCIIByte(tok[0]) == 'd' && (equalsLowerASCII(tok, "dvhe") || equalsLowerASCII(tok, "dvh1")) {
		if equalsLowerASCII(tok2, "08") {
			return ftP8Hint
		}
		if equalsLowerASCII(tok2, "07") {
			return ftP7Hint
		}
		if equalsLowerASCII(tok2, "05") {
			return ftP5Hint
		}
	}
	return 0
}

func isSeasonCodeToken(tok string) bool {
	ok, _ := parseSeasonCodeToken(tok)
	return ok
}

func parseSeasonCodeToken(tok string) (isSeason bool, hasEpisode bool) {
	tLen := len(tok)
	if tLen < 2 || tLen > 8 {
		return false, false
	}
	if tok[0] != 's' && tok[0] != 'S' {
		return false, false
	}
	// 匹配 S1 / S01 / S12 / S01E01 / S01E10 等剧集季号词元
	idx := 1
	digits := 0
	for idx < tLen && tok[idx] >= '0' && tok[idx] <= '9' {
		idx++
		digits++
	}
	if digits < 1 || digits > 2 {
		return false, false
	}
	if idx == tLen {
		return true, false
	}
	if tok[idx] != 'e' && tok[idx] != 'E' {
		return false, false
	}
	idx++
	eDigits := 0
	for idx < tLen && tok[idx] >= '0' && tok[idx] <= '9' {
		idx++
		eDigits++
	}
	if eDigits >= 1 && idx == tLen {
		return true, true
	}
	return false, false
}

func hasEpisodeRangeSuffix(s string, end int) bool {
	if end >= len(s) || (s[end] != '-' && s[end] != '~') {
		return false
	}
	p := end + 1
	if p < len(s) && (s[p] == 'e' || s[p] == 'E') {
		p++
	}
	return p < len(s) && s[p] >= '0' && s[p] <= '9'
}

func isCompleteDiscNeighborToken(tok string) bool {
	if tok == "" {
		return false
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'b':
		return equalsLowerASCII(tok, "bluray") || equalsLowerASCII(tok, "blu") ||
			equalsLowerASCII(tok, "bd") || equalsLowerASCII(tok, "bdmv")
	case 'i':
		return equalsLowerASCII(tok, "iso")
	case 'm':
		return equalsLowerASCII(tok, "mbluray")
	case 'r':
		return equalsLowerASCII(tok, "ray")
	case 'u':
		return equalsLowerASCII(tok, "uhd") || equalsLowerASCII(tok, "ultrahd")
	default:
		return false
	}
}

// isCompleteDiscContext 检查 COMPLETE/FULL 左右紧邻（单分隔符）是否存在 BluRay/UHD/BDMV/ISO 等原盘词，
// 用于精准区分 COMPLETE.BLURAY / COMPLETE.UHD.BLURAY 与剧集整季 S01.COMPLETE。
func isCompleteDiscContext(s string, start, end int) bool {
	// 检查右侧邻词（COMPLETE.BLURAY / COMPLETE.UHD / FULL.BLURAY）
	if end < len(s) {
		j := end
		for j < len(s) && (s[j] == ' ' || s[j] == '.' || s[j] == '_' || s[j] == '-') {
			j++
		}
		if j < len(s) && isASCIIAlphaNumFilter(s[j]) {
			k := j + 1
			for k < len(s) && isASCIIAlphaNumFilter(s[k]) {
				k++
			}
			if isCompleteDiscNeighborToken(s[j:k]) {
				return true
			}
		}
	}
	// 检查左侧邻词（BLURAY.COMPLETE / Blu-ray.FULL）
	if start > 0 {
		j := start - 1
		for j >= 0 && (s[j] == ' ' || s[j] == '.' || s[j] == '_' || s[j] == '-') {
			j--
		}
		if j >= 0 && isASCIIAlphaNumFilter(s[j]) {
			k := j
			for k > 0 && isASCIIAlphaNumFilter(s[k-1]) {
				k--
			}
			if isCompleteDiscNeighborToken(s[k : j+1]) {
				return true
			}
		}
	}
	return false
}

// isBDEncodeToken 判断独立词元 encode 是否作为重编码标签出现，
// 严格排除媒体信息字段标签（如 "Video encode: H264" / "Audio encode:" / "Encode: AVC"）。
func isBDEncodeToken(s string, start, end int) bool {
	// 1. 右侧跳过空白后紧跟 ASCII ':' 或中文冒号 '：'（0xEF 0xBC 0x9A）视为键名而非压制标签
	j := end
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j < len(s) {
		if s[j] == ':' {
			return false
		}
		if s[j] == 0xEF && j+2 < len(s) && s[j+1] == 0xBC && s[j+2] == 0x9A {
			return false
		}
	}
	// 2. 左侧紧邻 video / audio / sub / subtitle 时属于字段描述（如 "Video encode H264"）
	p := start - 1
	for p >= 0 && (s[p] == ' ' || s[p] == '\t' || s[p] == '.' || s[p] == '_' || s[p] == '-' || s[p] == '/') {
		p--
	}
	if p >= 0 && isASCIIAlphaNumFilter(s[p]) {
		ps := p
		for ps > 0 && isASCIIAlphaNumFilter(s[ps-1]) {
			ps--
		}
		prev := s[ps : p+1]
		if equalsLowerASCII(prev, "video") || equalsLowerASCII(prev, "audio") ||
			equalsLowerASCII(prev, "sub") || equalsLowerASCII(prev, "subtitle") {
			return false
		}
	}
	return true
}

func toLowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func equalsLowerASCII(s string, lit string) bool {
	if len(s) != len(lit) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if toLowerASCIIByte(s[i]) != lit[i] {
			return false
		}
	}
	return true
}

func hasPrefixLowerASCII(s string, lit string) bool {
	if len(s) < len(lit) {
		return false
	}
	for i := 0; i < len(lit); i++ {
		if toLowerASCIIByte(s[i]) != lit[i] {
			return false
		}
	}
	return true
}

func isASCIIAlphaFilter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// scanCombinedTokens 在单遍线性字节扫描中同步提取全部定界 ASCII 词元与 UTF-8 语言/否定线索，零堆分配。
func scanCombinedTokens(s string) uint64 {
	bits, _ := scanTokensExt(s)
	return bits
}

// scanTokensExt 在单遍线性字节扫描中同步提取主 64 位特征位图与扩展位图，零堆分配。
func scanTokensExt(s string) (uint64, uint64) {
	var (
		bits     uint64
		ext      uint64
		bc       *filterBracketCache
		brkState uint8 // 0: 未检查, 1: 无闭合括号(O(1)零分配), 2: 已建索引
	)
	n := len(s)
	i := 0
	for i < n {
		b := s[i]
		if b >= 0x80 {
			bits |= ftHasNonASCII
			// 同步检测中文否定字、中文字符提示、杜比/单层/双层/中字精确短语/粤/国/特/禁转线索（严格按 UTF-8 首字节长度步进）
			if b >= 0xE0 && b <= 0xEF && i+2 < n {
				b1, b2 := s[i+1], s[i+2]
				switch b {
				case 0xE4:
					// 中(E4B8AD) / 不(E4B88D)
					if b1 == 0xB8 && b2 == 0xAD {
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xAD && s[i+5] == 0x97 {
							bits |= ftHasCNSubExactZH // 中字(E4B8AD E5AD97)
						} else if i+5 < n && s[i+3] == 0xE6 && s[i+4] == 0x96 && s[i+5] == 0x87 {
							bits |= ftHasCNSubExactZH // 中文(E4B8AD E69687)
						}
					} else if b1 == 0xB8 && b2 == 0x8D {
						bits |= ftHasNegZH // 不(用于 不是/不含/不包含/不包括)
					}
				case 0xE5:
					// 国(E59BBD) 國(E59C8B) 内(E58685) 內(E585A7) 双(E58F8C) 单(E58D95) 單(E596AE)
					switch {
					case b1 == 0x9B && b2 == 0xBD:
						bits |= ftHasMandarin // 国语/国配不再自动充当中字（Owner 拍板）
					case b1 == 0x9C && b2 == 0x8B:
						bits |= ftHasMandarin // 國語/國配不再自动充当中字
					case b1 == 0x86 && b2 == 0x85:
						bits |= ftHasCNSubZH
					case b1 == 0x85 && b2 == 0xA7:
						bits |= ftHasCNSubZH
					case b1 == 0x8F && b2 == 0x8C:
						bits |= ftHasCNSubZH
						// 双层(E58F8C E5B182)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0x82 {
							bits |= ftDualLayerZH
						}
					case b1 == 0x8D && b2 == 0x95:
						// 单层(E58D95 E5B182)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0x82 {
							bits |= ftSingleLayerZH
						}
					case b1 == 0x96 && b2 == 0xAE:
						// 單層(E596AE E5B1A4)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0xA4 {
							bits |= ftSingleLayerZH
						}
					}
				case 0xE6:
					// 否定首字: 无(E697A0) 没(E6B2A1) 沒(E6B292) 未(E69CAA)
					if (b1 == 0x97 && b2 == 0xA0) || (b1 == 0xB2 && (b2 == 0xA1 || b2 == 0x92)) || (b1 == 0x9C && b2 == 0xAA) {
						bits |= ftHasNegZH
					} else if b1 == 0x9D && b2 == 0x9C {
						bits |= ftHasDolbyZH // 杜(E69D9C)
					} else if (b1 == 0xB1 && b2 == 0x89) || (b1 == 0xBC && b2 == 0xA2) {
						bits |= ftHasCNSubZH // 汉 / 漢
					}
				case 0xE7:
					// 無(E784A1) 缺(E7BCBA)
					if (b1 == 0x84 && b2 == 0xA1) || (b1 == 0xBC && b2 == 0xBA) {
						bits |= ftHasNegZH
					}
					// 生肉(E7949F E88289)
					if b1 == 0x94 && b2 == 0x9F && i+5 < n && s[i+3] == 0xE8 && s[i+4] == 0x82 && s[i+5] == 0x89 {
						bits |= ftHasNegZH
					}
					// 简(E7AE80) 簡(E7B0A1) 繁(E7B981) 特(E789B9) 禁(E7A681) 粤(E7B2A4) 粵(E7B2B5)
					switch {
					case b1 == 0xAE && b2 == 0x80:
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE4 && s[i+4] == 0xBD && s[i+5] == 0x93 {
							bits |= ftHasCNSubExactZH // 简体(E7AE80 E4BD93)
						} else if i+5 < n && s[i+3] == 0xE7 && s[i+4] == 0xB9 && s[i+5] == 0x81 {
							bits |= ftHasCNSubExactZH // 简繁(E7AE80 E7B981)
						}
					case b1 == 0xB0 && b2 == 0xA1:
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE9 && s[i+4] == 0xAB && s[i+5] == 0x94 {
							bits |= ftHasCNSubExactZH // 簡體(E7B0A1 E9AB94)
						} else if i+5 < n && s[i+3] == 0xE7 && s[i+4] == 0xB9 && s[i+5] == 0x81 {
							bits |= ftHasCNSubExactZH // 簡繁(E7B0A1 E7B981)
						}
					case b1 == 0xB9 && b2 == 0x81:
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE9 && s[i+4] == 0xAB && s[i+5] == 0x94 {
							bits |= ftHasCNSubExactZH // 繁體(E7B981 E9AB94)
						} else if i+5 < n && s[i+3] == 0xE4 && s[i+4] == 0xBD && s[i+5] == 0x93 {
							bits |= ftHasCNSubExactZH // 繁体(E7B981 E4BD93)
						}
					case b1 == 0x89 && b2 == 0xB9:
						bits |= ftHasFX
					case b1 == 0xA6 && b2 == 0x81:
						bits |= ftHasNoRepost
						// 排除高频「禁转 / 禁轉」，其余「禁」触发否定预检
						if !(i+5 < n && s[i+3] == 0xE8 && s[i+4] == 0xBD && (s[i+5] == 0xAC || s[i+5] == 0x89)) {
							bits |= ftHasNegZH
						}
					case (b1 == 0xB2 && b2 == 0xA4) || (b1 == 0xB2 && b2 == 0xB5):
						bits |= ftHasCantonese
					}
				case 0xE9:
					// 非(E99D9E) 雙(E99B99) 限(E99990)
					if b1 == 0x9D && b2 == 0x9E {
						bits |= ftHasNegZH
					} else if b1 == 0x99 && b2 == 0x90 {
						bits |= ftHasNoRepost // 限转 / 限轉线索
					} else if b1 == 0x9B && b2 == 0x99 {
						bits |= ftHasCNSubZH // 雙(E99B99)
						// 雙層(E99B99 E5B1A4)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0xA4 {
							bits |= ftDualLayerZH
						}
					}
				case 0xE8:
					// 菁(E88F81) 触发菁彩HDR检测
					if b1 == 0x8F && b2 == 0x81 {
						bits |= ftVivid
					}
				}
				i += 3
				continue
			}
			if b >= 0xC2 && b <= 0xDF && i+1 < n {
				i += 2
			} else if b >= 0xF0 && b <= 0xF4 && i+3 < n {
				i += 4
			} else {
				i++
			}
			continue
		}

		if !isASCIIAlphaNumFilter(b) {
			i++
			continue
		}

		start := i
		i++
		for i < n && isASCIIAlphaNumFilter(s[i]) {
			i++
		}
		end := i
		tok := s[start:end]
		tLen := end - start

		// 仅识别真实 P5 / DVP5 / DoViP5 / DolbyP5，严禁 EP5 / SP5 / MP5 / DDP5 误置 ftP5Hint
		if tLen >= 2 {
			switch {
			case equalsLowerASCII(tok, "p5"):
				bits |= ftP5Hint
			case tLen == 4 && equalsLowerASCII(tok, "dvp5"):
				bits |= ftP5Hint
			case tLen == 6 && equalsLowerASCII(tok, "dovip5"):
				bits |= ftP5Hint
			case tLen == 7 && equalsLowerASCII(tok, "dolbyp5"):
				bits |= ftP5Hint
			}
		}

		// 检查常见前导拼接分隔符（'-', '.', '+', '_'）构成的复合词元
		if end < n {
			sep := s[end]
			switch sep {
			case '+':
				afterPlusEnd := end + 1
				rightDelim := afterPlusEnd >= n || !isASCIIAlphaNumFilter(s[afterPlusEnd])
				if rightDelim {
					if equalsLowerASCII(tok, "hdr10") {
						bits |= ftHDR10Plus | ftHDR
					} else if equalsLowerASCII(tok, "hdr") {
						bits |= ftHDRPlus | ftHDR
					} else if equalsLowerASCII(tok, "dd") {
						bits |= ftHighAudioHint
						ext |= ftExtCompatLossyAudio
					}
				} else if equalsLowerASCII(tok, "bl") && hasPrefixLowerASCII(s[afterPlusEnd:], "el") {
					bits |= ftP7Hint
				} else if equalsLowerASCII(tok, "dd") {
					bits |= ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				}
			case ':':
				if end+1 < n && equalsLowerASCII(tok, "dts") && (s[end+1] == 'x' || s[end+1] == 'X') {
					bits |= ftDTSPrefix | ftHighAudioHint
					ext |= ftExtDiscAudio
				}
			case '-':
				if end+1 < n && isASCIIAlphaNumFilter(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNumFilter(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					compoundConsumed := false
					if cb := scanCodecPairBits(tok, tok2); cb != 0 {
						bits |= cb
						compoundConsumed = true
					}
					if dvB := scanDVCodecVerBits(tok, tok2); dvB != 0 {
						bits |= dvB
						compoundConsumed = true
					}
					switch toLowerASCIIByte(tok[0]) {
					case 'a':
						if equalsLowerASCII(tok, "ac") && equalsLowerASCII(tok2, "3") {
							ext |= ftExtAC3Audio
							compoundConsumed = true
						}
					case 'w':
						if equalsLowerASCII(tok, "web") {
							if equalsLowerASCII(tok2, "dl") {
								bits |= ftPureWebDL | ftHighSrc
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "rip") {
								bits |= ftWebRip | ftHighSrc
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "scr") {
								bits |= ftCAMStrict
								compoundConsumed = true
							}
						}
					case 'b':
						if equalsLowerASCII(tok, "blu") && equalsLowerASCII(tok2, "ray") {
							bits |= ftBluRay | ftBDGuard | ftHighSrc
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "bd") {
							switch {
							case equalsLowerASCII(tok2, "rip"):
								bits |= ftBDRipAll | ftBDEncode | ftHighSrc
								compoundConsumed = true
							case equalsLowerASCII(tok2, "25") || equalsLowerASCII(tok2, "50"):
								bits |= ftBDDisc
								compoundConsumed = true
							case equalsLowerASCII(tok2, "66") || equalsLowerASCII(tok2, "100"):
								bits |= ftBDDisc | ftBDGuard
								compoundConsumed = true
							case equalsLowerASCII(tok2, "scr"):
								bits |= ftCAMStrict
								compoundConsumed = true
							}
						} else if equalsLowerASCII(tok, "br") && equalsLowerASCII(tok2, "rip") {
							bits |= ftBDRipAll | ftBDEncode | ftHighSrc
							compoundConsumed = true
						}
					case 'c':
						if equalsLowerASCII(tok, "cam") && equalsLowerASCII(tok2, "rip") {
							bits |= ftCAMStrict
							compoundConsumed = true
						}
					case 'd':
						if equalsLowerASCII(tok, "dts") {
							bits |= ftDTSPrefix | ftHighAudioHint
							if hasPrefixLowerASCII(tok2, "hd") || equalsLowerASCII(tok2, "x") {
								ext |= ftExtDiscAudio
							}
						} else if equalsLowerASCII(tok, "dvd") {
							if equalsLowerASCII(tok2, "rip") {
								bits |= ftDVD
								ext |= ftExtDVDRip
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "scr") {
								bits |= ftCAMStrict
								compoundConsumed = true
							}
						}
					case 'e':
						if equalsLowerASCII(tok, "e") && equalsLowerASCII(tok2, "ac") {
							bits |= ftHighAudioHint
							ext |= ftExtCompatLossyAudio
						}
					case 'h':
						if equalsLowerASCII(tok, "hd") {
							switch {
							case equalsLowerASCII(tok2, "cam") || equalsLowerASCII(tok2, "ts") || equalsLowerASCII(tok2, "tc"):
								bits |= ftCAMStrict
								compoundConsumed = true
							case equalsLowerASCII(tok2, "dvd"):
								ext |= ftExtHDDVD
								compoundConsumed = true
							case equalsLowerASCII(tok2, "rip"):
								ext |= ftExtHDRip
								compoundConsumed = true
							}
						} else if equalsLowerASCII(tok, "hdtv") && equalsLowerASCII(tok2, "rip") {
							ext |= ftExtTVRip
							compoundConsumed = true
						}
					case 'm':
						if equalsLowerASCII(tok, "mpeg") && equalsLowerASCII(tok2, "2") {
							bits |= ftHighSrc
							ext |= ftExtVC1MPEG2
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "mini") && equalsLowerASCII(tok2, "bd") {
							bits |= ftBDRipAll | ftBDEncode
							compoundConsumed = true
						}
					case 't':
						if (equalsLowerASCII(tok, "ts") || equalsLowerASCII(tok, "tc")) && equalsLowerASCII(tok2, "rip") {
							bits |= ftCAMStrict
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "tv") && equalsLowerASCII(tok2, "rip") {
							ext |= ftExtTVRip
							compoundConsumed = true
						}
					case 'v':
						if equalsLowerASCII(tok, "vc") && equalsLowerASCII(tok2, "1") {
							ext |= ftExtVC1MPEG2
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "video") && equalsLowerASCII(tok2, "ts") {
							bits |= ftDVD
							ext |= ftExtDVDDisc
							compoundConsumed = true
						}
					case 'z':
						if equalsLowerASCII(tok, "zh") && (equalsLowerASCII(tok2, "cn") || equalsLowerASCII(tok2, "tw") || equalsLowerASCII(tok2, "hans") || equalsLowerASCII(tok2, "hant")) {
							bits |= ftCNSubASCII
							compoundConsumed = true
						}
					}
					if compoundConsumed {
						i = e2
						continue
					}
				}
			case '.':
				if end+1 < n && isASCIIAlphaNumFilter(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNumFilter(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					compoundConsumed := false
					if cb := scanCodecPairBits(tok, tok2); cb != 0 {
						bits |= cb
						compoundConsumed = true
					}
					if dvB := scanDVCodecVerBits(tok, tok2); dvB != 0 {
						bits |= dvB
						compoundConsumed = true
					}
					switch toLowerASCIIByte(tok[0]) {
					case 'w':
						if equalsLowerASCII(tok, "web") {
							if equalsLowerASCII(tok2, "dl") {
								bits |= ftPureWebDL | ftHighSrc
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "rip") {
								bits |= ftWebRip | ftHighSrc
								compoundConsumed = true
							}
						}
					case 'z':
						if equalsLowerASCII(tok, "zh") && (equalsLowerASCII(tok2, "cn") || equalsLowerASCII(tok2, "tw") || equalsLowerASCII(tok2, "hans") || equalsLowerASCII(tok2, "hant")) {
							bits |= ftCNSubASCII
							compoundConsumed = true
						}
					case 'v':
						if equalsLowerASCII(tok, "vc") && equalsLowerASCII(tok2, "1") {
							ext |= ftExtVC1MPEG2
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "video") && equalsLowerASCII(tok2, "ts") {
							bits |= ftDVD
							ext |= ftExtDVDDisc
							compoundConsumed = true
						}
					case 'm':
						if equalsLowerASCII(tok, "mpeg") && equalsLowerASCII(tok2, "2") {
							bits |= ftHighSrc
							ext |= ftExtVC1MPEG2
							compoundConsumed = true
						}
					}
					if compoundConsumed {
						i = e2
						continue
					}
				}
			case '_':
				if equalsLowerASCII(tok, "ma10p") || equalsLowerASCII(tok, "ma10") {
					bits |= ftMa10pHint | ftBDEncode
				} else if end+1 < n && isASCIIAlphaNumFilter(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNumFilter(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					compoundConsumed := false
					if cb := scanCodecPairBits(tok, tok2); cb != 0 {
						bits |= cb
						compoundConsumed = true
					}
					if dvB := scanDVCodecVerBits(tok, tok2); dvB != 0 {
						bits |= dvB
						compoundConsumed = true
					}
					switch toLowerASCIIByte(tok[0]) {
					case 'z':
						if equalsLowerASCII(tok, "zh") && (equalsLowerASCII(tok2, "cn") || equalsLowerASCII(tok2, "tw") || equalsLowerASCII(tok2, "hans") || equalsLowerASCII(tok2, "hant")) {
							bits |= ftCNSubASCII
							compoundConsumed = true
						}
					case 'b':
						if equalsLowerASCII(tok, "blu") && equalsLowerASCII(tok2, "ray") {
							bits |= ftBluRay | ftBDGuard | ftHighSrc
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "bd") {
							switch {
							case equalsLowerASCII(tok2, "rip"):
								bits |= ftBDRipAll | ftBDEncode | ftHighSrc
								compoundConsumed = true
							case equalsLowerASCII(tok2, "25") || equalsLowerASCII(tok2, "50"):
								bits |= ftBDDisc
								compoundConsumed = true
							case equalsLowerASCII(tok2, "66") || equalsLowerASCII(tok2, "100"):
								bits |= ftBDDisc | ftBDGuard
								compoundConsumed = true
							case equalsLowerASCII(tok2, "scr"):
								bits |= ftCAMStrict
								compoundConsumed = true
							}
						} else if equalsLowerASCII(tok, "br") && equalsLowerASCII(tok2, "rip") {
							bits |= ftBDRipAll | ftBDEncode | ftHighSrc
							compoundConsumed = true
						}
					case 'c':
						if equalsLowerASCII(tok, "cam") && equalsLowerASCII(tok2, "rip") {
							bits |= ftCAMStrict
							compoundConsumed = true
						}
					case 'd':
						if equalsLowerASCII(tok, "dvd") {
							if equalsLowerASCII(tok2, "rip") {
								bits |= ftDVD
								ext |= ftExtDVDRip
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "scr") {
								bits |= ftCAMStrict
								compoundConsumed = true
							}
						}
					case 'h':
						if equalsLowerASCII(tok, "hd") {
							switch {
							case equalsLowerASCII(tok2, "cam") || equalsLowerASCII(tok2, "ts") || equalsLowerASCII(tok2, "tc"):
								bits |= ftCAMStrict
								compoundConsumed = true
							case equalsLowerASCII(tok2, "dvd"):
								ext |= ftExtHDDVD
								compoundConsumed = true
							case equalsLowerASCII(tok2, "rip"):
								ext |= ftExtHDRip
								compoundConsumed = true
							}
						} else if equalsLowerASCII(tok, "hdtv") && equalsLowerASCII(tok2, "rip") {
							ext |= ftExtTVRip
							compoundConsumed = true
						}
					case 'm':
						if equalsLowerASCII(tok, "mini") && equalsLowerASCII(tok2, "bd") {
							bits |= ftBDRipAll | ftBDEncode
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "mpeg") && equalsLowerASCII(tok2, "2") {
							bits |= ftHighSrc
							ext |= ftExtVC1MPEG2
							compoundConsumed = true
						}
					case 't':
						if (equalsLowerASCII(tok, "ts") || equalsLowerASCII(tok, "tc")) && equalsLowerASCII(tok2, "rip") {
							bits |= ftCAMStrict
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "tv") && equalsLowerASCII(tok2, "rip") {
							ext |= ftExtTVRip
							compoundConsumed = true
						}
					case 'v':
						if equalsLowerASCII(tok, "video") && equalsLowerASCII(tok2, "ts") {
							bits |= ftDVD
							ext |= ftExtDVDDisc
							compoundConsumed = true
						} else if equalsLowerASCII(tok, "vc") && equalsLowerASCII(tok2, "1") {
							ext |= ftExtVC1MPEG2
							compoundConsumed = true
						}
					case 'w':
						if equalsLowerASCII(tok, "web") {
							if equalsLowerASCII(tok2, "dl") {
								bits |= ftPureWebDL | ftHighSrc
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "rip") {
								bits |= ftWebRip | ftHighSrc
								compoundConsumed = true
							} else if equalsLowerASCII(tok2, "scr") {
								bits |= ftCAMStrict
								compoundConsumed = true
							}
						}
					}
					if compoundConsumed {
						i = e2
						continue
					}
				}
			}
		}

		// 检查前置缀字符非字母边界匹配类词（TrueHD7.1 / DDPA5.1 / FLACx2 / DTSX7.1 / DDP5.1 / AAC2.0 / AC35.1 / LPCM2.0 / DVHDR）
		if tLen >= 3 {
			switch toLowerASCIIByte(tok[0]) {
			case 'a':
				if hasPrefixLowerASCII(tok, "aac") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					ext |= ftExtStrictLossyAudio
				} else if hasPrefixLowerASCII(tok, "ac3") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					ext |= ftExtAC3Audio
				}
			case 't':
				if tLen >= 6 && hasPrefixLowerASCII(tok, "truehd") && (tLen == 6 || !isASCIIAlphaFilter(tok[6])) {
					bits |= ftTrueHD | ftHighAudioHint
					ext |= ftExtDiscAudio
				}
			case 'd':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "ddpa") && (tLen == 4 || !isASCIIAlphaFilter(tok[4])) {
					bits |= ftDDPA | ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				} else if hasPrefixLowerASCII(tok, "ddp") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					bits |= ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				} else if hasPrefixLowerASCII(tok, "dd") && tok[2] >= '1' && tok[2] <= '7' {
					ext |= ftExtAC3Audio
				} else if hasPrefixLowerASCII(tok, "dts") {
					bits |= ftDTSPrefix | ftHighAudioHint
					if (tLen >= 5 && hasPrefixLowerASCII(tok, "dtshd")) || (tLen >= 4 && hasPrefixLowerASCII(tok, "dtsx")) {
						ext |= ftExtDiscAudio
					}
				} else if tLen >= 5 && hasPrefixLowerASCII(tok, "dvhdr") {
					bits |= ftDV
				}
			case 'e':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "eac3") && (tLen == 4 || !isASCIIAlphaFilter(tok[4])) {
					bits |= ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				}
			case 'f':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "flac") {
					if tLen == 4 || !isASCIIAlphaFilter(tok[4]) ||
						(tLen == 6 && toLowerASCIIByte(tok[4]) == 'x' && tok[5] >= '1' && tok[5] <= '9') {
						bits |= ftFLAC | ftHighAudioHint
					}
				}
			case 'l':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "lpcm") && (tLen == 4 || !isASCIIAlphaFilter(tok[4])) {
					bits |= ftHighAudioHint
					ext |= ftExtDiscAudio
				}
			case 'o':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "opus") && (tLen == 4 || (tok[4] >= '0' && tok[4] <= '9')) {
					ext |= ftExtStrictLossyAudio
				}
			case 'p':
				if hasPrefixLowerASCII(tok, "pcm") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					ext |= ftExtDiscAudio
				}
			}
		}

		// 处理标准定界词（switch (tLen, firstLowerChar) 高速分发，零切片分配）
		if tLen < 2 || tLen > 12 {
			continue
		}
		switch toLowerASCIIByte(tok[0]) {
		case '1':
			if equalsLowerASCII(tok, "1080p") || equalsLowerASCII(tok, "1080i") || equalsLowerASCII(tok, "1920x1080") {
				bits |= ft1080P
			} else if equalsLowerASCII(tok, "1440p") || equalsLowerASCII(tok, "1440i") {
				ext |= ftExt1440P
			} else if equalsLowerASCII(tok, "1280x720") {
				bits |= ft720P
			} else if equalsLowerASCII(tok, "1440x1080") {
				bits |= ftHighSrc
			}
		case '2':
			if equalsLowerASCII(tok, "2160p") {
				bits |= ft4K | ftHighSrc
			} else if equalsLowerASCII(tok, "2160i") {
				bits |= ft4K
			} else if equalsLowerASCII(tok, "2k") {
				if !isFollowedByRemasteredOrRestored(s, end) {
					bits |= ft1080P
				}
			} else if equalsLowerASCII(tok, "2560x1440") {
				ext |= ftExt1440P
			}
		case '3':
			if equalsLowerASCII(tok, "3d") {
				bits |= ft3D
			} else if equalsLowerASCII(tok, "3840x2160") {
				bits |= ft4K | ftHighSrc
			} else if equalsLowerASCII(tok, "360p") || equalsLowerASCII(tok, "360i") {
				ext |= ftExt360P
			}
		case '4':
			if equalsLowerASCII(tok, "4k") {
				if !isFollowedByRemasteredOrRestored(s, end) {
					bits |= ft4K
				}
			} else if equalsLowerASCII(tok, "4320p") {
				bits |= ft4K | ftHighSrc
			} else if equalsLowerASCII(tok, "4320i") {
				bits |= ft4K
			} else if equalsLowerASCII(tok, "480p") || equalsLowerASCII(tok, "480i") {
				bits |= ft480P
			}
		case '5':
			if equalsLowerASCII(tok, "576p") || equalsLowerASCII(tok, "576i") {
				bits |= ft480P
			} else if equalsLowerASCII(tok, "540p") || equalsLowerASCII(tok, "540i") {
				ext |= ftExt540P
			}
		case '6':
			if equalsLowerASCII(tok, "60fps") {
				bits |= ft60FPS
			}
		case '7':
			if equalsLowerASCII(tok, "720p") || equalsLowerASCII(tok, "720i") {
				bits |= ft720P
			}
		case '8':
			if equalsLowerASCII(tok, "8k") {
				if !isFollowedByRemasteredOrRestored(s, end) {
					bits |= ft4K
				}
			}
		case 'a':
			if equalsLowerASCII(tok, "atmos") {
				bits |= ftAtmos
				ext |= ftExtDiscAudio
			} else if equalsLowerASCII(tok, "avc") {
				bits |= ftH264
			} else if equalsLowerASCII(tok, "av1") {
				bits |= ftAV1
			} else if equalsLowerASCII(tok, "avs2") || equalsLowerASCII(tok, "avs3") {
				ext |= ftExtOtherCodec
			}
		case 'b':
			switch {
			case equalsLowerASCII(tok, "bluray"):
				bits |= ftBluRay | ftBDGuard | ftHighSrc
			case equalsLowerASCII(tok, "bluray2160p"):
				bits |= ftBluRay | ftBDGuard | ft4K | ftHighSrc
			case equalsLowerASCII(tok, "bluray1080p"):
				bits |= ftBluRay | ftBDGuard | ft1080P | ftHighSrc
			case equalsLowerASCII(tok, "bluray720p"):
				bits |= ftBluRay | ftBDGuard | ft720P
			case equalsLowerASCII(tok, "bdremux"):
				bits |= ftRemux | ftHighSrc
			case equalsLowerASCII(tok, "bdrip") || equalsLowerASCII(tok, "brrip"):
				bits |= ftBDRipAll | ftBDEncode | ftHighSrc
			case equalsLowerASCII(tok, "bdrip2160p") || equalsLowerASCII(tok, "brrip2160p"):
				bits |= ftBDRipAll | ftBDEncode | ft4K | ftHighSrc
			case equalsLowerASCII(tok, "bdrip1080p") || equalsLowerASCII(tok, "brrip1080p"):
				bits |= ftBDRipAll | ftBDEncode | ft1080P | ftHighSrc
			case equalsLowerASCII(tok, "bdrip720p") || equalsLowerASCII(tok, "brrip720p"):
				bits |= ftBDRipAll | ftBDEncode | ft720P | ftHighSrc
			case equalsLowerASCII(tok, "bdmv") || equalsLowerASCII(tok, "bd66") || equalsLowerASCII(tok, "bd100"):
				bits |= ftBDDisc | ftBDGuard
			case equalsLowerASCII(tok, "bd50") || equalsLowerASCII(tok, "bd25"):
				bits |= ftBDDisc
			case equalsLowerASCII(tok, "bd2160p"):
				bits |= ft4K | ftHighSrc | ftBDGuard
			case equalsLowerASCII(tok, "bd1080p"):
				bits |= ft1080P
			case equalsLowerASCII(tok, "bd720p"):
				bits |= ft720P
			case equalsLowerASCII(tok, "bdscr"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "big5"):
				bits |= ftCNSubASCII
			}
		case 'c':
			switch {
			case equalsLowerASCII(tok, "chs") || equalsLowerASCII(tok, "cht"):
				bits |= ftCNSubASCII
			case equalsLowerASCII(tok, "complete"):
				bits |= ftCompFull | ftCompleteHint
				if isCompleteDiscContext(s, start, end) {
					ext |= ftExtCompleteDisc
				}
			case equalsLowerASCII(tok, "camrip"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "cam"):
				ext |= ftExtCAMAmb
			}
		case 'd':
			switch {
			case equalsLowerASCII(tok, "dv") || equalsLowerASCII(tok, "dovi") || equalsLowerASCII(tok, "dolbyvision"):
				bits |= ftDV
			case equalsLowerASCII(tok, "dolby"):
				bits |= ftDolbyWord
			case equalsLowerASCII(tok, "diy"):
				bits |= ftDIY
			case equalsLowerASCII(tok, "dvd") || equalsLowerASCII(tok, "dvd5") || equalsLowerASCII(tok, "dvd9"):
				bits |= ftDVD
				ext |= ftExtDVDDisc
			case equalsLowerASCII(tok, "dvdrip"):
				bits |= ftDVD
				ext |= ftExtDVDRip
			case equalsLowerASCII(tok, "dvdscr"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "dsr") || equalsLowerASCII(tok, "dvbrip"):
				ext |= ftExtTVRip
			case equalsLowerASCII(tok, "divx"):
				ext |= ftExtOtherCodec
			}
		case 'e':
			if equalsLowerASCII(tok, "edr") {
				bits |= ftEDR
			} else if equalsLowerASCII(tok, "encode") && isBDEncodeToken(s, start, end) {
				bits |= ftBDEncode
			} else if equalsLowerASCII(tok, "eac3") {
				bits |= ftHighAudioHint
				ext |= ftExtCompatLossyAudio
			}
		case 'f':
			if equalsLowerASCII(tok, "full") {
				bits |= ftCompFull
				ext |= ftExtFinOrFull
				if isCompleteDiscContext(s, start, end) {
					ext |= ftExtCompleteDisc
				}
			} else if equalsLowerASCII(tok, "fin") {
				ext |= ftExtFinOrFull
			} else if equalsLowerASCII(tok, "fel") {
				bits |= ftP7Hint
			}
		case 'g':
			if equalsLowerASCII(tok, "gb") && isSubtitleGBTokenCached(s, start, end, &bc, &brkState) {
				bits |= ftGB
			}
		case 'h':
			switch {
			case equalsLowerASCII(tok, "hdr10"):
				bits |= ftHDR10 | ftHDR
			case equalsLowerASCII(tok, "hdr"):
				bits |= ftHDR
			case equalsLowerASCII(tok, "hdr10p") || equalsLowerASCII(tok, "hdr10plus"):
				bits |= ftHDR10Plus | ftHDR
			case equalsLowerASCII(tok, "hdrvivid"):
				bits |= ftHDRVivid | ftHDR
			case equalsLowerASCII(tok, "hlg"):
				bits |= ftHLG
			case equalsLowerASCII(tok, "hybrid"):
				bits |= ftHybrid
			case equalsLowerASCII(tok, "hevc") || equalsLowerASCII(tok, "h265"):
				bits |= ftH265 | ftHEVCOnly
			case equalsLowerASCII(tok, "h264"):
				bits |= ftH264
			case equalsLowerASCII(tok, "hi10p") || equalsLowerASCII(tok, "hi10"):
				bits |= ftBDEncode
			case equalsLowerASCII(tok, "hdtv") || equalsLowerASCII(tok, "hdtvraw"):
				bits |= ftHDTV | ftHighSrc
			case equalsLowerASCII(tok, "hdtvrip"):
				ext |= ftExtTVRip
			case equalsLowerASCII(tok, "hdrip"):
				ext |= ftExtHDRip
			case equalsLowerASCII(tok, "hddvd"):
				ext |= ftExtHDDVD
			case equalsLowerASCII(tok, "hdcam") || equalsLowerASCII(tok, "hdts") || equalsLowerASCII(tok, "hdtc"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "hq"):
				bits |= ftHQ
			}
		case 'i':
			if equalsLowerASCII(tok, "iso") {
				ext |= ftExtISO
			}
		case 'j':
			if equalsLowerASCII(tok, "jpsc") || equalsLowerASCII(tok, "jptc") {
				bits |= ftCNSubASCII
			}
		case 'l':
			if equalsLowerASCII(tok, "lpcm") {
				bits |= ftHighAudioHint
				ext |= ftExtDiscAudio
			}
		case 'm':
			if equalsLowerASCII(tok, "muhd") {
				bits |= ftBDEncode
			} else if equalsLowerASCII(tok, "ma10p") || equalsLowerASCII(tok, "ma10") {
				bits |= ftBDEncode | ftMa10pHint
			} else if equalsLowerASCII(tok, "mel") {
				bits |= ftP7Hint
			} else if equalsLowerASCII(tok, "minibd") {
				bits |= ftBDRipAll | ftBDEncode
			} else if equalsLowerASCII(tok, "mpeg2") {
				bits |= ftHighSrc
				ext |= ftExtVC1MPEG2
			} else if equalsLowerASCII(tok, "mvc") {
				ext |= ftExtVC1MPEG2
			}
		case 'n':
			if (equalsLowerASCII(tok, "no") || equalsLowerASCII(tok, "not") || equalsLowerASCII(tok, "non")) && isEnglishNegNextTech(s, end) {
				bits |= ftHasNegZH
			}
		case 'p':
			if equalsLowerASCII(tok, "p8") {
				bits |= ftP8Hint
			} else if equalsLowerASCII(tok, "p7") {
				bits |= ftP7Hint
			} else if equalsLowerASCII(tok, "profile") {
				bits |= ftP8Hint | ftP7Hint | ftP5Hint
			} else if equalsLowerASCII(tok, "pdtv") {
				ext |= ftExtTVRip
			} else if equalsLowerASCII(tok, "predvd") || equalsLowerASCII(tok, "pdvd") {
				bits |= ftCAMStrict
			}
		case 'r':
			if equalsLowerASCII(tok, "remux") {
				bits |= ftRemux | ftHighSrc
			}
		case 's':
			switch {
			case equalsLowerASCII(tok, "sdr"):
				bits |= ftSDR
			case equalsLowerASCII(tok, "scr") || equalsLowerASCII(tok, "screener"):
				ext |= ftExtCAMAmb
			case equalsLowerASCII(tok, "satrip"):
				ext |= ftExtTVRip
			case equalsLowerASCII(tok, "svcd"):
				bits |= ftDVD
				ext |= ftExtDVDRip
			case equalsLowerASCII(tok, "season"):
				ext |= ftExtSeasonTag
			default:
				if isSeason, hasEp := parseSeasonCodeToken(tok); isSeason {
					ext |= ftExtSeasonTag
					if hasEp {
						ext |= ftExtEpisodeTag
						if hasEpisodeRangeSuffix(s, end) {
							ext |= ftExtEpRangeTag
						}
					}
				}
			}
		case 't':
			switch {
			case equalsLowerASCII(tok, "ts"):
				if !isVideoTSPreceded(s, start) {
					bits |= ftTS
				}
			case equalsLowerASCII(tok, "tc"):
				if isTraditionalCNSubTCContextCached(s, start, end, &bc, &brkState) {
					bits |= ftCNSubASCII
				} else {
					ext |= ftExtCAMAmb
				}
			case equalsLowerASCII(tok, "tsrip") || equalsLowerASCII(tok, "tcrip") ||
				equalsLowerASCII(tok, "telesync") || equalsLowerASCII(tok, "telecine"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "tvrip"):
				ext |= ftExtTVRip
			}
		case 'u':
			switch {
			case equalsLowerASCII(tok, "uhd") || equalsLowerASCII(tok, "ultrahd"):
				bits |= ftUHD
			case equalsLowerASCII(tok, "uhdtv"):
				bits |= ftHDTV | ftHighSrc
			case equalsLowerASCII(tok, "uhdremux"):
				bits |= ftRemux | ftHighSrc
			case equalsLowerASCII(tok, "uhdbdrip") || equalsLowerASCII(tok, "uhdbrrip"):
				bits |= ftBDRipAll | ftBDEncode | ftHighSrc
			}
		case 'v':
			switch {
			case equalsLowerASCII(tok, "vivid"):
				bits |= ftVivid
			case equalsLowerASCII(tok, "vc1"):
				ext |= ftExtVC1MPEG2
			case equalsLowerASCII(tok, "vp9"):
				ext |= ftExtVP9
			case equalsLowerASCII(tok, "vvc"):
				ext |= ftExtOtherCodec
			case equalsLowerASCII(tok, "vcd"):
				bits |= ftDVD
				ext |= ftExtDVDRip
			case equalsLowerASCII(tok, "videots"):
				bits |= ftDVD
				ext |= ftExtDVDDisc
			}
		case 'w':
			switch {
			case equalsLowerASCII(tok, "webdl"):
				bits |= ftPureWebDL | ftHighSrc
			case equalsLowerASCII(tok, "webdl2160p"):
				bits |= ftPureWebDL | ft4K | ftHighSrc
			case equalsLowerASCII(tok, "webdl1080p"):
				bits |= ftPureWebDL | ft1080P | ftHighSrc
			case equalsLowerASCII(tok, "webdl720p"):
				bits |= ftPureWebDL | ft720P | ftHighSrc
			case equalsLowerASCII(tok, "webrip"):
				bits |= ftWebRip | ftHighSrc
			case equalsLowerASCII(tok, "webrip2160p"):
				bits |= ftWebRip | ft4K | ftHighSrc
			case equalsLowerASCII(tok, "webrip1080p"):
				bits |= ftWebRip | ft1080P | ftHighSrc
			case equalsLowerASCII(tok, "webrip720p"):
				bits |= ftWebRip | ft720P | ftHighSrc
			case equalsLowerASCII(tok, "webscr"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "workprint"):
				ext |= ftExtCAMAmb
			case equalsLowerASCII(tok, "web"):
				bits |= ftWebWord
			}
		case 'x':
			switch {
			case equalsLowerASCII(tok, "x265"):
				bits |= ftH265 | ftBDEncode
			case equalsLowerASCII(tok, "x264"):
				bits |= ftH264 | ftBDEncode
			case equalsLowerASCII(tok, "x266") || equalsLowerASCII(tok, "xvid"):
				ext |= ftExtOtherCodec
			case equalsLowerASCII(tok, "x2160"):
				bits |= ft4K
			case equalsLowerASCII(tok, "x1080"):
				bits |= ft1080P
			case equalsLowerASCII(tok, "x720"):
				bits |= ft720P
			}
		case 'z':
			if equalsLowerASCII(tok, "zhcn") || equalsLowerASCII(tok, "zhtw") || equalsLowerASCII(tok, "zhhans") || equalsLowerASCII(tok, "zhhant") {
				bits |= ftCNSubASCII
			}
		}
	}
	return bits, ext
}

func isGBSeparator(b byte) bool {
	return b == ' ' || b == '.' || b == '_' || b == '-' || b == '/' || b == '&' || b == '+' || b == '|' || b == ','
}

func isSubtitleGBPairToken(tok string) bool {
	if tok == "" {
		return false
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'a':
		return equalsLowerASCII(tok, "ass")
	case 'b':
		return equalsLowerASCII(tok, "big5")
	case 'c':
		return equalsLowerASCII(tok, "chs") || equalsLowerASCII(tok, "cht") || equalsLowerASCII(tok, "cn")
	case 'g':
		return equalsLowerASCII(tok, "gbk")
	case 'j':
		return equalsLowerASCII(tok, "jp") || equalsLowerASCII(tok, "jpn") || equalsLowerASCII(tok, "jap") ||
			equalsLowerASCII(tok, "jpsc") || equalsLowerASCII(tok, "jptc")
	case 'p':
		return equalsLowerASCII(tok, "pgs")
	case 's':
		return equalsLowerASCII(tok, "sc") || equalsLowerASCII(tok, "srt") || equalsLowerASCII(tok, "sup") ||
			equalsLowerASCII(tok, "sub") || equalsLowerASCII(tok, "subs")
	case 't':
		return equalsLowerASCII(tok, "tc")
	case 'u':
		return equalsLowerASCII(tok, "utf8")
	default:
		return false
	}
}

func isGBRegionOrMediaToken(tok string) bool {
	if tok == "" {
		return false
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'a':
		return equalsLowerASCII(tok, "au")
	case 'b':
		return equalsLowerASCII(tok, "bluray") || equalsLowerASCII(tok, "blu") || equalsLowerASCII(tok, "bdrip")
	case 'c':
		return equalsLowerASCII(tok, "ca")
	case 'd':
		return equalsLowerASCII(tok, "de") || equalsLowerASCII(tok, "dvd") || equalsLowerASCII(tok, "dvdrip")
	case 'e':
		return equalsLowerASCII(tok, "eu") || equalsLowerASCII(tok, "en") || equalsLowerASCII(tok, "eng")
	case 'f':
		return equalsLowerASCII(tok, "fr")
	case 'r':
		return equalsLowerASCII(tok, "remux")
	case 'u':
		return equalsLowerASCII(tok, "uk") || equalsLowerASCII(tok, "us") || equalsLowerASCII(tok, "usa") || equalsLowerASCII(tok, "uhd")
	case 'w':
		return equalsLowerASCII(tok, "web") || equalsLowerASCII(tok, "webdl") || equalsLowerASCII(tok, "webrip")
	default:
		return false
	}
}

func isCNSubRuneBytes(b0, b1, b2 byte) bool {
	switch b0 {
	case 0xE4:
		// 中(E4B8AD)
		return b1 == 0xB8 && b2 == 0xAD
	case 0xE5:
		// 内(E58685) 內(E585A7) 双(E58F8C) 字(E5AD97) 封(E5B081) 嵌(E5B58C)
		return (b1 == 0x86 && b2 == 0x85) || (b1 == 0x85 && b2 == 0xA7) ||
			(b1 == 0x8F && b2 == 0x8C) || (b1 == 0xAD && b2 == 0x97) ||
			(b1 == 0xB0 && b2 == 0x81) || (b1 == 0xB5 && b2 == 0x8C)
	case 0xE6:
		// 汉(E6B189) 漢(E6BCA2)
		return (b1 == 0xB1 && b2 == 0x89) || (b1 == 0xBC && b2 == 0xA2)
	case 0xE7:
		// 简(E7AE80) 簡(E7B0A1) 繁(E7B981)
		return (b1 == 0xAE && b2 == 0x80) || (b1 == 0xB0 && b2 == 0xA1) || (b1 == 0xB9 && b2 == 0x81)
	case 0xE9:
		// 雙(E99B99)
		return b1 == 0x9B && b2 == 0x99
	default:
		return false
	}
}

type bracketEventKind uint8

const (
	brkOpenSq bracketEventKind = iota + 1
	brkCloseSq
	brkOpenHex
	brkCloseHex
	brkOpenParen
	brkCloseParen
	brkOpenWideParen
	brkCloseWideParen
)

type bracketEvent struct {
	pos        int32
	matchClose int32
	kind       bracketEventKind
}

// filterBracketCache 对同一字符串惰性执行单次 O(N) 括号区间匹配，
// 将多 TC/GB 词元场景的括号上下文判断从 O(N^2) 降至均摊 O(1)。
type filterBracketCache struct {
	built        bool
	hasSubPair   bool
	hasParenPair bool
	subEvents    []bracketEvent
	parenEvents  []bracketEvent
	subCursor    int
	parenCursor  int
}

func (bc *filterBracketCache) ensureBuilt(s string) {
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
			bc.subEvents = append(bc.subEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkOpenSq})
			i++
		case ']':
			if openSqIdx >= 0 {
				bc.subEvents[openSqIdx].matchClose = int32(i)
				bc.hasSubPair = true
				openSqIdx = -1
			}
			bc.subEvents = append(bc.subEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkCloseSq})
			i++
		case '(':
			openParenIdx = len(bc.parenEvents)
			bc.parenEvents = append(bc.parenEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkOpenParen})
			i++
		case ')':
			if openParenIdx >= 0 {
				bc.parenEvents[openParenIdx].matchClose = int32(i)
				bc.hasParenPair = true
				openParenIdx = -1
			}
			bc.parenEvents = append(bc.parenEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkCloseParen})
			i++
		case 0xE3:
			if i+2 < n && s[i+1] == 0x80 {
				if s[i+2] == 0x90 {
					openHexIdx = len(bc.subEvents)
					bc.subEvents = append(bc.subEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkOpenHex})
					i += 3
					continue
				}
				if s[i+2] == 0x91 {
					if openHexIdx >= 0 {
						bc.subEvents[openHexIdx].matchClose = int32(i)
						bc.hasSubPair = true
						openHexIdx = -1
					}
					bc.subEvents = append(bc.subEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkCloseHex})
					i += 3
					continue
				}
			}
			i++
		case 0xEF:
			if i+2 < n && s[i+1] == 0xBC {
				if s[i+2] == 0x88 {
					openWideParenIdx = len(bc.parenEvents)
					bc.parenEvents = append(bc.parenEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkOpenWideParen})
					i += 3
					continue
				}
				if s[i+2] == 0x89 {
					if openWideParenIdx >= 0 {
						bc.parenEvents[openWideParenIdx].matchClose = int32(i)
						bc.hasParenPair = true
						openWideParenIdx = -1
					}
					bc.parenEvents = append(bc.parenEvents, bracketEvent{pos: int32(i), matchClose: -1, kind: brkCloseWideParen})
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

func queryBracketEvents(events []bracketEvent, cursor *int, start, end int) bool {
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

func (bc *filterBracketCache) insideSubBrackets(s string, start, end int) bool {
	bc.ensureBuilt(s)
	if !bc.hasSubPair {
		return false
	}
	return queryBracketEvents(bc.subEvents, &bc.subCursor, start, end)
}

func (bc *filterBracketCache) insideAnyBrackets(s string, start, end int) bool {
	bc.ensureBuilt(s)
	if bc.hasSubPair && queryBracketEvents(bc.subEvents, &bc.subCursor, start, end) {
		return true
	}
	if !bc.hasParenPair {
		return false
	}
	return queryBracketEvents(bc.parenEvents, &bc.parenCursor, start, end)
}

func isInsideSubtitleBrackets(s string, start, end int) bool {
	// 向左查找最近的未闭合 '[' 或 '【'
	openKind := 0 // 1: '[', 2: '【'
	for i := start - 1; i >= 0; i-- {
		switch s[i] {
		case ']':
			return false
		case '[':
			openKind = 1
		case 0x91:
			if i >= 2 && s[i-2] == 0xE3 && s[i-1] == 0x80 {
				return false // '】'
			}
		case 0x90:
			if i >= 2 && s[i-2] == 0xE3 && s[i-1] == 0x80 {
				openKind = 2 // '【'
			}
		}
		if openKind != 0 {
			break
		}
	}
	if openKind == 0 {
		return false
	}
	// 向右查找匹配的 ']' 或 '】'
	for i := end; i < len(s); i++ {
		if openKind == 1 {
			if s[i] == '[' {
				return false
			}
			if s[i] == ']' {
				return true
			}
		} else {
			if s[i] == 0xE3 && i+2 < len(s) && s[i+1] == 0x80 {
				if s[i+2] == 0x90 {
					return false // '【'
				}
				if s[i+2] == 0x91 {
					return true // '】'
				}
			}
		}
	}
	return false
}

// isSubtitleGBToken 仅在简体中文字幕语境下确认独立词元 GB（如 [GB]、【GB】、GB/BIG5、GB_JP、简繁/GB），
// 严格排除文件体积（4 GB）、英语语言码（en-GB）以及英国发行地区码（.GB.BluRay.REMUX）。
func isSubtitleGBToken(s string, start, end int) bool {
	return isSubtitleGBTokenCached(s, start, end, nil, nil)
}

func hasAnyClosingBracket(s string) bool {
	return strings.IndexByte(s, ']') >= 0 || strings.IndexByte(s, ')') >= 0 ||
		strings.Contains(s, "】") || strings.Contains(s, "）")
}

func resolveBracketCache(s string, bc **filterBracketCache, state *uint8) bool {
	if state != nil {
		switch *state {
		case 1:
			return false
		case 2:
			return *bc != nil
		}
		if !hasAnyClosingBracket(s) {
			*state = 1
			return false
		}
		*state = 2
	}
	if *bc == nil {
		*bc = &filterBracketCache{}
	}
	return true
}

func isSubtitleGBTokenCached(s string, start, end int, bc **filterBracketCache, brkState *uint8) bool {
	// 1. 排除体积单位：跳过空格后前一位为数字（如 "4 GB" / "12.5 GB"）
	ws := start - 1
	for ws >= 0 && s[ws] == ' ' {
		ws--
	}
	if ws >= 0 && s[ws] >= '0' && s[ws] <= '9' {
		return false
	}

	// 提取左右紧邻的 ASCII 词元（仅跨单个分隔符）
	var prevTok, nextTok string
	if start >= 2 && isGBSeparator(s[start-1]) && isASCIIAlphaNumFilter(s[start-2]) {
		pe := start - 1
		ps := pe - 1
		for ps > 0 && isASCIIAlphaNumFilter(s[ps-1]) {
			ps--
		}
		prevTok = s[ps:pe]
	}
	if end+1 < len(s) && isGBSeparator(s[end]) && isASCIIAlphaNumFilter(s[end+1]) {
		ns := end + 1
		ne := ns + 1
		for ne < len(s) && isASCIIAlphaNumFilter(s[ne]) {
			ne++
		}
		nextTok = s[ns:ne]
	}

	// 2. 排除英语地区码（en-GB / en_GB / en.GB / eng-GB）
	if equalsLowerASCII(prevTok, "en") || equalsLowerASCII(prevTok, "eng") {
		return false
	}

	// 3. 与常见字幕/双语编码紧邻搭配（如 GB/BIG5, GB_JP, CHS.GB, GB.ASS）
	if isSubtitleGBPairToken(prevTok) || isSubtitleGBPairToken(nextTok) {
		return true
	}

	// 4. 与中文字幕修饰字紧邻（如 简繁/GB, 简体GB, GB内嵌, GB字幕）
	pIdx := start
	if pIdx > 0 && isGBSeparator(s[pIdx-1]) {
		pIdx--
	}
	if pIdx >= 3 && isCNSubRuneBytes(s[pIdx-3], s[pIdx-2], s[pIdx-1]) {
		return true
	}
	nIdx := end
	if nIdx < len(s) && isGBSeparator(s[nIdx]) {
		nIdx++
	}
	if nIdx+2 < len(s) && isCNSubRuneBytes(s[nIdx], s[nIdx+1], s[nIdx+2]) {
		return true
	}

	// 5. 位于方括号/六角括号字幕标签内（如 [GB], 【GB】, [GB_MP4], [1080p GB]），排除括号内地区/介质上下文
	inSubBrackets := false
	if bc != nil {
		if resolveBracketCache(s, bc, brkState) {
			inSubBrackets = (*bc).insideSubBrackets(s, start, end)
		}
	} else {
		inSubBrackets = isInsideSubtitleBrackets(s, start, end)
	}
	if inSubBrackets {
		if isGBRegionOrMediaToken(prevTok) || isGBRegionOrMediaToken(nextTok) {
			return false
		}
		return true
	}
	return false
}

// 副标题否定与对比技术词短语剥离（零回溯原子正则，仅在 fast-path 命中否定/对比字时触发，
// 防止副标题中的 "非x265" / "非REMUX" / "不含BDRip" / "对比WEB-DL" 污染编码与片源位图）。
const (
	subTechWordToken = `(?:` +
		`UHD[\s._\-]*Blu-?Ray|Blu-?Ray|` +
		`UHDBD-?Rip|UHDBR-?Rip|BD-?Rip|BR-?Rip|` +
		`BD-?REMUX|UHD-?REMUX|REMUX|` +
		`WEB-?DL|WEB-?Rip|HDTV-?Rip|HDTV|TV-?Rip|HD-?Rip|HD-?DVD|PDTV|DSR|SATRip|DVBRip|` +
		`DVD-?Rip|DVD5|DVD9|DVD|VCD|SVCD|` +
		`HD-?CAM|HD-?TS|HD-?TC|CAMRip|TSRip|TCRip|Telesync|Telecine|DVDSCR|BDScr|WEB-?Scr|PreDVD|PDVD|CAM|` +
		`BDMV|Mini-?BD|BD-?(?:25|50|66|100)|ISO|` +
		`x[._\-]?266|x[._\-]?265|x[._\-]?264|h[._\-]?265|h[._\-]?264|` +
		`HEVC|AVC|AV1|VP9|VVC|Xvid|DivX|Hi10P?|Ma10p(?:_\d+p)?|mUHD|Encode|` +
		`HDR10P(?:lus)?|HDR[\s._\-]*Vivid|HDR10|HDR|HLG|SDR|` +
		`Dolby[\s._\-]*Vision|DoVi|DV` +
		`)\b`
	subTechNonWordToken = `HDR10\+|HDR\+|杜比[视視]界|蓝光原盘|藍光原盤|原盘|原盤`
	subTechTokenAlt     = `(?:` + subTechNonWordToken + `|` + subTechWordToken + `)`
)

var (
	reSubNegOrCompareTech = regexp.MustCompile(
		`(?i)(?:` +
			`并非|並非|不是|不包含|不包括|不含|没有|沒有|未带|未帶|未含|未收录|未收錄|未附|无需|無需|禁止|禁|无|無|非|缺|` +
			`对比|對比|对照|對照|相比|比起|优于|優於|胜过|勝過|吊打|秒杀|秒殺|区别于|區別於|远胜|遠勝|强于|強於|` +
			`洗自|压自|壓自|源自|取自|来自|來自|` +
			`\bno\b|\bnot\b|\bnon(?:\b|[- ])|\bvs\.?\b` +
			`)[\s:：/._\-]{0,3}` + subTechTokenAlt +
			`(?:[\s/、,，&与和]{1,3}` + subTechTokenAlt + `)*`,
	)
	reSubAudioSourceNoise = regexp.MustCompile(
		`(?i)(?:含|带|帶|附|内封|內封|内嵌|內嵌)?\s*DVD\s*(?:国配|國配|国语|國語|粤配|粵配|粤语|粵語|配音|音轨|音軌|台配|上译|上譯|公映)`,
	)
	reSubExtraResNoise = regexp.MustCompile(
		`(?i)(?:另附|附赠|附贈|另见|另見|内附|內附|只有|仅附|僅附)[\s:：/._\-]{0,3}(?:\d{3,4}[pi]|4K|2K|8K)(?:\s*(?:花絮|特典|PV|预告|預告))?`,
	)
)

func isFollowedByRemasteredOrRestored(s string, end int) bool {
	p := end
	for p < len(s) && (s[p] == ' ' || s[p] == '.' || s[p] == '_' || s[p] == '-') {
		p++
	}
	if p >= len(s) {
		return false
	}
	lim := p + 12
	if lim > len(s) {
		lim = len(s)
	}
	win := s[p:lim]
	if containsFold(win, "remast") || containsFold(win, "restor") {
		return true
	}
	return strings.HasPrefix(win, "修复") || strings.HasPrefix(win, "修復") ||
		strings.HasPrefix(win, "重制") || strings.HasPrefix(win, "重製")
}

func isEnglishNegNextTech(s string, end int) bool {
	p := end
	lim := end + 4
	if lim > len(s) {
		lim = len(s)
	}
	for p < lim && (s[p] == ' ' || s[p] == '\t' || s[p] == ':' || s[p] == '/' || s[p] == '.' || s[p] == '_' || s[p] == '-') {
		p++
	}
	if p >= len(s) {
		return false
	}
	c := s[p]
	if c >= 0x80 {
		return true
	}
	c = toLowerASCIIByte(c)
	if c == 'd' || c == 'h' || c == 'a' || c == 'r' || c == 't' || c == 'f' {
		return true
	}
	rem := s[p:]
	return hasPrefixLowerASCII(rem, "chs") || hasPrefixLowerASCII(rem, "cht") || hasPrefixLowerASCII(rem, "big5")
}

func isVideoTSPreceded(s string, start int) bool {
	if start >= 6 && (s[start-1] == '_' || s[start-1] == '-' || s[start-1] == '.') {
		w := s[start-6 : start-1]
		if equalsLowerASCII(w, "video") && (start-6 == 0 || !isASCIIAlphaNumFilter(s[start-7])) {
			return true
		}
	}
	return false
}

func isTraditionalCNSubTCContext(s string, start, end int) bool {
	return isTraditionalCNSubTCContextCached(s, start, end, nil, nil)
}

func isTraditionalCNSubTCContextCached(s string, start, end int, bc **filterBracketCache, brkState *uint8) bool {
	// 提取左右跨单分隔符的 ASCII 词元并排除显式枪版前缀/后缀
	var prevTok, nextTok string
	if start >= 2 && (isGBSeparator(s[start-1]) || s[start-1] == '[' || s[start-1] == '(') && isASCIIAlphaNumFilter(s[start-2]) {
		pe := start - 1
		ps := pe - 1
		for ps > 0 && isASCIIAlphaNumFilter(s[ps-1]) {
			ps--
		}
		prevTok = s[ps:pe]
	}
	if end+1 < len(s) && isGBSeparator(s[end]) && isASCIIAlphaNumFilter(s[end+1]) {
		ns := end + 1
		ne := ns + 1
		for ne < len(s) && isASCIIAlphaNumFilter(s[ne]) {
			ne++
		}
		nextTok = s[ns:ne]
	}
	if equalsLowerASCII(prevTok, "hd") || equalsLowerASCII(nextTok, "rip") ||
		equalsLowerASCII(prevTok, "cam") || equalsLowerASCII(prevTok, "ts") ||
		equalsLowerASCII(nextTok, "cam") || equalsLowerASCII(nextTok, "ts") {
		return false
	}
	if isSubtitleTCSubPairToken(prevTok) || isSubtitleTCSubPairToken(nextTok) {
		return true
	}
	// 邻接中文字幕字（如 简繁/TC、繁/TC、TC字幕、CHS＆TC）
	pIdx := start
	for pIdx > 0 && (isGBSeparator(s[pIdx-1]) || (pIdx >= 3 && s[pIdx-3] == 0xE3 && s[pIdx-2] == 0x80 && s[pIdx-1] == 0x81) || (pIdx >= 3 && s[pIdx-3] == 0xEF && s[pIdx-2] == 0xBC && s[pIdx-1] == 0x86)) {
		if isGBSeparator(s[pIdx-1]) {
			pIdx--
		} else {
			pIdx -= 3
		}
	}
	if pIdx >= 3 && isCNSubRuneBytes(s[pIdx-3], s[pIdx-2], s[pIdx-1]) {
		return true
	}
	nIdx := end
	for nIdx < len(s) && (isGBSeparator(s[nIdx]) || (nIdx+2 < len(s) && s[nIdx] == 0xE3 && s[nIdx+1] == 0x80 && s[nIdx+2] == 0x81) || (nIdx+2 < len(s) && s[nIdx] == 0xEF && s[nIdx+1] == 0xBC && s[nIdx+2] == 0x86)) {
		if isGBSeparator(s[nIdx]) {
			nIdx++
		} else {
			nIdx += 3
		}
	}
	if nIdx+2 < len(s) && isCNSubRuneBytes(s[nIdx], s[nIdx+1], s[nIdx+2]) {
		return true
	}
	// 位于括号语境：[TC] / 【TC】 / (TC) / （TC）
	if bc != nil {
		if !resolveBracketCache(s, bc, brkState) {
			return false
		}
		return (*bc).insideAnyBrackets(s, start, end)
	}
	return isInsideAnyBrackets(s, start, end)
}

func isSubtitleTCSubPairToken(tok string) bool {
	if tok == "" {
		return false
	}
	if isSubtitleGBPairToken(tok) {
		return true
	}
	return equalsLowerASCII(tok, "eng") || equalsLowerASCII(tok, "en")
}

func isInsideAnyBrackets(s string, start, end int) bool {
	if isInsideSubtitleBrackets(s, start, end) {
		return true
	}
	openKind := 0 // 1: '(', 2: '（'
	for i := start - 1; i >= 0; i-- {
		switch s[i] {
		case ')':
			return false
		case '(':
			openKind = 1
		case 0x89:
			if i >= 2 && s[i-2] == 0xEF && s[i-1] == 0xBC {
				return false // '）'
			}
		case 0x88:
			if i >= 2 && s[i-2] == 0xEF && s[i-1] == 0xBC {
				openKind = 2 // '（'
			}
		}
		if openKind != 0 {
			break
		}
	}
	if openKind == 0 {
		return false
	}
	for i := end; i < len(s); i++ {
		if openKind == 1 {
			if s[i] == '(' {
				return false
			}
			if s[i] == ')' {
				return true
			}
		} else if s[i] == 0xEF && i+2 < len(s) && s[i+1] == 0xBC {
			if s[i+2] == 0x88 {
				return false
			}
			if s[i+2] == 0x89 {
				return true
			}
		}
	}
	return false
}

func joinTitleDesc(title, desc string) string {
	if desc == "" {
		return strings.TrimSpace(title)
	}
	if title == "" {
		return strings.TrimSpace(desc)
	}
	return strings.TrimSpace(title + " " + desc)
}

const (
	subNoiseTech uint8 = 1 << iota
	subNoiseAudioDVD
	subNoiseExtraRes
)

func isSubTechPrefix2ByteASCII(b0, b1 byte) bool {
	b0 = toLowerASCIIByte(b0)
	b1 = toLowerASCIIByte(b1)
	switch b0 {
	case '2':
		return b1 == '6'
	case 'a':
		return b1 == 'v'
	case 'b':
		return b1 == 'd' || b1 == 'l' || b1 == 'r'
	case 'c':
		return b1 == 'a'
	case 'd':
		return b1 == 'i' || b1 == 'o' || b1 == 's' || b1 == 'v'
	case 'e':
		return b1 == 'n'
	case 'h':
		return b1 == 'd' || b1 == 'e' || b1 == 'i' || b1 == 'l'
	case 'i':
		return b1 == 's'
	case 'm':
		return b1 == 'a' || b1 == 'i' || b1 == 'u'
	case 'p':
		return b1 == 'd' || b1 == 'r'
	case 'r':
		return b1 == 'e'
	case 's':
		return b1 == 'a' || b1 == 'd' || b1 == 'v'
	case 't':
		return b1 == 'c' || b1 == 'e' || b1 == 's' || b1 == 'v'
	case 'u':
		return b1 == 'h'
	case 'v':
		return b1 == 'c' || b1 == 'p' || b1 == 'v'
	case 'w':
		return b1 == 'e'
	case 'x':
		return b1 == 'v'
	default:
		return false
	}
}

// classifySubtitleNoiseFlags 单遍零堆分配分门别类精筛掩码，仅在同时满足必要前缀线索与对应特征线索时置位对应 bit，
// 彻底避免 "无中字 仅英字" / "官方源码" 等高频常规副标题触发 3 次无效 ReplaceAllString。
func classifySubtitleNoiseFlags(s string) uint8 {
	n := len(s)
	var (
		hasTechPrefix  bool
		hasTechClue    bool
		hasDVD         bool
		hasAudioDVDZH  bool
		hasExtraPrefix bool
		hasResSuffix   bool
	)
	wordStart := -1
	flushWord := func(end int) {
		if wordStart < 0 {
			return
		}
		tok := s[wordStart:end]
		wordStart = -1
		if hasTechPrefix {
			return
		}
		switch len(tok) {
		case 2:
			if equalsLowerASCII(tok, "no") || equalsLowerASCII(tok, "vs") {
				hasTechPrefix = true
			}
		case 3:
			if equalsLowerASCII(tok, "not") || equalsLowerASCII(tok, "non") {
				hasTechPrefix = true
			}
		}
	}

	for i := 0; i < n; {
		b := s[i]
		if b >= 0x80 {
			flushWord(i)
			if b >= 0xE0 && b <= 0xEF && i+2 < n {
				b1, b2 := s[i+1], s[i+2]
				switch b {
				case 0xE4:
					if b1 == 0xB8 {
						if b2 == 0x8D && i+5 < n {
							// 不是 / 不包(包含|包括) / 不含
							n0, n1, n2 := s[i+3], s[i+4], s[i+5]
							if (n0 == 0xE6 && n1 == 0x98 && n2 == 0xAF) ||
								(n0 == 0xE5 && ((n1 == 0x8C && n2 == 0x85) || (n1 == 0x90 && n2 == 0xAB))) {
								hasTechPrefix = true
							}
						} else if b2 == 0xA6 && i+5 < n {
							// 並非
							if s[i+3] == 0xE9 && s[i+4] == 0x9D && s[i+5] == 0x9E {
								hasTechPrefix = true
							}
						} else if b2 == 0x8A {
							hasAudioDVDZH = true // 上(上译/上譯)
						}
					} else if b1 == 0xBC && b2 == 0x98 && i+5 < n {
						// 优于
						if s[i+3] == 0xE4 && s[i+4] == 0xBA && s[i+5] == 0x8E {
							hasTechPrefix = true
						}
					} else if b1 == 0xBB && b2 == 0x85 && i+5 < n {
						// 仅附
						if s[i+3] == 0xE9 && s[i+4] == 0x99 && s[i+5] == 0x84 {
							hasExtraPrefix = true
						}
					} else if b1 == 0xBE && b2 == 0x86 && i+5 < n {
						// 來自
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					}
				case 0xE5:
					switch {
					case b1 == 0xB9 && b2 == 0xB6 && i+5 < n:
						// 并非
						if s[i+3] == 0xE9 && s[i+4] == 0x9D && s[i+5] == 0x9E {
							hasTechPrefix = true
						}
					case b1 == 0x84 && b2 == 0xAA && i+5 < n:
						// 優於
						if s[i+3] == 0xE6 && s[i+4] == 0x96 && s[i+5] == 0xBC {
							hasTechPrefix = true
						}
					case b1 == 0x83 && b2 == 0x85 && i+5 < n:
						// 僅附
						if s[i+3] == 0xE9 && s[i+4] == 0x99 && s[i+5] == 0x84 {
							hasExtraPrefix = true
						}
					case b1 == 0x8B && b2 == 0x9D && i+5 < n:
						// 勝過
						if s[i+3] == 0xE9 && s[i+4] == 0x81 && s[i+5] == 0x8E {
							hasTechPrefix = true
						}
					case b1 == 0x8C && b2 == 0xBA && i+5 < n:
						// 区别(于)
						if s[i+3] == 0xE5 && s[i+4] == 0x88 && s[i+5] == 0xAB {
							hasTechPrefix = true
						}
					case b1 == 0x8D && b2 == 0x80 && i+5 < n:
						// 區別(於)
						if s[i+3] == 0xE5 && s[i+4] == 0x88 && s[i+5] == 0xA5 {
							hasTechPrefix = true
						}
					case b1 == 0x8F && b2 == 0xA6 && i+5 < n:
						// 另附 / 另见 / 另見
						n0, n1, n2 := s[i+3], s[i+4], s[i+5]
						if (n0 == 0xE9 && n1 == 0x99 && n2 == 0x84) ||
							(n0 == 0xE8 && ((n1 == 0xA7 && n2 == 0x81) || (n1 == 0xA6 && n2 == 0x8B))) {
							hasExtraPrefix = true
						}
					case b1 == 0x8F && b2 == 0x96 && i+5 < n:
						// 取自
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					case b1 == 0x8F && b2 == 0xAA && i+5 < n:
						// 只有
						if s[i+3] == 0xE6 && s[i+4] == 0x9C && s[i+5] == 0x89 {
							hasExtraPrefix = true
						}
					case b1 == 0x8F && b2 == 0xB0:
						hasAudioDVDZH = true // 台
					case b1 == 0x85 && b2 == 0xAC:
						hasAudioDVDZH = true // 公
					case b1 == 0x86 && b2 == 0x85 && i+5 < n:
						// 内附
						if s[i+3] == 0xE9 && s[i+4] == 0x99 && s[i+5] == 0x84 {
							hasExtraPrefix = true
						}
					case b1 == 0x85 && b2 == 0xA7 && i+5 < n:
						// 內附
						if s[i+3] == 0xE9 && s[i+4] == 0x99 && s[i+5] == 0x84 {
							hasExtraPrefix = true
						}
					case b1 == 0x8E && b2 == 0x8B && i+5 < n:
						// 压自
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					case b1 == 0xA3 && b2 == 0x93 && i+5 < n:
						// 壓自
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					case b1 == 0x8E && b2 == 0x9F && i+5 < n:
						// 原盘 / 原盤
						if s[i+3] == 0xE7 && s[i+4] == 0x9B && (s[i+5] == 0x98 || s[i+5] == 0xA4) {
							hasTechClue = true
						}
					case b1 == 0x90 && b2 == 0x8A && i+5 < n:
						// 吊打
						if s[i+3] == 0xE6 && s[i+4] == 0x89 && s[i+5] == 0x93 {
							hasTechPrefix = true
						}
					case b1 == 0xAF && b2 == 0xB9 && i+5 < n:
						// 对比 / 对照
						if s[i+3] == 0xE6 && s[i+4] == 0xAF && s[i+5] == 0x94 {
							hasTechPrefix = true
						} else if s[i+3] == 0xE7 && s[i+4] == 0x85 && s[i+5] == 0xA7 {
							hasTechPrefix = true
						}
					case b1 == 0xB0 && b2 == 0x8D && i+5 < n:
						// 對比 / 對照
						if s[i+3] == 0xE6 && s[i+4] == 0xAF && s[i+5] == 0x94 {
							hasTechPrefix = true
						} else if s[i+3] == 0xE7 && s[i+4] == 0x85 && s[i+5] == 0xA7 {
							hasTechPrefix = true
						}
					case b1 == 0xBC && b2 == 0xBA && i+5 < n:
						// 强于
						if s[i+3] == 0xE4 && s[i+4] == 0xBA && s[i+5] == 0x8E {
							hasTechPrefix = true
						}
					case b1 == 0xBC && b2 == 0xB7 && i+5 < n:
						// 強於
						if s[i+3] == 0xE6 && s[i+4] == 0x96 && s[i+5] == 0xBC {
							hasTechPrefix = true
						}
					}
				case 0xE6:
					switch {
					case b1 == 0x97 && b2 == 0xA0:
						hasTechPrefix = true // 无 (含 无需)
					case b1 == 0x9C && b2 == 0xAA && i+5 < n:
						// 未带 / 未帶 / 未含 / 未收(录|錄) / 未附
						n0, n1, n2 := s[i+3], s[i+4], s[i+5]
						if (n0 == 0xE5 && n1 == 0xB8 && (n2 == 0xA6 || n2 == 0xB6)) ||
							(n0 == 0xE5 && n1 == 0x90 && n2 == 0xAB) ||
							(n0 == 0xE6 && n1 == 0x94 && n2 == 0xB6) ||
							(n0 == 0xE9 && n1 == 0x99 && n2 == 0x84) {
							hasTechPrefix = true
						}
					case b1 == 0x9D && b2 == 0xA5 && i+5 < n:
						// 来自
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					case b1 == 0x9D && b2 == 0x9C && i+5 < n:
						// 杜比
						if s[i+3] == 0xE6 && s[i+4] == 0xAF && s[i+5] == 0x94 {
							hasTechClue = true
						}
					case b1 == 0xAF && b2 == 0x94 && i+5 < n:
						// 比起 (跳过 "杜比")
						if !(i >= 3 && s[i-3] == 0xE6 && s[i-2] == 0x9D && s[i-1] == 0x9C) {
							if s[i+3] == 0xE8 && s[i+4] == 0xB5 && s[i+5] == 0xB7 {
								hasTechPrefix = true
							}
						}
					case b1 == 0xB2 && (b2 == 0xA1 || b2 == 0x92) && i+5 < n:
						// 没有 / 沒有
						if s[i+3] == 0xE6 && s[i+4] == 0x9C && s[i+5] == 0x89 {
							hasTechPrefix = true
						}
					case b1 == 0xB4 && b2 == 0x97 && i+5 < n:
						// 洗自
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					case b1 == 0xBA && b2 == 0x90 && i+5 < n:
						// 源自 (跳过 "官方源码" / "片源")
						if s[i+3] == 0xE8 && s[i+4] == 0x87 && s[i+5] == 0xAA {
							hasTechPrefix = true
						}
					}
				case 0xE7:
					switch {
					case (b1 == 0x84 && b2 == 0xA1) || (b1 == 0xA6 && b2 == 0x81) || (b1 == 0xBC && b2 == 0xBA):
						hasTechPrefix = true // 無 / 禁(禁止) / 缺
					case b1 == 0x9B && b2 == 0xB8 && i+5 < n:
						// 相比
						if s[i+3] == 0xE6 && s[i+4] == 0xAF && s[i+5] == 0x94 {
							hasTechPrefix = true
						}
					case b1 == 0xA7 && b2 == 0x92 && i+5 < n:
						// 秒杀 / 秒殺
						n0, n1, n2 := s[i+3], s[i+4], s[i+5]
						if (n0 == 0xE6 && n1 == 0x9D && n2 == 0x80) || (n0 == 0xE6 && n1 == 0xAE && n2 == 0xBA) {
							hasTechPrefix = true
						}
					}
				case 0xE8:
					if b1 == 0x83 && b2 == 0x9C && i+5 < n {
						// 胜过
						if s[i+3] == 0xE8 && s[i+4] == 0xBF && s[i+5] == 0x87 {
							hasTechPrefix = true
						}
					} else if b1 == 0xBF && b2 == 0x9C && i+5 < n {
						// 远胜
						if s[i+3] == 0xE8 && s[i+4] == 0x83 && s[i+5] == 0x9C {
							hasTechPrefix = true
						}
					} else if (b1 == 0xAF && b2 == 0xAD) || (b1 == 0xAA && b2 == 0x9E) {
						hasAudioDVDZH = true // 语 / 語
					}
				case 0xE9:
					switch {
					case b1 == 0x9D && b2 == 0x9E:
						hasTechPrefix = true // 非
					case b1 == 0x81 && b2 == 0xA0 && i+5 < n:
						// 遠勝
						if s[i+3] == 0xE5 && s[i+4] == 0x8B && s[i+5] == 0x9D {
							hasTechPrefix = true
						}
					case b1 == 0x99 && b2 == 0x84 && i+5 < n:
						// 附赠 / 附贈
						n0, n1, n2 := s[i+3], s[i+4], s[i+5]
						if (n0 == 0xE8 && n1 == 0xB5 && n2 == 0xA0) || (n0 == 0xE8 && n1 == 0xB4 && n2 == 0x88) {
							hasExtraPrefix = true
						}
					case (b1 == 0x85 && b2 == 0x8D) || (b1 == 0x9F && b2 == 0xB3):
						hasAudioDVDZH = true // 配 / 音
					}
				}
				i += 3
				continue
			}
			if b >= 0xC2 && b <= 0xDF && i+1 < n {
				i += 2
			} else if b >= 0xF0 && b <= 0xF4 && i+3 < n {
				i += 4
			} else {
				i++
			}
			continue
		}

		if isASCIIAlphaNumFilter(b) {
			if wordStart < 0 {
				wordStart = i
			}
			if !hasTechClue && i+1 < n && isSubTechPrefix2ByteASCII(b, s[i+1]) {
				hasTechClue = true
			}
			if !hasDVD && i+2 < n && toLowerASCIIByte(b) == 'd' && toLowerASCIIByte(s[i+1]) == 'v' && toLowerASCIIByte(s[i+2]) == 'd' {
				hasDVD = true
			}
			if !hasResSuffix && b >= '0' && b <= '9' && i+1 < n {
				c1 := toLowerASCIIByte(s[i+1])
				if c1 == 'p' || c1 == 'i' || c1 == 'k' {
					hasResSuffix = true
				}
			}
			i++
			continue
		}
		flushWord(i)
		i++
	}
	flushWord(n)

	var flags uint8
	if hasTechPrefix && hasTechClue {
		flags |= subNoiseTech
	}
	if hasDVD && hasAudioDVDZH {
		flags |= subNoiseAudioDVD
	}
	if hasExtraPrefix && hasResSuffix {
		flags |= subNoiseExtraRes
	}
	return flags
}

// hasSubtitleNoiseTrigger 零分配线性快筛副标题是否可能包含需要剥离的噪声短语，
// 99%+ 常规副标题（如 "中英字幕" / "无中字 仅英字" / "官方源码"）直接短路跳过正则。
func hasSubtitleNoiseTrigger(s string) bool {
	return classifySubtitleNoiseFlags(s) != 0
}

// sanitizeSubtitleForFeatureScan 剥离副标题中明确的否定与对比技术词片段（如 "非x265" / "非REMUX" / "对比WEB-DL" / "含DVD国配" / "另附480p花絮"），
// 保留全部中文正向特征（如 "中英字幕" / "简繁特效" / "国粤双语" / "杜比视界"）。
func sanitizeSubtitleForFeatureScan(desc string) string {
	if desc == "" {
		return desc
	}
	flags := classifySubtitleNoiseFlags(desc)
	if flags == 0 {
		return desc
	}
	out := desc
	if (flags&subNoiseTech) != 0 && reSubNegOrCompareTech.MatchString(out) {
		out = reSubNegOrCompareTech.ReplaceAllString(out, " ")
	}
	if (flags&subNoiseAudioDVD) != 0 && reSubAudioSourceNoise.MatchString(out) {
		out = reSubAudioSourceNoise.ReplaceAllString(out, " ")
	}
	if (flags&subNoiseExtraRes) != 0 && reSubExtraResNoise.MatchString(out) {
		out = reSubExtraResNoise.ReplaceAllString(out, " ")
	}
	return out
}
