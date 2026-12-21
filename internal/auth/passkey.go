package auth

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

// PasskeyChallenge 保存一次服务端签发的 WebAuthn 注册或认证挑战（5 分钟一次性消费）。
type PasskeyChallenge struct {
	Token     string
	Challenge string // Base64URL 无填充随机 32 字节
	UserID    int64
	Username  string
	Kind      string // register | authenticate
	RPID      string
	Origin    string
	ExpiresAt time.Time
}

const (
	// DefaultMaxPasskeyChallenges 限制内存中活跃 Passkey 挑战事务总量上限，防止匿名刷接口引发内存 DoS。
	DefaultMaxPasskeyChallenges        = 1024
	defaultMaxPasskeyChallengesPerUser = 16
)

// PasskeyChallengeStore 管理短期一次性 WebAuthn 挑战事务。
type PasskeyChallengeStore struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	maxPerUser int
	items      map[string]PasskeyChallenge
}

func NewPasskeyChallengeStore(ttl time.Duration) *PasskeyChallengeStore {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &PasskeyChallengeStore{
		ttl:        ttl,
		maxEntries: DefaultMaxPasskeyChallenges,
		maxPerUser: defaultMaxPasskeyChallengesPerUser,
		items:      make(map[string]PasskeyChallenge),
	}
}

// Len 返回当前存储中尚未过期的挑战条目数。
func (s *PasskeyChallengeStore) Len() int {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, item := range s.items {
		if item.ExpiresAt.After(now) {
			count++
		}
	}
	return count
}

func randomB64URL(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// Issue 创建并返回新的 Passkey 挑战事务；自动清理过期项并严格执行单用户与全局容量上限。
func (s *PasskeyChallengeStore) Issue(kind string, userID int64, username, rpID, origin string) PasskeyChallenge {
	now := time.Now()
	ch := PasskeyChallenge{
		Token:     randomB64URL(24),
		Challenge: randomB64URL(32),
		UserID:    userID,
		Username:  username,
		Kind:      kind,
		RPID:      rpID,
		Origin:    origin,
		ExpiresAt: now.Add(s.ttl),
	}
	s.mu.Lock()
	for tok, item := range s.items {
		if !item.ExpiresAt.After(now) {
			delete(s.items, tok)
		}
	}
	maxPerUser := s.maxPerUser
	if maxPerUser <= 0 {
		maxPerUser = defaultMaxPasskeyChallengesPerUser
	}
	if userID > 0 {
		for {
			userCount := 0
			oldestTok := ""
			var oldestExp time.Time
			for tok, item := range s.items {
				if item.UserID != userID {
					continue
				}
				userCount++
				if oldestTok == "" || item.ExpiresAt.Before(oldestExp) || (item.ExpiresAt.Equal(oldestExp) && tok < oldestTok) {
					oldestTok = tok
					oldestExp = item.ExpiresAt
				}
			}
			if userCount < maxPerUser || oldestTok == "" {
				break
			}
			delete(s.items, oldestTok)
		}
	}
	maxEntries := s.maxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMaxPasskeyChallenges
	}
	for len(s.items) >= maxEntries {
		oldestTok := ""
		var oldestExp time.Time
		for tok, item := range s.items {
			if oldestTok == "" || item.ExpiresAt.Before(oldestExp) || (item.ExpiresAt.Equal(oldestExp) && tok < oldestTok) {
				oldestTok = tok
				oldestExp = item.ExpiresAt
			}
		}
		if oldestTok == "" {
			break
		}
		delete(s.items, oldestTok)
	}
	s.items[ch.Token] = ch
	s.mu.Unlock()
	return ch
}

// Consume 原子读取并销毁指定 transaction_token（一次性防重放）。
func (s *PasskeyChallengeStore) Consume(token, expectedKind string) (PasskeyChallenge, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.items[token]
	if !ok {
		return PasskeyChallenge{}, false
	}
	delete(s.items, token)
	if !ch.ExpiresAt.After(now) || (expectedKind != "" && ch.Kind != expectedKind) {
		return PasskeyChallenge{}, false
	}
	return ch, true
}

// StandardizeCredentialID 将 Base64/Base64URL 形式的凭证 ID 统一规范为无填充 Base64URL。
func StandardizeCredentialID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("无效的凭证")
	}
	decoded, err := decodeFlexibleBase64(s)
	if err != nil {
		return "", errors.New("无效的凭证编码")
	}
	return base64.RawURLEncoding.EncodeToString(decoded), nil
}

func decodeFlexibleBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

type webAuthnClientData struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Origin    string `json:"origin"`
}

// VerifyClientDataJSON 校验 WebAuthn clientDataJSON 的 type、challenge 与 origin 一致性。
func VerifyClientDataJSON(clientDataB64, expectedType, expectedChallenge, expectedOrigin string) ([]byte, error) {
	raw, err := decodeFlexibleBase64(clientDataB64)
	if err != nil {
		return nil, errors.New("clientDataJSON 解码失败")
	}
	var cd webAuthnClientData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return nil, errors.New("clientDataJSON 格式无效")
	}
	if cd.Type != expectedType {
		return nil, errors.New("WebAuthn 类型不匹配")
	}
	if cd.Challenge != expectedChallenge {
		return nil, errors.New("WebAuthn 挑战值不匹配")
	}
	if expectedOrigin != "" && !strings.EqualFold(strings.TrimRight(cd.Origin, "/"), strings.TrimRight(expectedOrigin, "/")) {
		return nil, errors.New("WebAuthn Origin 不匹配")
	}
	return raw, nil
}

// VerifyPasskeyAssertion 校验 WebAuthn 认证断言（clientDataJSON + authenticatorData RP Hash + UP/UV + 签名 + 签名计数器防克隆）。
func VerifyPasskeyAssertion(
	clientDataB64, authenticatorDataB64, signatureB64 string,
	expectedChallenge, expectedOrigin, expectedRPID string,
	storedPubKey string,
	currentSignCount int,
) (newSignCount int, err error) {
	clientDataRaw, err := VerifyClientDataJSON(clientDataB64, "webauthn.get", expectedChallenge, expectedOrigin)
	if err != nil {
		return currentSignCount, err
	}
	authData, err := decodeFlexibleBase64(authenticatorDataB64)
	if err != nil || len(authData) < 37 {
		return currentSignCount, errors.New("authenticatorData 无效")
	}
	// 校验 RP ID Hash（前 32 字节）
	if expectedRPID != "" {
		rpHash := sha256.Sum256([]byte(expectedRPID))
		for i := 0; i < 32; i++ {
			if authData[i] != rpHash[i] {
				return currentSignCount, errors.New("WebAuthn RP ID 校验失败")
			}
		}
	}
	// Flags 位检查：bit 0 = User Present (UP)，bit 2 = User Verified (UV)
	if authData[32]&0x01 == 0 {
		return currentSignCount, errors.New("WebAuthn 未确认用户存在")
	}
	if authData[32]&0x04 == 0 {
		return currentSignCount, errors.New("WebAuthn 免密码登录要求完成用户验证 (UV)")
	}
	signCount := int(binary.BigEndian.Uint32(authData[33:37]))
	// WebAuthn Level 2 §7.2: 只要存储计数或新计数任一侧非零，新计数必须严格大于旧计数（防止归零绕过克隆检测）
	if (currentSignCount > 0 || signCount > 0) && signCount <= currentSignCount {
		return currentSignCount, errors.New("WebAuthn 签名计数器异常（疑似凭证克隆）")
	}

	// 解析存储的公钥（支持标准 SPKI Base64 的 EC2 P-256 / RSA、JSON {x,y} 坐标及兼容历史 CBOR attestationObject）
	sigBytes, err := decodeFlexibleBase64(signatureB64)
	if err != nil {
		return currentSignCount, errors.New("WebAuthn 签名解码失败")
	}
	pub, err := parseStoredPasskeyPublicKey(storedPubKey)
	if err != nil {
		return currentSignCount, err
	}
	clientHash := sha256.Sum256(clientDataRaw)
	signedPayload := make([]byte, 0, len(authData)+len(clientHash))
	signedPayload = append(signedPayload, authData...)
	signedPayload = append(signedPayload, clientHash[:]...)
	digest := sha256.Sum256(signedPayload)

	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		if !ecdsa.VerifyASN1(k, digest[:], sigBytes) {
			return currentSignCount, errors.New("WebAuthn 签名验证不通过")
		}
	case *rsa.PublicKey:
		if err := rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], sigBytes); err != nil {
			return currentSignCount, errors.New("WebAuthn 签名验证不通过")
		}
	default:
		return currentSignCount, errors.New("不支持的 PassKey 公钥算法")
	}
	return signCount, nil
}

// AttestationCredentialData 保存从标准 WebAuthn CBOR attestationObject 中提取的凭证公钥与元数据。
type AttestationCredentialData struct {
	CredentialID  string // 标准化无填充 Base64URL
	PublicKeySPKI string // 标准 Base64 编码的 PKIX/SPKI 公钥
	SignCount     int
}

// ParseAttestationObject 解析标准 WebAuthn CBOR attestationObject -> authData -> COSE 公钥（支持 EC2 P-256 与 RSA）。
func ParseAttestationObject(attestationObjectB64, expectedRPID string) (*AttestationCredentialData, error) {
	raw, err := decodeFlexibleBase64(attestationObjectB64)
	if err != nil || len(raw) == 0 {
		return nil, errors.New("attestationObject Base64 解码失败")
	}
	r := &cborReader{data: raw}
	topVal, err := r.readValue(0)
	if err != nil {
		return nil, fmt.Errorf("attestationObject CBOR 解码失败: %w", err)
	}
	topMap, ok := topVal.(map[any]any)
	if !ok {
		return nil, errors.New("attestationObject 必须为 CBOR Map")
	}
	authDataAny, exists := topMap["authData"]
	if !exists {
		return nil, errors.New("attestationObject 缺少 authData 字段")
	}
	authData, ok := authDataAny.([]byte)
	if !ok || len(authData) < 55 {
		return nil, errors.New("attestationObject.authData 长度不足")
	}
	if expectedRPID != "" {
		rpHash := sha256.Sum256([]byte(expectedRPID))
		for i := 0; i < 32; i++ {
			if authData[i] != rpHash[i] {
				return nil, errors.New("WebAuthn 注册 RP ID 校验失败")
			}
		}
	}
	flags := authData[32]
	if flags&0x01 == 0 {
		return nil, errors.New("WebAuthn 注册未确认用户存在 (UP)")
	}
	if flags&0x40 == 0 {
		return nil, errors.New("attestationObject.authData 缺少 Attested Credential Data (AT)")
	}
	signCount := int(binary.BigEndian.Uint32(authData[33:37]))
	// authData[37:53] 为 16 字节 AAGUID
	credIDLen := int(binary.BigEndian.Uint16(authData[53:55]))
	credEnd := 55 + credIDLen
	if credIDLen <= 0 || credEnd >= len(authData) {
		return nil, errors.New("attestationObject 凭证 ID 长度无效")
	}
	credIDBytes := authData[55:credEnd]
	coseBytes := authData[credEnd:]

	pub, err := parseCOSEPublicKey(coseBytes)
	if err != nil {
		return nil, err
	}
	spkiBytes, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("序列化 PassKey 公钥失败: %w", err)
	}
	return &AttestationCredentialData{
		CredentialID:  base64.RawURLEncoding.EncodeToString(credIDBytes),
		PublicKeySPKI: base64.StdEncoding.EncodeToString(spkiBytes),
		SignCount:     signCount,
	}, nil
}

// NormalizePasskeyPublicKey 校验并规范化直接传入的 SPKI/JWK 公钥为标准 Base64 SPKI 格式。
func NormalizePasskeyPublicKey(rawPubKey string) (string, error) {
	pub, err := parseStoredPasskeyPublicKey(rawPubKey)
	if err != nil {
		return "", err
	}
	spkiBytes, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("序列化 PassKey 公钥失败: %w", err)
	}
	return base64.StdEncoding.EncodeToString(spkiBytes), nil
}

func parseStoredPasskeyPublicKey(stored string) (crypto.PublicKey, error) {
	raw, err := decodeFlexibleBase64(stored)
	if err == nil {
		if pubAny, perr := x509.ParsePKIXPublicKey(raw); perr == nil {
			switch k := pubAny.(type) {
			case *ecdsa.PublicKey:
				if k.Curve != elliptic.P256() || k.X == nil || k.Y == nil || !elliptic.P256().IsOnCurve(k.X, k.Y) {
					return nil, errors.New("仅支持 P-256 曲线的 ECDSA PassKey 公钥")
				}
				return k, nil
			case *rsa.PublicKey:
				if k.N == nil || k.N.BitLen() < 2048 || k.E < 3 {
					return nil, errors.New("RSA PassKey 公钥强度不足")
				}
				return k, nil
			default:
				return nil, errors.New("不支持的 PassKey 公钥类型")
			}
		}
		// 兼容可能直接传入或历史留存的 CBOR COSE_Key 或 attestationObject
		if pub, cerr := parseCOSEPublicKey(raw); cerr == nil {
			return pub, nil
		}
		if att, aerr := ParseAttestationObject(stored, ""); aerr == nil {
			if spkiRaw, derr := base64.StdEncoding.DecodeString(att.PublicKeySPKI); derr == nil {
				if pubAny, perr := x509.ParsePKIXPublicKey(spkiRaw); perr == nil {
					return pubAny, nil
				}
			}
		}
	}
	// 兼容 JSON {"x":"...","y":"..."} P-256 坐标格式
	var jwk struct {
		X string `json:"x"`
		Y string `json:"y"`
	}
	if err := json.Unmarshal([]byte(stored), &jwk); err == nil && jwk.X != "" && jwk.Y != "" {
		xb, err1 := decodeFlexibleBase64(jwk.X)
		yb, err2 := decodeFlexibleBase64(jwk.Y)
		if err1 == nil && err2 == nil {
			xInt := new(big.Int).SetBytes(xb)
			yInt := new(big.Int).SetBytes(yb)
			if elliptic.P256().IsOnCurve(xInt, yInt) {
				return &ecdsa.PublicKey{
					Curve: elliptic.P256(),
					X:     xInt,
					Y:     yInt,
				}, nil
			}
		}
	}
	return nil, errors.New("无法解析已存储的 PassKey 公钥")
}

func parseCOSEPublicKey(coseBytes []byte) (crypto.PublicKey, error) {
	if len(coseBytes) == 0 {
		return nil, errors.New("COSE 公钥数据为空")
	}
	r := &cborReader{data: coseBytes}
	val, err := r.readValue(0)
	if err != nil {
		return nil, fmt.Errorf("COSE 公钥 CBOR 解码失败: %w", err)
	}
	m, ok := val.(map[any]any)
	if !ok {
		return nil, errors.New("COSE 公钥必须为 CBOR Map")
	}
	kty, ok := cborMapInt(m, 1)
	if !ok {
		return nil, errors.New("COSE 公钥缺少 kty 字段")
	}
	alg, hasAlg := cborMapInt(m, 3)

	switch kty {
	case 2: // EC2
		if hasAlg && alg != -7 {
			return nil, fmt.Errorf("不支持的 EC2 COSE 算法: %d（仅支持 ES256/-7）", alg)
		}
		crv, ok := cborMapInt(m, -1)
		if !ok || crv != 1 {
			return nil, errors.New("仅支持 P-256 (crv=1) 的 EC2 PassKey 公钥")
		}
		xBytes, ok1 := cborMapBytes(m, -2)
		yBytes, ok2 := cborMapBytes(m, -3)
		if !ok1 || !ok2 || len(xBytes) == 0 || len(yBytes) == 0 || len(xBytes) > 32 || len(yBytes) > 32 {
			return nil, errors.New("EC2 COSE 公钥缺少有效的 x/y 坐标")
		}
		xInt := new(big.Int).SetBytes(xBytes)
		yInt := new(big.Int).SetBytes(yBytes)
		if !elliptic.P256().IsOnCurve(xInt, yInt) {
			return nil, errors.New("EC2 COSE 公钥坐标不在 P-256 曲线上")
		}
		return &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     xInt,
			Y:     yInt,
		}, nil

	case 3: // RSA
		if hasAlg && alg != -257 {
			return nil, fmt.Errorf("不支持的 RSA COSE 算法: %d（仅支持 RS256/-257）", alg)
		}
		nBytes, ok1 := cborMapBytes(m, -1)
		eBytes, ok2 := cborMapBytes(m, -2)
		if !ok1 || !ok2 || len(nBytes) == 0 || len(eBytes) == 0 || len(eBytes) > 8 {
			return nil, errors.New("RSA COSE 公钥缺少有效的 n/e 参数")
		}
		nInt := new(big.Int).SetBytes(nBytes)
		eInt := new(big.Int).SetBytes(eBytes)
		if nInt.BitLen() < 2048 || !eInt.IsInt64() || eInt.Int64() < 3 || eInt.Int64() > (1<<30) {
			return nil, errors.New("RSA COSE 公钥参数无效或密钥长度不足 2048 位")
		}
		return &rsa.PublicKey{
			N: nInt,
			E: int(eInt.Int64()),
		}, nil

	default:
		return nil, fmt.Errorf("不支持的 COSE 公钥类型 kty=%d", kty)
	}
}

func cborMapInt(m map[any]any, key int64) (int64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch x := v.(type) {
	case int64:
		return x, true
	case uint64:
		if x <= mathMaxInt64 {
			return int64(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

const mathMaxInt64 = 1<<63 - 1

func cborMapBytes(m map[any]any, key int64) ([]byte, bool) {
	v, ok := m[key]
	if !ok {
		return nil, false
	}
	b, ok := v.([]byte)
	return b, ok
}

// ==================== 精简纯 Go RFC 8949 CBOR 解码器（零 CGO） ====================

const (
	cborMaxDepth = 16
	cborMaxItems = 1024
)

type cborReader struct {
	data []byte
	pos  int
}

func (r *cborReader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, errors.New("CBOR 数据意外截断")
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *cborReader) readBytes(n int) ([]byte, error) {
	if n < 0 || n > len(r.data)-r.pos {
		return nil, errors.New("CBOR 字节长度越界")
	}
	out := make([]byte, n)
	copy(out, r.data[r.pos:r.pos+n])
	r.pos += n
	return out, nil
}

func (r *cborReader) readUintArg(ai byte) (uint64, error) {
	switch {
	case ai < 24:
		return uint64(ai), nil
	case ai == 24:
		b, err := r.readByte()
		return uint64(b), err
	case ai == 25:
		b, err := r.readBytes(2)
		if err != nil {
			return 0, err
		}
		return uint64(binary.BigEndian.Uint16(b)), nil
	case ai == 26:
		b, err := r.readBytes(4)
		if err != nil {
			return 0, err
		}
		return uint64(binary.BigEndian.Uint32(b)), nil
	case ai == 27:
		b, err := r.readBytes(8)
		if err != nil {
			return 0, err
		}
		return binary.BigEndian.Uint64(b), nil
	default:
		return 0, errors.New("不支持的 CBOR 附加信息编码")
	}
}

func (r *cborReader) readValue(depth int) (any, error) {
	if depth > cborMaxDepth {
		return nil, errors.New("CBOR 嵌套层级过深")
	}
	ib, err := r.readByte()
	if err != nil {
		return nil, err
	}
	major := ib >> 5
	ai := ib & 0x1f

	switch major {
	case 0: // unsigned int
		v, err := r.readUintArg(ai)
		if err != nil {
			return nil, err
		}
		if v <= mathMaxInt64 {
			return int64(v), nil
		}
		return v, nil

	case 1: // negative int: -1 - n
		v, err := r.readUintArg(ai)
		if err != nil {
			return nil, err
		}
		if v > mathMaxInt64 {
			return nil, errors.New("CBOR 负整数超出 int64 范围")
		}
		return -1 - int64(v), nil

	case 2: // byte string
		if ai == 31 {
			var chunks []byte
			for {
				if r.pos >= len(r.data) {
					return nil, errors.New("CBOR 不定长字节串未闭合")
				}
				if r.data[r.pos] == 0xff {
					r.pos++
					return chunks, nil
				}
				part, err := r.readValue(depth + 1)
				if err != nil {
					return nil, err
				}
				pb, ok := part.([]byte)
				if !ok {
					return nil, errors.New("CBOR 不定长字节串块类型无效")
				}
				chunks = append(chunks, pb...)
			}
		}
		n, err := r.readUintArg(ai)
		if err != nil || n > uint64(len(r.data)-r.pos) {
			return nil, errors.New("CBOR 字节串长度无效")
		}
		return r.readBytes(int(n))

	case 3: // text string
		if ai == 31 {
			var sb strings.Builder
			for {
				if r.pos >= len(r.data) {
					return nil, errors.New("CBOR 不定长字符串未闭合")
				}
				if r.data[r.pos] == 0xff {
					r.pos++
					return sb.String(), nil
				}
				part, err := r.readValue(depth + 1)
				if err != nil {
					return nil, err
				}
				ps, ok := part.(string)
				if !ok {
					return nil, errors.New("CBOR 不定长字符串块类型无效")
				}
				sb.WriteString(ps)
			}
		}
		n, err := r.readUintArg(ai)
		if err != nil || n > uint64(len(r.data)-r.pos) {
			return nil, errors.New("CBOR 字符串长度无效")
		}
		b, err := r.readBytes(int(n))
		if err != nil {
			return nil, err
		}
		return string(b), nil

	case 4: // array
		if ai == 31 {
			var out []any
			for {
				if r.pos >= len(r.data) {
					return nil, errors.New("CBOR 不定长数组未闭合")
				}
				if r.data[r.pos] == 0xff {
					r.pos++
					return out, nil
				}
				if len(out) >= cborMaxItems {
					return nil, errors.New("CBOR 数组元素数量超限")
				}
				item, err := r.readValue(depth + 1)
				if err != nil {
					return nil, err
				}
				out = append(out, item)
			}
		}
		n, err := r.readUintArg(ai)
		if err != nil || n > cborMaxItems {
			return nil, errors.New("CBOR 数组长度无效")
		}
		out := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			item, err := r.readValue(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
		}
		return out, nil

	case 5: // map
		if ai == 31 {
			out := make(map[any]any)
			for {
				if r.pos >= len(r.data) {
					return nil, errors.New("CBOR 不定长 Map 未闭合")
				}
				if r.data[r.pos] == 0xff {
					r.pos++
					return out, nil
				}
				if len(out) >= cborMaxItems {
					return nil, errors.New("CBOR Map 键数量超限")
				}
				k, err := r.readValue(depth + 1)
				if err != nil {
					return nil, err
				}
				v, err := r.readValue(depth + 1)
				if err != nil {
					return nil, err
				}
				if isCBORComparableKey(k) {
					out[k] = v
				}
			}
		}
		n, err := r.readUintArg(ai)
		if err != nil || n > cborMaxItems {
			return nil, errors.New("CBOR Map 长度无效")
		}
		out := make(map[any]any, n)
		for i := uint64(0); i < n; i++ {
			k, err := r.readValue(depth + 1)
			if err != nil {
				return nil, err
			}
			v, err := r.readValue(depth + 1)
			if err != nil {
				return nil, err
			}
			if isCBORComparableKey(k) {
				out[k] = v
			}
		}
		return out, nil

	case 6: // semantic tag: skip tag number and decode tagged item
		if _, err := r.readUintArg(ai); err != nil {
			return nil, err
		}
		return r.readValue(depth + 1)

	case 7: // simple / float
		switch ai {
		case 20:
			return false, nil
		case 21:
			return true, nil
		case 22, 23:
			return nil, nil
		case 24:
			b, err := r.readByte()
			return uint64(b), err
		case 25:
			_, err := r.readBytes(2)
			return nil, err
		case 26:
			_, err := r.readBytes(4)
			return nil, err
		case 27:
			_, err := r.readBytes(8)
			return nil, err
		default:
			if ai < 20 {
				return uint64(ai), nil
			}
			return nil, errors.New("不支持的 CBOR 简单类型")
		}
	default:
		return nil, errors.New("无效的 CBOR 主类型")
	}
}

func isCBORComparableKey(k any) bool {
	switch k.(type) {
	case string, int64, uint64, bool:
		return true
	default:
		return false
	}
}
