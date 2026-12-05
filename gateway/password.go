package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"time"
)

const (
	// 这些参数必须与 qBittorrent 5.x 内部实现一致，否则写进 qBittorrent.conf 的
	// 哈希它不认；100000 轮低于 OWASP 建议，但不能单方面提高，会破坏互认。
	pbkdf2Iterations = 100000
	pbkdf2SaltBytes  = 12
	pbkdf2KeyLen     = 64

	// qBittorrent 配置文件里的字面量包装形式：WebUI\Password_PBKDF2=@ByteArray(salt:dk)
	passwordWrapPrefix = "@ByteArray("
	passwordWrapSuffix = ")"
)

// generatePasswordHash 生成 qBittorrent 兼容的口令哈希。
// 返回形如 @ByteArray(base64(salt):base64(dk))，与 qBittorrent 存储格式逐字节一致。
func generatePasswordHash(password string) string {
	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		// crypto/rand 失败极罕见；这里不能 panic（CLI 要能给出可诊断的错误），
		// 退化为纳秒时间戳派生盐，保证仍能产出一个语法合法的哈希。
		logf("crypto/rand failed, falling back to time-based salt: %v", err)
		binary.BigEndian.PutUint64(salt[:8], uint64(time.Now().UnixNano()))
		binary.BigEndian.PutUint32(salt[8:], uint32(time.Now().Unix()))
	}
	dk := pbkdf2SHA512([]byte(password), salt, pbkdf2Iterations, pbkdf2KeyLen)
	return passwordWrapPrefix +
		base64.StdEncoding.EncodeToString(salt) + ":" +
		base64.StdEncoding.EncodeToString(dk) +
		passwordWrapSuffix
}

// verifyPasswordHash 校验口令与 qBittorrent 存储格式的哈希是否匹配。
//
// 校验语义：包装、分隔符、base64、长度任一不合法
// 都直接判失败，最后用常量时间比较，避免按字节猜测哈希。
func verifyPasswordHash(password, stored string) bool {
	if !strings.HasPrefix(stored, passwordWrapPrefix) || !strings.HasSuffix(stored, passwordWrapSuffix) {
		return false
	}
	inner := stored[len(passwordWrapPrefix) : len(stored)-len(passwordWrapSuffix)]
	sep := strings.IndexByte(inner, ':')
	if sep < 0 {
		return false
	}
	salt, ok := decodePasswordBase64(inner[:sep])
	if !ok {
		return false
	}
	expected, ok := decodePasswordBase64(inner[sep+1:])
	if !ok {
		return false
	}
	if len(salt) != pbkdf2SaltBytes || len(expected) != pbkdf2KeyLen {
		return false
	}
	dk := pbkdf2SHA512([]byte(password), salt, pbkdf2Iterations, pbkdf2KeyLen)
	// ConstantTimeCompare 长度不同会直接返回 0，这里长度已校验过，纯为恒定时间比较。
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

// decodePasswordBase64 严格解码 base64。
//
// 严格 base64 解码：非字母表字符（含空格、换行）直接报错；
// Go 的 decoder 默认会跳过 \r\n，所以先显式拒绝这些字符，再要求整串严格解码。
func decodePasswordBase64(s string) ([]byte, bool) {
	if s == "" {
		return nil, false
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return nil, false
	}
	out, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, false
	}
	return out, true
}

// pbkdf2SHA512 自己实现 PBKDF2-HMAC-SHA512（RFC 8018 第 5.2 节）。
//
// 标准库的 crypto/pbkdf2 是 Go 1.24 才加的，而 go.mod 锁定 1.21，因此只能用
// crypto/hmac + crypto/sha512 手写；对 qBittorrent 用到的参数（dk 64 字节 = 一个块）
// 也只走一次外层循环，代价可忽略。
func pbkdf2SHA512(password, salt []byte, iterations, keyLen int) []byte {
	if keyLen <= 0 {
		return nil
	}
	if iterations < 1 {
		// RFC 要求 c >= 1；防御性归一化，避免 0 轮时空结果被误当成哈希
		iterations = 1
	}
	hLen := sha512.Size
	blocks := (keyLen + hLen - 1) / hLen

	out := make([]byte, 0, blocks*hLen)
	u := make([]byte, hLen)
	t := make([]byte, hLen)
	var blockIdx [4]byte

	prf := hmac.New(sha512.New, password)
	for block := 1; block <= blocks; block++ {
		// U1 = PRF(password, salt || INT_32_BE(block))
		prf.Reset()
		_, _ = prf.Write(salt)
		binary.BigEndian.PutUint32(blockIdx[:], uint32(block))
		_, _ = prf.Write(blockIdx[:])
		u = prf.Sum(u[:0])
		copy(t, u)

		// U2..Uc 逐轮异或进 T
		for n := 1; n < iterations; n++ {
			prf.Reset()
			_, _ = prf.Write(u)
			u = prf.Sum(u[:0])
			for k := 0; k < hLen; k++ {
				t[k] ^= u[k]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}
