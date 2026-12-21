package downloader

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// BencodeEncode 将 Go 值按 BitTorrent Bencode 规范序列化（字典键严格按原始字节字典序升序排列）。
func BencodeEncode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := bencodeWrite(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func bencodeWrite(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case string:
		buf.WriteString(strconv.Itoa(len(val)))
		buf.WriteByte(':')
		buf.WriteString(val)
		return nil
	case []byte:
		buf.WriteString(strconv.Itoa(len(val)))
		buf.WriteByte(':')
		buf.Write(val)
		return nil
	case int:
		buf.WriteByte('i')
		buf.WriteString(strconv.Itoa(val))
		buf.WriteByte('e')
		return nil
	case int64:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatInt(val, 10))
		buf.WriteByte('e')
		return nil
	case uint64:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatUint(val, 10))
		buf.WriteByte('e')
		return nil
	case bool:
		if val {
			buf.WriteString("i1e")
		} else {
			buf.WriteString("i0e")
		}
		return nil
	case []any:
		buf.WriteByte('l')
		for _, item := range val {
			if err := bencodeWrite(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case []string:
		buf.WriteByte('l')
		for _, item := range val {
			if err := bencodeWrite(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case [][]string:
		buf.WriteByte('l')
		for _, item := range val {
			if err := bencodeWrite(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case []map[string]any:
		buf.WriteByte('l')
		for _, item := range val {
			if err := bencodeWrite(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('d')
		for _, k := range keys {
			if err := bencodeWrite(buf, k); err != nil {
				return err
			}
			if err := bencodeWrite(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	default:
		return fmt.Errorf("unsupported bencode type %T", v)
	}
}

const maxBencodeDepth = 64

type bencodeDecoder struct {
	data         []byte
	pos          int
	depth        int
	hasRawInfo   bool
	rawInfoStart int
	rawInfoEnd   int
}

func (d *bencodeDecoder) parseValue() (any, int, int, error) {
	if d.pos >= len(d.data) {
		return nil, 0, 0, errors.New("bencode: unexpected EOF")
	}
	start := d.pos
	b := d.data[d.pos]
	switch {
	case b == 'i':
		d.pos++
		endIdx := bytes.IndexByte(d.data[d.pos:], 'e')
		if endIdx < 0 {
			return nil, 0, 0, errors.New("bencode: unterminated integer")
		}
		numRaw := string(d.data[d.pos : d.pos+endIdx])
		if numRaw == "" || numRaw == "-0" || (len(numRaw) > 1 && numRaw[0] == '0') || (len(numRaw) > 2 && numRaw[0] == '-' && numRaw[1] == '0') {
			return nil, 0, 0, fmt.Errorf("bencode: invalid integer %q", numRaw)
		}
		n, err := strconv.ParseInt(numRaw, 10, 64)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("bencode: invalid integer %q: %w", numRaw, err)
		}
		d.pos += endIdx + 1
		return n, start, d.pos, nil

	case b >= '0' && b <= '9':
		s, err := d.parseByteString()
		if err != nil {
			return nil, 0, 0, err
		}
		return s, start, d.pos, nil

	case b == 'l':
		if d.depth >= maxBencodeDepth {
			return nil, 0, 0, fmt.Errorf("bencode: max nesting depth %d exceeded", maxBencodeDepth)
		}
		d.pos++
		d.depth++
		list := make([]any, 0)
		for {
			if d.pos >= len(d.data) {
				return nil, 0, 0, errors.New("bencode: unterminated list")
			}
			if d.data[d.pos] == 'e' {
				d.pos++
				d.depth--
				return list, start, d.pos, nil
			}
			item, _, _, err := d.parseValue()
			if err != nil {
				return nil, 0, 0, err
			}
			list = append(list, item)
		}

	case b == 'd':
		if d.depth >= maxBencodeDepth {
			return nil, 0, 0, fmt.Errorf("bencode: max nesting depth %d exceeded", maxBencodeDepth)
		}
		currentDepth := d.depth
		d.pos++
		d.depth++
		dict := make(map[string]any)
		for {
			if d.pos >= len(d.data) {
				return nil, 0, 0, errors.New("bencode: unterminated dict")
			}
			if d.data[d.pos] == 'e' {
				d.pos++
				d.depth--
				return dict, start, d.pos, nil
			}
			if d.data[d.pos] < '0' || d.data[d.pos] > '9' {
				return nil, 0, 0, fmt.Errorf("bencode: dict key must be byte string at offset %d", d.pos)
			}
			key, err := d.parseByteString()
			if err != nil {
				return nil, 0, 0, err
			}
			val, valStart, valEnd, err := d.parseValue()
			if err != nil {
				return nil, 0, 0, err
			}
			dict[key] = val
			if currentDepth == 0 && key == "info" {
				if _, ok := val.(map[string]any); ok {
					d.hasRawInfo = true
					d.rawInfoStart = valStart
					d.rawInfoEnd = valEnd
				}
			}
		}

	default:
		return nil, 0, 0, fmt.Errorf("bencode: invalid token %q at offset %d", b, d.pos)
	}
}

func (d *bencodeDecoder) parseByteString() (string, error) {
	colonIdx := bytes.IndexByte(d.data[d.pos:], ':')
	if colonIdx <= 0 {
		return "", fmt.Errorf("bencode: invalid string length at offset %d", d.pos)
	}
	lenRaw := string(d.data[d.pos : d.pos+colonIdx])
	if len(lenRaw) > 1 && lenRaw[0] == '0' {
		return "", fmt.Errorf("bencode: leading zero in string length %q", lenRaw)
	}
	strLen, err := strconv.Atoi(lenRaw)
	if err != nil || strLen < 0 {
		return "", fmt.Errorf("bencode: invalid string length %q", lenRaw)
	}
	d.pos += colonIdx + 1
	if strLen < 0 || strLen > len(d.data)-d.pos {
		return "", errors.New("bencode: string exceeds input buffer")
	}
	val := string(d.data[d.pos : d.pos+strLen])
	d.pos += strLen
	return val, nil
}

// BencodeDecode 解码 Bencode 字节流（byte string 统一表示为 Go string，int 表示为 int64）。
func BencodeDecode(data []byte) (any, error) {
	if len(data) == 0 {
		return nil, errors.New("bencode: empty input")
	}
	dec := &bencodeDecoder{data: data}
	val, _, _, err := dec.parseValue()
	if err != nil {
		return nil, err
	}
	if dec.pos != len(data) {
		return nil, fmt.Errorf("bencode: trailing %d bytes after root value", len(data)-dec.pos)
	}
	return val, nil
}

// TorrentInfoHashes 表示从 .torrent 或磁力链接中解析出的合法 BitTorrent InfoHash 候选集合
// （同时支持纯 v1、BEP-52 Hybrid v1+v2 与纯 v2 种子）。
type TorrentInfoHashes struct {
	V1          string // 40 位小写 hex SHA-1（纯 v1 或 Hybrid v1+v2）
	V2Truncated string // 40 位小写 hex 截断 SHA-256 前 20 字节（BEP-52 v2/Hybrid，qBittorrent 5.x 索引 ID）
	V2Full      string // 64 位小写 hex 完整 SHA-256（BEP-52 v2/Hybrid）
}

// IsEmpty 返回是否未包含任何合法 InfoHash 候选。
func (h TorrentInfoHashes) IsEmpty() bool {
	return h.V1 == "" && h.V2Truncated == "" && h.V2Full == ""
}

// Primary 返回首选 40 位小写 hex InfoHash（优先 V1，纯 v2 回退 V2Truncated）。
func (h TorrentInfoHashes) Primary() string {
	if h.V1 != "" {
		return h.V1
	}
	if h.V2Truncated != "" {
		return h.V2Truncated
	}
	return h.V2Full
}

// Candidates 返回去重后的全部合法小写 InfoHash 候选列表（顺序：V1 -> V2Truncated -> V2Full）。
func (h TorrentInfoHashes) Candidates() []string {
	out := make([]string, 0, 3)
	add := func(v string) {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			return
		}
		for _, existed := range out {
			if existed == v {
				return
			}
		}
		out = append(out, v)
	}
	add(h.V1)
	add(h.V2Truncated)
	add(h.V2Full)
	return out
}

// Matches 判断给定 hash（忽略大小写与首尾空白）是否命中任一合法 InfoHash 候选。
func (h TorrentInfoHashes) Matches(hash string) bool {
	norm := strings.ToLower(strings.TrimSpace(hash))
	if norm == "" {
		return false
	}
	return (h.V1 != "" && norm == h.V1) ||
		(h.V2Truncated != "" && norm == h.V2Truncated) ||
		(h.V2Full != "" && norm == h.V2Full)
}

func extractRawInfoAndDict(torrentBytes []byte) ([]byte, map[string]any, error) {
	if len(torrentBytes) == 0 {
		return nil, nil, errors.New("empty torrent content")
	}
	dec := &bencodeDecoder{data: torrentBytes}
	val, _, _, err := dec.parseValue()
	if err != nil {
		return nil, nil, err
	}
	if dec.pos != len(torrentBytes) {
		return nil, nil, errors.New("trailing garbage after torrent root dictionary")
	}
	root, ok := val.(map[string]any)
	if !ok || !dec.hasRawInfo {
		return nil, nil, errors.New("torrent missing valid info dictionary")
	}
	infoDict, ok := root["info"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("torrent missing valid info dictionary")
	}
	out := make([]byte, dec.rawInfoEnd-dec.rawInfoStart)
	copy(out, torrentBytes[dec.rawInfoStart:dec.rawInfoEnd])
	return out, infoDict, nil
}

// ExtractRawInfoBytes 从合法 .torrent 字节流中精确提取顶层 "info" 字典的原始字节切片。
func ExtractRawInfoBytes(torrentBytes []byte) ([]byte, error) {
	rawInfo, _, err := extractRawInfoAndDict(torrentBytes)
	if err != nil {
		return nil, err
	}
	return rawInfo, nil
}

// ComputeTorrentInfoHashes 计算 .torrent 原始 info 字典的全部合法 InfoHash（支持纯 v1、BEP-52 Hybrid v1+v2 与纯 v2）。
func ComputeTorrentInfoHashes(torrentBytes []byte) (TorrentInfoHashes, error) {
	rawInfo, infoDict, err := extractRawInfoAndDict(torrentBytes)
	if err != nil {
		return TorrentInfoHashes{}, err
	}
	var out TorrentInfoHashes
	metaVer, hasMetaVer := infoDict["meta version"].(int64)
	if hasMetaVer && metaVer == 2 {
		sum256 := sha256.Sum256(rawInfo)
		v2Full := hex.EncodeToString(sum256[:])
		out.V2Full = v2Full
		out.V2Truncated = v2Full[:40]
		// BEP-52 Hybrid 种子同时包含 meta version == 2 与 v1 pieces 字段
		if _, hasPieces := infoDict["pieces"]; hasPieces {
			sum1 := sha1.Sum(rawInfo)
			out.V1 = hex.EncodeToString(sum1[:])
		}
		return out, nil
	}
	sum1 := sha1.Sum(rawInfo)
	out.V1 = hex.EncodeToString(sum1[:])
	return out, nil
}

// ComputeTorrentInfoHash 计算 .torrent 字节流中原始 info 字典的首选 40 位小写 hex InfoHash
// （纯 v1 与 Hybrid 返回 SHA-1，纯 v2 返回截断 SHA-256 前 20 字节）。
func ComputeTorrentInfoHash(torrentBytes []byte) (string, error) {
	hashes, err := ComputeTorrentInfoHashes(torrentBytes)
	if err != nil {
		return "", err
	}
	return hashes.Primary(), nil
}

// TorrentMetaFile 表示从 .torrent Bencode 字典中直接解析出的单条文件元数据（路径与字节数）。
type TorrentMetaFile struct {
	Path string
	Size int64
}

// ExtractTorrentFiles 解析 .torrent 原始字节中的 info 字典，返回其中包含的全部文件相对路径与大小（兼容单文件与多文件种子）。
func ExtractTorrentFiles(torrentBytes []byte) ([]TorrentMetaFile, error) {
	decoded, err := BencodeDecode(torrentBytes)
	if err != nil {
		return nil, err
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		return nil, errors.New("torrent root is not a dictionary")
	}
	info, ok := root["info"].(map[string]any)
	if !ok {
		return nil, errors.New("torrent missing info dictionary")
	}
	rootName, _ := info["name.utf-8"].(string)
	if rootName == "" {
		rootName, _ = info["name"].(string)
	}
	if filesRaw, hasFiles := info["files"].([]any); hasFiles && len(filesRaw) > 0 {
		out := make([]TorrentMetaFile, 0, len(filesRaw))
		for _, item := range filesRaw {
			fm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			var sz int64
			if l, ok := fm["length"].(int64); ok && l >= 0 {
				sz = l
			}
			pathList, ok := fm["path.utf-8"].([]any)
			if !ok || len(pathList) == 0 {
				pathList, _ = fm["path"].([]any)
			}
			segs := make([]string, 0, len(pathList)+1)
			if rootName != "" {
				segs = append(segs, rootName)
			}
			for _, seg := range pathList {
				if s, ok := seg.(string); ok && s != "" {
					segs = append(segs, s)
				}
			}
			if len(segs) == 0 {
				continue
			}
			out = append(out, TorrentMetaFile{
				Path: strings.Join(segs, "/"),
				Size: sz,
			})
		}
		return out, nil
	}
	if rootName != "" {
		var sz int64
		if l, ok := info["length"].(int64); ok && l >= 0 {
			sz = l
		}
		return []TorrentMetaFile{{Path: rootName, Size: sz}}, nil
	}
	return nil, nil
}

// ExtractMagnetInfoHashes 从磁力链接中提取全部合法 BitTorrent InfoHash（同时支持 btih v1、btmh v2 与 Hybrid 磁力）。
func ExtractMagnetInfoHashes(magnet string) (TorrentInfoHashes, error) {
	raw := strings.TrimSpace(magnet)
	if !strings.HasPrefix(strings.ToLower(raw), "magnet:?") {
		return TorrentInfoHashes{}, errors.New("invalid magnet URI: missing magnet:? prefix")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return TorrentInfoHashes{}, fmt.Errorf("invalid magnet URI: %w", err)
	}

	var out TorrentInfoHashes
	for _, xt := range parsed.Query()["xt"] {
		trimmed := strings.TrimSpace(xt)
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "urn:btih:") && out.V1 == "" {
			token := strings.TrimSpace(trimmed[len("urn:btih:"):])
			if len(token) == 40 {
				if _, derr := hex.DecodeString(token); derr == nil {
					out.V1 = strings.ToLower(token)
					continue
				}
			}
			if len(token) == 32 {
				b32 := strings.ToUpper(token)
				decoded, derr := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(b32)
				if derr == nil && len(decoded) == 20 {
					out.V1 = hex.EncodeToString(decoded)
					continue
				}
			}
		} else if strings.HasPrefix(lower, "urn:btmh:1220") && out.V2Full == "" {
			// BitTorrent v2 SHA-256 multihash（64-hex 全量与前 20 字节 40-hex 截断）
			token := strings.TrimSpace(trimmed[len("urn:btmh:1220"):])
			if len(token) == 64 {
				if _, derr := hex.DecodeString(token); derr == nil {
					full := strings.ToLower(token)
					out.V2Full = full
					out.V2Truncated = full[:40]
				}
			}
		}
	}
	if out.IsEmpty() {
		return TorrentInfoHashes{}, errors.New("magnet URI does not contain a valid btih info hash")
	}
	return out, nil
}

// ExtractMagnetInfoHash 从磁力链接中提取 BitTorrent InfoHash（返回 40 位小写 hex；自动解码 32 位 Base32）。
func ExtractMagnetInfoHash(magnet string) (string, error) {
	hashes, err := ExtractMagnetInfoHashes(magnet)
	if err != nil {
		return "", err
	}
	return hashes.Primary(), nil
}

// ExtractInfoHashes 自动从 .torrent 原始字节或磁力链接中提取全部合法 InfoHash 候选。
func ExtractInfoHashes(torrentBytes []byte, uri string) (TorrentInfoHashes, error) {
	if len(torrentBytes) > 0 {
		trimmed := bytes.TrimSpace(torrentBytes)
		if bytes.HasPrefix(bytes.ToLower(trimmed), []byte("magnet:?")) {
			return ExtractMagnetInfoHashes(string(trimmed))
		}
		return ComputeTorrentInfoHashes(torrentBytes)
	}
	if strings.TrimSpace(uri) != "" {
		return ExtractMagnetInfoHashes(uri)
	}
	return TorrentInfoHashes{}, errors.New("no torrent bytes or magnet URI provided")
}

// ExtractInfoHash 自动从 .torrent 原始字节或磁力链接中提取 40 位小写 InfoHash。
func ExtractInfoHash(torrentBytes []byte, uri string) (string, error) {
	hashes, err := ExtractInfoHashes(torrentBytes, uri)
	if err != nil {
		return "", err
	}
	return hashes.Primary(), nil
}
